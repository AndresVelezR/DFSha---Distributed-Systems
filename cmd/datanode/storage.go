package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

// blockFormatPrefix identifies the version of the on-disk encrypted format.
var blockFormatPrefix = []byte("DFSHA1\x00")
var errCapacity = errors.New("insufficient capacity")

func validID(id string) bool {
	if len(id) != sha256.Size*2 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func hashID(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// store saves an encrypted block. The lock is only held to decide and reserve
// the space, and at the end to publish the file. Encrypting, writing and
// syncing 64 MiB to disk happens outside it, so heartbeats and other writes do
// not wait. The block is written to a temporary file and renamed at the end:
// it is never visible half-written and reads do not need the lock.
func (n *Node) store(id string, plain []byte) (bool, error) {
	p := filepath.Join(n.StorageDir, id)
	size := int64(len(plain))

	n.storageMu.Lock()
	if existing, err := n.readBlock(id); err == nil {
		n.storageMu.Unlock()
		if !bytes.Equal(existing, plain) {
			return false, errors.New("conflicts with an immutable block")
		}
		return false, nil
	} else if !os.IsNotExist(err) {
		log.Printf("repairing corrupt copy %s: %v", id, err)
	}
	_, used := n.scanBlockInventory()
	if size > n.Capacity-used-n.reservedWriteBytes {
		n.storageMu.Unlock()
		return false, errCapacity
	}
	n.reservedWriteBytes += size
	n.storageMu.Unlock()
	defer func() {
		n.storageMu.Lock()
		n.reservedWriteBytes -= size
		n.storageMu.Unlock()
	}()

	sealed, err := n.encrypt(id, plain)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(n.StorageDir, ".block-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	_, writeErr := tmp.Write(sealed)
	if writeErr == nil {
		writeErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if writeErr != nil {
		return false, writeErr
	}
	if closeErr != nil {
		return false, closeErr
	}

	n.storageMu.Lock()
	defer n.storageMu.Unlock()
	if _, err := os.Stat(p); err == nil {
		// Another upload of the same block finished first: if its copy is valid
		// there is nothing to do. If it is corrupt, it is replaced.
		if _, err := n.readBlock(id); err == nil {
			return false, nil
		}
		if err := os.Remove(p); err != nil {
			return false, err
		}
	}
	if err := os.Rename(tmpName, p); err != nil {
		return false, err
	}
	// The block was checked against its SHA-256 on arrival: it is marked as
	// verified so the inventory does not decrypt it again.
	if info, err := os.Stat(p); err == nil {
		n.remember(id, verifiedFile{diskSize: info.Size(), modTime: info.ModTime(), size: size})
	}
	// Directory fsync on Unix. Windows rejects it; the file itself was already
	// synced before publishing on both platforms.
	if dir, err := os.Open(n.StorageDir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return true, nil
}

func (n *Node) gcm() (cipher.AEAD, error) {
	if len(n.Config.EncryptionKey) != 32 {
		return nil, errors.New("invalid AES-256 key")
	}
	block, err := aes.NewCipher(n.Config.EncryptionKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (n *Node) encrypt(id string, plain []byte) ([]byte, error) {
	gcm, err := n.gcm()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := append(append([]byte{}, blockFormatPrefix...), nonce...)
	return gcm.Seal(sealed, nonce, plain, []byte(id)), nil
}

// readBlock reads, decrypts and verifies a block. A published block never
// changes, so it can be read without the mutex.
func (n *Node) readBlock(id string) ([]byte, error) {
	f, err := os.Open(filepath.Join(n.StorageDir, id))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gcm, err := n.gcm()
	if err != nil {
		return nil, err
	}
	maxSealed := maxBlockSize + int64(len(blockFormatPrefix)+gcm.NonceSize()+gcm.Overhead())
	sealed, err := io.ReadAll(io.LimitReader(f, maxSealed+1))
	if err != nil {
		return nil, err
	}
	start := len(blockFormatPrefix)
	if int64(len(sealed)) > maxSealed || len(sealed) < start+gcm.NonceSize()+gcm.Overhead() || !bytes.Equal(sealed[:start], blockFormatPrefix) {
		return nil, errors.New("invalid encrypted block format")
	}
	nonce := sealed[start : start+gcm.NonceSize()]
	plain, err := gcm.Open(nil, nonce, sealed[start+gcm.NonceSize():], []byte(id))
	if err != nil {
		return nil, errors.New("AES-GCM authentication failed")
	}
	if hashID(plain) != id {
		return nil, errors.New("SHA-256 integrity check failed")
	}
	return plain, nil
}

// localInventory does not take the storage lock: the heartbeat uses it and
// must not fall behind while blocks are being stored. Reading the directory is
// safe because blocks are published with an atomic rename.
func (n *Node) localInventory() ([]blockInfo, int64) {
	return n.scanBlockInventory()
}

// verifiedFile remembers that a block file was already decrypted and
// verified, and what it looked like on disk at that moment.
type verifiedFile struct {
	diskSize int64
	modTime  time.Time
	size     int64 // plaintext block size in bytes
}

// scanBlockInventory lists the valid blocks and the bytes they use. Each
// block is fully verified once; while its file keeps the same size and
// modification time, that result is reused. This way the heartbeat, which asks
// for the inventory every few seconds, does not decrypt the whole disk again,
// and a copy tampered with on disk is verified again and excluded.
func (n *Node) scanBlockInventory() ([]blockInfo, int64) {
	blocks := []blockInfo{}
	var used int64
	entries, err := os.ReadDir(n.StorageDir)
	if err != nil {
		log.Printf("read inventory %s: %v", n.ID, err)
		return blocks, used
	}
	present := map[string]bool{}
	for _, e := range entries {
		id := e.Name()
		if e.IsDir() || !validID(id) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		present[id] = true
		cached, ok := n.cached(id, info)
		if !ok {
			plain, err := n.readBlock(id)
			if err != nil {
				log.Printf("excluding corrupt block %s: %v", id, err)
				n.forgetVerified(id)
				continue
			}
			cached = verifiedFile{diskSize: info.Size(), modTime: info.ModTime(), size: int64(len(plain))}
			n.remember(id, cached)
		}
		blocks = append(blocks, blockInfo{BlockID: id, Size: cached.size})
		used += cached.size
	}
	n.cacheMu.Lock()
	for id := range n.verified {
		if !present[id] {
			delete(n.verified, id)
		}
	}
	n.cacheMu.Unlock()
	return blocks, used
}

// cached returns a block's stored verification if its file has not changed
// size or modification time since then.
func (n *Node) cached(id string, info os.FileInfo) (verifiedFile, bool) {
	n.cacheMu.Lock()
	defer n.cacheMu.Unlock()
	c, ok := n.verified[id]
	return c, ok && c.diskSize == info.Size() && c.modTime.Equal(info.ModTime())
}

func (n *Node) remember(id string, v verifiedFile) {
	n.cacheMu.Lock()
	defer n.cacheMu.Unlock()
	if n.verified == nil {
		n.verified = map[string]verifiedFile{}
	}
	n.verified[id] = v
}

// verifiedSize reports, without decrypting, whether the block is verified and
// unchanged on disk. HEAD uses it, and the leader calls HEAD when committing
// uploads.
func (n *Node) verifiedSize(id string) (int64, bool) {
	info, err := os.Stat(filepath.Join(n.StorageDir, id))
	if err != nil {
		return 0, false
	}
	c, ok := n.cached(id, info)
	return c.size, ok
}

// forgetVerified forces a block to be verified again, for example after a
// read found it corrupt.
func (n *Node) forgetVerified(id string) {
	n.cacheMu.Lock()
	delete(n.verified, id)
	n.cacheMu.Unlock()
}
