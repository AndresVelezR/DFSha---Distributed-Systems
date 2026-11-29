package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"dfsha/internal/common"
)

type userContext struct{}

func owner(r *http.Request) string { return r.Context().Value(userContext{}).(string) }

// withAuth validates the client's session token and stores the user in the
// context. It then takes the operation lock (op) and requires this node to be
// the leader.
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, e := common.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), s.cfg.Security.SigningKey)
		if e != nil || c.Kind != "session" || s.users[c.User] == "" {
			fail(w, 401, "invalid or expired token")
			return
		}
		s.op.Lock()
		defer s.op.Unlock()
		if !s.leader(w) {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userContext{}, c.User)))
	}
}

// withClusterKey protects the routes used by DataNodes: they require the
// shared cluster key, which clients do not know. They do not require leadership:
// registration and heartbeats only update the in-memory DataNode list, so a
// follower that wins an election already knows which DataNodes are alive.
func (s *Server) withClusterKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !common.ClusterAuth(r, s.cfg.Security.ClusterKey) {
			fail(w, 401, "invalid cluster key")
			return
		}
		s.op.Lock()
		defer s.op.Unlock()
		next(w, r)
	}
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	d := json.NewDecoder(r.Body)
	if e := d.Decode(v); e != nil {
		fail(w, 400, "invalid JSON")
		return false
	}
	return true
}
