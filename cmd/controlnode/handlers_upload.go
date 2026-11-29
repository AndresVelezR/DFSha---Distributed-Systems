package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"path"
	"sort"
	"strconv"
	"time"

	"dfsha/internal/common"
)

// newRandomID is used for both upload reservations and open file handles.
func newRandomID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}

// attachUploadWriteTokens adds a signed write permission to every target in
// the plan, valid only on that DataNode, until the reservation expires and for
// blocks of up to block_size. With it the client writes to the DataNode without
// the DataNode having to call the ControlNode.
func (s *Server) attachUploadWriteTokens(upload *UploadSession) {
	for i := range upload.Blocks {
		for j := range upload.Blocks[i].Targets {
			target := &upload.Blocks[i].Targets[j]
			target.Token = common.Sign(common.Claims{Kind: "block-write", User: upload.Owner, Block: "*", Node: target.Node, Exp: upload.ExpiresAt.Unix(), MaxSize: upload.BlockSize}, s.cfg.Security.SigningKey)
		}
	}
}

// uploadPlan starts an upload (open + lock from Milestone 1): it validates the
// path, reserves the file for a single writer, computes the block size and
// decides which DataNodes hold each copy. The file is not visible to anyone
// yet: it only appears after the commit.
func (s *Server) uploadPlan(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Path   string
		Size   int64
		SHA256 string
		Handle string
	}
	if !decode(w, r, &q) {
		return
	}
	p, ok := remote(w, q.Path)
	if !ok {
		return
	}
	if q.Size < 0 || !common.ValidID(q.SHA256) {
		fail(w, 400, "size>=0 and a hexadecimal sha256 are required")
		return
	}
	u := owner(r)
	v := s.state()
	if !v.Dirs[key(u, path.Dir(p))] {
		fail(w, 404, "parent directory not found")
		return
	}
	if v.Dirs[key(u, p)] {
		fail(w, 409, "path is a directory")
		return
	}
	if q.Handle != "" {
		h, e := handleFor(v, u, q.Handle, p, "w")
		if e != nil {
			fail(w, 410, e.Error())
			return
		}
		h.ExpiresAt = time.Now().Add(s.cfg.WriteLeaseTTL)
	}
	if reserved(v, u, p, q.Handle) {
		fail(w, 409, "path already has an active reservation")
		return
	}
	nodes := s.aliveNodes()
	if len(nodes) == 0 {
		fail(w, 503, "no live DataNodes")
		return
	}
	bs := chooseBlockSize(q.Size, len(nodes), s.cfg.BlockSizing)
	sizes := blockSizes(q.Size, bs)
	if len(sizes) > maxBlocksPerFile {
		fail(w, 413, "file would produce too many blocks")
		return
	}
	_, copies := copiesPerBlock(s.cfg.ReplicationFactor, len(s.nodes), len(nodes))
	// In-progress uploads are not on the DataNodes' disks yet: they are added
	// to their usage so the same space is never promised twice.
	for _, other := range v.Uploads {
		if time.Now().Before(other.ExpiresAt) {
			for _, b := range other.Blocks {
				for _, t := range b.Targets {
					for _, n := range nodes {
						if n.NodeID == t.Node {
							n.Used += other.BlockSize
						}
					}
				}
			}
		}
	}
	plans, ok := placeBlocks(nodes, sizes, copies, s.cfg.FullThreshold)
	if !ok {
		fail(w, 507, "not enough space on the DataNodes")
		return
	}
	up := &UploadSession{UploadID: newRandomID(), Owner: u, Path: p, Size: q.Size, SHA256: q.SHA256, BlockSize: bs, NBlocks: len(sizes), ExpiresAt: time.Now().Add(s.cfg.WriteLeaseTTL), Blocks: plans, Handle: q.Handle}
	v.Uploads[up.UploadID] = up
	if !s.persist(w, v) {
		return
	}
	s.attachUploadWriteTokens(up)
	writeJSON(w, 200, up)
}

// uploadRenew extends the reservation while the client keeps uploading. If
// the client dies it stops renewing and the reservation expires on its own.
func (s *Server) uploadRenew(w http.ResponseWriter, r *http.Request) {
	var q struct {
		UploadID string `json:"upload_id"`
	}
	if !decode(w, r, &q) {
		return
	}
	v := s.state()
	up := v.Uploads[q.UploadID]
	if up == nil || up.Owner != owner(r) || time.Now().After(up.ExpiresAt) {
		fail(w, 410, "reservation expired")
		return
	}
	up.ExpiresAt = time.Now().Add(s.cfg.WriteLeaseTTL)
	if h := v.Handles[up.Handle]; h != nil {
		h.ExpiresAt = up.ExpiresAt
	}
	if !s.persist(w, v) {
		return
	}
	s.attachUploadWriteTokens(up)
	writeJSON(w, 200, up)
}

// verifyBlock asks the DataNode, with a HEAD request, whether it holds the
// block intact and with the expected size. If expectedUploader is set, it also
// requires that account to have uploaded the block to that node.
func (s *Server) verifyBlock(node *NodeInfo, block StoredBlock, expectedUploader ...string) bool {
	headers := map[string]string{}
	if len(expectedUploader) > 0 {
		headers["X-Block-Owner"] = expectedUploader[0]
	}
	resp, e := s.sendClusterRequest(s.quickClient, "HEAD", node.URL+"/blocks/"+block.BlockID, nil, headers)
	if e != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200 && resp.Header.Get("X-Block-SHA256") == block.BlockID && resp.Header.Get("Content-Length") == strconv.FormatInt(block.Size, 10)
}

// uploadCommit publishes the file. Instead of trusting the client, it asks
// every DataNode in the plan whether it holds an intact copy and whether this
// account uploaded it. The manifest is published through Raft if every block
// has at least one verified copy. Retrying the commit with the same upload_id
// is safe.
func (s *Server) uploadCommit(w http.ResponseWriter, r *http.Request) {
	var q struct {
		UploadID string        `json:"upload_id"`
		Blocks   []StoredBlock `json:"blocks"`
		SHA256   string        `json:"sha256"`
	}
	if !decode(w, r, &q) {
		return
	}
	u := owner(r)
	v := s.state()
	if f := v.Completed[q.UploadID]; f != nil {
		if f.Owner != u {
			fail(w, 403, "upload belongs to another user")
			return
		}
		if q.SHA256 != f.SHA256 {
			fail(w, 409, "conflicting commit")
			return
		}
		writeJSON(w, 200, map[string]any{"status": "publicado", "path": f.Path, "idempotent": true})
		return
	}
	up := v.Uploads[q.UploadID]
	if up == nil || up.Owner != u || time.Now().After(up.ExpiresAt) {
		fail(w, 410, "invalid or expired reservation")
		return
	}
	if len(q.Blocks) != up.NBlocks || q.SHA256 != up.SHA256 {
		fail(w, 409, "invalid manifest size or SHA")
		return
	}
	sort.Slice(q.Blocks, func(i, j int) bool { return q.Blocks[i].Index < q.Blocks[j].Index })
	expected := blockSizes(up.Size, up.BlockSize)
	for i := range q.Blocks {
		b := &q.Blocks[i]
		if b.Index != i || b.Size != expected[i] || !common.ValidID(b.BlockID) {
			fail(w, 409, fmt.Sprintf("invalid block %d", i))
			return
		}
		verified := []string{}
		for _, t := range up.Blocks[i].Targets {
			n := s.nodes[t.Node]
			if n != nil && s.isAlive(n) && s.verifyBlock(n, *b, u) {
				verified = append(verified, t.Node)
			}
		}
		// As defined in Milestone 1, if a target went down during the upload the
		// surviving copies are published and repair restores the missing ones.
		// A block with no verified copy blocks the publication.
		if len(verified) == 0 {
			fail(w, 409, fmt.Sprintf("block %d is not on any DataNode in the plan", i))
			return
		}
		if len(verified) < len(up.Blocks[i].Targets) {
			log.Printf("block %d of %s published with %d of %d copies; repair will restore the rest", i, up.Path, len(verified), len(up.Blocks[i].Targets))
		}
		b.StoredOn = verified
	}
	if time.Now().After(up.ExpiresAt) {
		fail(w, 410, "reservation expired during verification")
		return
	}
	f := &FileMeta{Path: up.Path, Owner: u, Size: up.Size, SHA256: up.SHA256, BlockSize: up.BlockSize, Blocks: q.Blocks, CreatedAt: time.Now()}
	v.Files[key(u, up.Path)] = f
	v.Completed[q.UploadID] = f
	delete(v.Uploads, q.UploadID)
	if h := v.Handles[up.Handle]; h != nil {
		h.File = f
		h.ExpiresAt = time.Now().Add(s.cfg.WriteLeaseTTL)
	}
	if s.persist(w, v) {
		writeJSON(w, 200, map[string]any{"status": "publicado", "path": up.Path, "replicas_ok": s.liveReplicas(f.Blocks)})
	}
}

// uploadAbort releases the reservation. Blocks already uploaded become
// orphans and are removed by maintenance.
func (s *Server) uploadAbort(w http.ResponseWriter, r *http.Request) {
	var q struct {
		UploadID string `json:"upload_id"`
	}
	if !decode(w, r, &q) {
		return
	}
	v := s.state()
	up := v.Uploads[q.UploadID]
	if up == nil {
		w.WriteHeader(204)
		return
	}
	if up.Owner != owner(r) {
		fail(w, 403, "upload belongs to another user")
		return
	}
	delete(v.Uploads, q.UploadID)
	if s.persist(w, v) {
		w.WriteHeader(204)
	}
}
