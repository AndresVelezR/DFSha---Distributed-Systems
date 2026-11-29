package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/raft"
)

// Maintenance: every MAINTENANCE_MS the leader checks the cluster in this order.
//  1. Expires abandoned upload reservations and handles.
//  2. Asks every live DataNode for its actual block inventory.
//  3. Repairs: if a block has fewer copies than desired, copies it between
//     DataNodes. If it has too many, retires the surplus.
//  4. Rebalances: if usage between the fullest and the emptiest node differs
//     by more than REBALANCE_THRESHOLD_PERCENT, moves one block.
//  5. Publishes the new map through Raft and only then deletes retired copies
//     and orphan blocks that have exceeded GC_GRACE_SECONDS.
//
// Each pass moves at most one block to bound background traffic.

func (s *Server) maintenanceLoop() {
	tick := time.NewTicker(s.cfg.MaintenanceInterval)
	defer tick.Stop()
	for range tick.C {
		s.op.Lock()
		if s.raft.State() == raft.Leader && s.raft.VerifyLeader().Error() == nil && s.raft.Barrier(3*time.Second).Error() == nil {
			s.maintain()
		}
		s.op.Unlock()
	}
}

func (s *Server) maintain() {
	v := s.state()
	changed, uploading := expireLeases(v, time.Now())
	nodes := s.refreshInventories()
	desired, _ := copiesPerBlock(s.cfg.ReplicationFactor, len(s.nodes), len(nodes))
	desired = min(desired, len(nodes))

	repaired, moved := s.repairReplicas(v, nodes, desired, uploading)
	changed = changed || repaired
	if !moved && !uploading && s.rebalanceOne(v, nodes, desired) {
		changed = true
	}
	if changed {
		if e := s.save(v); e != nil {
			log.Printf("maintenance: could not publish the map: %v", e)
			return
		}
	}
	// While an upload is in progress its blocks are not known yet, so nothing
	// is deleted: a freshly uploaded block could look like garbage.
	if uploading {
		return
	}
	refs := referencedBlocks(v)
	s.deleteRetired(refs, nodes, desired)
	s.collectOrphans(refs, nodes)
}

// expireLeases removes expired reservations and handles. It reports whether
// the state changed and whether any upload is still in progress.
func expireLeases(v *State, now time.Time) (changed, uploading bool) {
	for id, up := range v.Uploads {
		if now.After(up.ExpiresAt) {
			delete(v.Uploads, id)
			changed = true
		} else {
			uploading = true
		}
	}
	for id, h := range v.Handles {
		if now.After(h.ExpiresAt) {
			delete(v.Handles, id)
			changed = true
		}
	}
	return changed, uploading
}

// refreshInventories fetches the inventory of the live DataNodes and returns
// those that answered. Copy decisions are made only over them.
func (s *Server) refreshInventories() []*NodeInfo {
	verified := []*NodeInfo{}
	for _, alive := range s.aliveNodes() {
		n := s.nodes[alive.NodeID]
		if s.inventory(n) {
			verified = append(verified, n)
		}
	}
	return verified
}

func (s *Server) inventory(n *NodeInfo) bool {
	resp, e := s.sendClusterRequest(s.quickClient, "GET", n.URL+"/inventory", nil, nil)
	if e != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	var q struct {
		Used     int64 `json:"used"`
		Capacity int64 `json:"capacity"`
		Blocks   []struct {
			BlockID string `json:"block_id"`
			Size    int64  `json:"size"`
		} `json:"blocks"`
	}
	if json.NewDecoder(resp.Body).Decode(&q) != nil {
		return false
	}
	n.Blocks = map[string]int64{}
	for _, b := range q.Blocks {
		n.Blocks[b.BlockID] = b.Size
	}
	n.Used = q.Used
	n.Capacity = q.Capacity
	return true
}

// referencedBlocks are the blocks someone may still need: those of published
// files and those of versions an open handle is still reading.
func referencedBlocks(v *State) map[string]StoredBlock {
	refs := map[string]StoredBlock{}
	eachBlock(v, func(b *StoredBlock) { refs[b.BlockID] = *b })
	return refs
}

func eachBlock(v *State, fn func(*StoredBlock)) {
	for _, f := range v.Files {
		for i := range f.Blocks {
			fn(&f.Blocks[i])
		}
	}
	for _, h := range v.Handles {
		if h.File != nil && time.Now().Before(h.ExpiresAt) {
			for i := range h.File.Blocks {
				fn(&h.File.Blocks[i])
			}
		}
	}
}

// repairReplicas compares, block by block, how many valid copies exist with
// how many are desired. It restores a missing copy or retires the surplus, and
// records in the metadata where each block actually lives.
func (s *Server) repairReplicas(v *State, nodes []*NodeInfo, desired int, uploading bool) (changed, moved bool) {
	now := time.Now()
	for id, b := range referencedBlocks(v) {
		holders, retired := s.holdersOf(id, b.Size, nodes)
		// A retired copy that still exists counts again if it is needed.
		for _, n := range retired {
			if len(holders) >= desired {
				break
			}
			delete(s.retired, n.NodeID+":"+id)
			holders = append(holders, n)
		}
		if len(holders) > desired && desired > 0 && !uploading {
			sortByOccupancy(holders, func(n *NodeInfo) int64 { return n.Used })
			for _, n := range holders[desired:] {
				s.retire(n.NodeID, id, now)
			}
			holders = holders[:desired]
			moved = true
		}
		if len(holders) == 0 {
			continue
		}
		if len(holders) < desired && !moved {
			if dst := s.repairTarget(id, b.Size, nodes); dst != nil && s.copyBlock(holders[0], dst, b) {
				holders = append(holders, dst)
				moved = true
				log.Printf("repair block=%s target=%s", id, dst.NodeID)
			}
		}
		ids := make([]string, 0, len(holders))
		for _, n := range holders {
			ids = append(ids, n.NodeID)
		}
		eachBlock(v, func(x *StoredBlock) {
			if x.BlockID == id && !sameIDs(x.StoredOn, ids) {
				x.StoredOn = append([]string{}, ids...)
				changed = true
			}
		})
	}
	return changed, moved
}

// holdersOf returns the nodes holding the block with the correct size,
// separating active copies from retired ones waiting for deletion.
func (s *Server) holdersOf(id string, size int64, nodes []*NodeInfo) (active, retired []*NodeInfo) {
	for _, n := range nodes {
		if z, ok := n.Blocks[id]; ok && z == size {
			if _, r := s.retired[n.NodeID+":"+id]; r {
				retired = append(retired, n)
			} else {
				active = append(active, n)
			}
		}
	}
	return active, retired
}

// repairTarget picks the least used node that does not hold the block and can
// receive it without crossing the usage threshold.
func (s *Server) repairTarget(id string, size int64, nodes []*NodeInfo) *NodeInfo {
	candidates := append([]*NodeInfo(nil), nodes...)
	sortByOccupancy(candidates, func(n *NodeInfo) int64 { return n.Used })
	for _, n := range candidates {
		if _, has := n.Blocks[id]; !has && s.fits(n, size) {
			return n
		}
	}
	return nil
}

// rebalanceOne moves one block from the fullest node to the emptiest if the
// difference exceeds the threshold. It copies and verifies first; the old copy
// is retired and deleted later, never before the new map is published.
func (s *Server) rebalanceOne(v *State, nodes []*NodeInfo, desired int) bool {
	if len(nodes) < 2 {
		return false
	}
	sorted := append([]*NodeInfo(nil), nodes...)
	sortByOccupancy(sorted, s.balanceUsed)
	lo, hi := sorted[0], sorted[len(sorted)-1]
	gap := s.occupancy(hi, s.balanceUsed(hi)) - s.occupancy(lo, s.balanceUsed(lo))
	if gap <= s.cfg.RebalanceThreshold {
		return false
	}
	for id, b := range referencedBlocks(v) {
		_, onHi := hi.Blocks[id]
		_, onLo := lo.Blocks[id]
		nextGap := s.occupancy(hi, s.balanceUsed(hi)-b.Size) - s.occupancy(lo, s.balanceUsed(lo)+b.Size)
		if !onHi || onLo || !contains(b.StoredOn, hi.NodeID) || len(b.StoredOn) < desired ||
			!s.fits(lo, b.Size) || nextGap < 0 || nextGap >= gap {
			continue
		}
		if !s.copyBlock(hi, lo, b) {
			continue
		}
		eachBlock(v, func(x *StoredBlock) {
			if x.BlockID == id {
				ids := []string{}
				for _, n := range x.StoredOn {
					if n != hi.NodeID {
						ids = append(ids, n)
					}
				}
				x.StoredOn = append(ids, lo.NodeID)
			}
		})
		s.retire(hi.NodeID, id, time.Now())
		log.Printf("rebalance block=%s source=%s target=%s", id, hi.NodeID, lo.NodeID)
		return true
	}
	return false
}

// deleteRetired deletes retired copies whose grace period has passed, only if
// the block still has enough valid copies on other nodes.
func (s *Server) deleteRetired(refs map[string]StoredBlock, nodes []*NodeInfo, desired int) {
	now := time.Now()
	for k, d := range s.retired {
		if now.Before(d.At) {
			continue
		}
		n := s.nodes[d.Node]
		if n == nil || !s.isAlive(n) {
			continue
		}
		if b, used := refs[d.Block]; used {
			others := 0
			for _, other := range nodes {
				if size, ok := other.Blocks[d.Block]; ok && size == b.Size && other.NodeID != n.NodeID {
					others++
				}
			}
			if others < max(desired, 1) {
				continue
			}
		}
		if s.raft.VerifyLeader().Error() != nil {
			return
		}
		if s.deleteBlock(n, d.Block) {
			delete(s.retired, k)
		}
	}
}

// collectOrphans deletes blocks no file references: those of deleted files or
// aborted uploads. It waits GC_GRACE_SECONDS since the leader first saw them as
// orphans (tracked in memory, so a new leader starts from zero) and since the
// process started, so it never deletes something a client may still be using
// with an already issued permission.
func (s *Server) collectOrphans(refs map[string]StoredBlock, nodes []*NodeInfo) {
	now := time.Now()
	for _, n := range nodes {
		for id := range n.Blocks {
			key := n.NodeID + ":" + id
			if _, used := refs[id]; used {
				delete(s.orphanSince, key)
				continue
			}
			first, seen := s.orphanSince[key]
			if !seen {
				s.orphanSince[key] = now
				continue
			}
			if now.Sub(first) < s.cfg.GCGrace || time.Since(s.started) < s.cfg.GCGrace {
				continue
			}
			if s.raft.VerifyLeader().Error() != nil {
				return
			}
			if s.deleteBlock(n, id) {
				delete(s.orphanSince, key)
			}
		}
	}
}

// copyBlock tells DataNode src to copy the block to dst, and confirms with dst
// that the copy is intact before counting it.
func (s *Server) copyBlock(src, dst *NodeInfo, b StoredBlock) bool {
	resp, e := s.sendClusterRequest(s.client, "POST", src.URL+"/blocks/"+b.BlockID+"/replicate", map[string]any{"target": Target{Node: dst.NodeID, URL: dst.URL}}, nil)
	if e != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 || !s.verifyBlock(dst, b) {
		return false
	}
	if dst.Blocks == nil {
		dst.Blocks = map[string]int64{}
	}
	dst.Blocks[b.BlockID] = b.Size
	dst.Used += b.Size
	return true
}

func (s *Server) deleteBlock(n *NodeInfo, id string) bool {
	resp, e := s.sendClusterRequest(s.quickClient, "DELETE", n.URL+"/blocks/"+id, nil, nil)
	if e != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false
	}
	delete(n.Blocks, id)
	return true
}

// sendClusterRequest sends a node-to-node request authenticated with the cluster key.
func (s *Server) sendClusterRequest(client *http.Client, method, url string, body any, headers map[string]string) (*http.Response, error) {
	var b bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&b).Encode(body)
	}
	req, e := http.NewRequest(method, url, &b)
	if e != nil {
		return nil, e
	}
	req.Header.Set("X-Cluster-Key", s.cfg.Security.ClusterKey)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

func (s *Server) retire(node, block string, now time.Time) {
	s.retired[node+":"+block] = retiredReplica{Node: node, Block: block, At: now.Add(s.cfg.GCGrace)}
}

// balanceUsed is the usage that counts for rebalancing: it excludes retired
// copies, which still use disk but are no longer active locations. Without
// this, the source node would still look full and rebalancing would move
// blocks back and forth.
func (s *Server) balanceUsed(n *NodeInfo) int64 {
	used := n.Used
	for _, retired := range s.retired {
		if retired.Node == n.NodeID {
			if size, exists := n.Blocks[retired.Block]; exists {
				used -= size
			}
		}
	}
	return max(used, 0)
}

func (s *Server) occupancy(n *NodeInfo, used int64) float64 {
	return float64(used) / float64(max(n.Capacity, 1))
}

func (s *Server) fits(n *NodeInfo, size int64) bool {
	return float64(n.Used+size) <= float64(n.Capacity)*s.cfg.FullThreshold
}

func sortByOccupancy(nodes []*NodeInfo, used func(*NodeInfo) int64) {
	sort.Slice(nodes, func(i, j int) bool {
		return float64(used(nodes[i]))/float64(max(nodes[i].Capacity, 1)) < float64(used(nodes[j]))/float64(max(nodes[j].Capacity, 1))
	})
}

func contains(list []string, item string) bool {
	for _, x := range list {
		if x == item {
			return true
		}
	}
	return false
}

func sameIDs(a, b []string) bool {
	x := append([]string{}, a...)
	y := append([]string{}, b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, ",") == strings.Join(y, ",")
}
