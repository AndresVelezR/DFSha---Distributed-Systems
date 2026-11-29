package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"dfsha/internal/common"

	"github.com/hashicorp/raft"
)

// retiredReplica is a copy that is no longer an active location (because of
// rebalancing or because it was surplus) and is physically deleted after At.
type retiredReplica struct {
	Node, Block string
	At          time.Time
}

// Server is a ControlNode. Metadata (State) lives in the Raft state machine
// and is identical on all three ControlNodes. Everything else is the leader's
// local memory and rebuilds itself: DataNodes send heartbeats to the new
// leader and inventories are requested again.
type Server struct {
	cfg  Config
	fsm  *metadataFSM
	raft *raft.Raft

	// op serializes requests: each one reads the state, decides and publishes
	// it through Raft without another request interleaving.
	op sync.Mutex

	nodes       map[string]*NodeInfo // known DataNodes, by node_id
	retired     map[string]retiredReplica
	orphanSince map[string]time.Time
	users       map[string]string             // username -> bcrypt hash
	peerHTTP    map[raft.ServerAddress]string // Raft address -> API URL
	started     time.Time

	client      *http.Client // block copies between DataNodes
	quickClient *http.Client // short requests: a hung node does not stall the leader
}

func newServer(cfg Config) *Server {
	quick := *common.HTTPClient(cfg.Security)
	quick.Timeout = 10 * time.Second
	return &Server{
		cfg:         cfg,
		fsm:         &metadataFSM{state: emptyState()},
		nodes:       map[string]*NodeInfo{},
		retired:     map[string]retiredReplica{},
		orphanSince: map[string]time.Time{},
		users:       map[string]string{},
		peerHTTP:    map[raft.ServerAddress]string{},
		started:     time.Now(),
		client:      common.HTTPClient(cfg.Security),
		quickClient: &quick,
	}
}

// state returns a copy of the committed state. Handlers modify the copy and
// publish it with save; the original only changes when Raft applies it.
func (s *Server) state() *State {
	s.fsm.mu.RLock()
	defer s.fsm.mu.RUnlock()
	b, _ := json.Marshal(s.fsm.state)
	var v State
	_ = json.Unmarshal(b, &v)
	return &v
}

// save replicates the new state through Raft. It returns once a majority of
// ControlNodes has stored it on disk and the state machine has accepted it.
func (s *Server) save(v *State) error {
	v.Revision++
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	f := s.raft.Apply(b, 5*time.Second)
	if e = f.Error(); e != nil {
		return e
	}
	if e, ok := f.Response().(error); ok {
		return e
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("POST /auth/login", s.login)

	// Client routes: require a session token and that this node is the leader.
	client := map[string]http.HandlerFunc{
		"GET /fs/ls":                s.fsLS,
		"POST /fs/mkdir":            s.fsMkdir,
		"DELETE /fs/rmdir":          s.fsRmdir,
		"DELETE /fs/rm":             s.fsRM,
		"POST /fs/mv":               s.fsMV,
		"GET /fs/stat":              s.fsStat,
		"POST /files/upload/plan":   s.uploadPlan,
		"POST /files/upload/renew":  s.uploadRenew,
		"POST /files/upload/commit": s.uploadCommit,
		"POST /files/upload/abort":  s.uploadAbort,
		"GET /files/download/plan":  s.downloadPlan,
		"POST /files/open":          s.openFile,
		"POST /files/lock":          s.lockFile,
		"POST /files/renew":         s.renewHandle,
		"POST /files/close":         s.closeFile,
		"GET /cluster/status":       s.status,
	}
	for route, fn := range client {
		mux.HandleFunc(route, s.withAuth(fn))
	}

	// DataNode routes: require the cluster key.
	cluster := map[string]http.HandlerFunc{
		"POST /cluster/register":    s.clusterRegister,
		"POST /cluster/heartbeat":   s.clusterHeartbeat,
		"POST /cluster/blockreport": s.clusterBlockReport,
	}
	for route, fn := range cluster {
		mux.HandleFunc(route, s.withClusterKey(fn))
	}
	return mux
}

func (s *Server) aliveNodes() []*NodeInfo {
	v := []*NodeInfo{}
	for _, n := range s.nodes {
		if s.isAlive(n) {
			copyN := *n
			v = append(v, &copyN)
		}
	}
	return v
}

func (s *Server) isAlive(n *NodeInfo) bool { return time.Since(n.LastSeen) <= s.cfg.HeartbeatTimeout() }

// leader checks that this node is the leader, still has a majority and has
// applied everything committed. Otherwise it answers 503 with the leader's URL
// so the client retries there.
func (s *Server) leader(w http.ResponseWriter) bool {
	if s.raft == nil || s.raft.State() != raft.Leader {
		addr, _ := s.raft.LeaderWithID()
		common.JSON(w, 503, map[string]any{"error": "this ControlNode is not the leader", "leader": s.peerHTTP[addr]})
		return false
	}
	if e := s.raft.VerifyLeader().Error(); e != nil {
		fail(w, 503, "no ControlNode majority")
		return false
	}
	if e := s.raft.Barrier(3 * time.Second).Error(); e != nil {
		fail(w, 503, "metadata unavailable")
		return false
	}
	return true
}

func (s *Server) persist(w http.ResponseWriter, v *State) bool {
	if e := s.save(v); e != nil {
		fail(w, 503, "could not commit the operation; retry")
		return false
	}
	return true
}
