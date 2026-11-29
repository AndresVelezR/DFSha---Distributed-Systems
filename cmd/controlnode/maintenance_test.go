package main

import (
	"testing"
	"time"
)

// A retired copy still uses disk but must not count for rebalancing;
// otherwise the source node would still look full.
func TestRetainedCopiesDoNotCauseRebalanceOscillation(t *testing.T) {
	s := &Server{retired: map[string]retiredReplica{"n:old": {Node: "n", Block: "old", At: time.Now().Add(time.Minute)}}}
	n := &NodeInfo{NodeID: "n", Used: 300, Blocks: map[string]int64{"old": 100, "active": 200}}
	if got := s.balanceUsed(n); got != 200 {
		t.Fatalf("active usage %d, expected 200", got)
	}
	if n.Used != 300 {
		t.Fatal("actual disk usage changed")
	}
	delete(n.Blocks, "old")
	if s.balanceUsed(n) != 300 {
		t.Fatal("a retired copy that no longer exists was subtracted")
	}
}

func TestExpireLeasesKeepsLiveUploads(t *testing.T) {
	now := time.Now()
	v := emptyState()
	v.Uploads["expired"] = &UploadSession{ExpiresAt: now.Add(-time.Second)}
	v.Uploads["alive"] = &UploadSession{ExpiresAt: now.Add(time.Minute)}
	v.Handles["h"] = &Handle{ExpiresAt: now.Add(-time.Second)}
	changed, uploading := expireLeases(v, now)
	if !changed || !uploading {
		t.Fatalf("changed=%v uploading=%v, expected both true", changed, uploading)
	}
	if v.Uploads["expired"] != nil || v.Uploads["alive"] == nil || len(v.Handles) != 0 {
		t.Fatal("did not expire exactly the stale reservations and handles")
	}
}
