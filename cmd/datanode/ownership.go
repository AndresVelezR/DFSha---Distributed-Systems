package main

import (
	"os"
	"path/filepath"
)

// Knowing a block's SHA-256 does not prove having its content. That is why
// the DataNode records which account uploaded each block, and the ControlNode
// checks it before publishing a file. Repair copies do not change ownership.
func (n *Node) ownerPath(id, user string) string {
	return filepath.Join(n.StorageDir, ".owners", id, hashID([]byte(user)))
}
func (n *Node) recordOwner(id, user string) error {
	n.ownersMu.Lock()
	defer n.ownersMu.Unlock()
	p := n.ownerPath(id, user)
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return e
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	return f.Close()
}

// hasOwner has its own lock: it must not wait for an in-flight write or
// inventory, because the leader queries it with a timeout.
func (n *Node) hasOwner(id, user string) bool {
	n.ownersMu.Lock()
	defer n.ownersMu.Unlock()
	_, e := os.Stat(n.ownerPath(id, user))
	return e == nil
}

func (n *Node) removeOwnersLocked(id string) {
	n.ownersMu.Lock()
	defer n.ownersMu.Unlock()
	dir := filepath.Join(n.StorageDir, ".owners", id)
	entries, e := os.ReadDir(dir)
	if e != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && validID(entry.Name()) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	_ = os.Remove(dir)
}
