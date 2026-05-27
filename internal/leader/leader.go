// Package leader implements distributed leader election for pve-drs using file locking.
//
// In a Proxmox cluster, all nodes share the /etc/pve/ filesystem via pmxcfs
// (the Proxmox Cluster File System). This package exploits that shared filesystem
// by using flock() on a file in /etc/pve/priv/ - whichever node acquires the
// exclusive lock first becomes the leader.
//
// How it works:
//  1. Every node runs pve-drs and periodically calls IsLeader().
//  2. IsLeader() tries to acquire a non-blocking exclusive file lock (LOCK_EX|LOCK_NB).
//  3. If the lock succeeds, this node becomes the leader and writes its hostname to the file.
//  4. If the lock fails (EWOULDBLOCK), another node already holds it — we're a follower.
//  5. If the leader node goes down, the kernel releases the lock, and the next node
//     to call IsLeader() will acquire it (automatic failover).
//
// This approach requires no external coordination service (no etcd, no Consul) —
// it works purely through the existing Proxmox cluster filesystem.
package leader

import (
	"log"
	"os"
	"syscall"
)

// Elector manages leader election state for a single node.
type Elector struct {
	lockPath string   // Path to the lock file on shared pmxcfs (e.g. /etc/pve/priv/pve-drs.lock)
	hostname string   // This node's hostname (written to lock file when we become leader)
	lockFile *os.File // The open file handle holding our lock (nil if not leader)
	isLeader bool     // Cached leadership state to avoid re-locking every tick
}

// New creates an Elector for the given lock path and hostname.
func New(lockPath, hostname string) *Elector {
	return &Elector{
		lockPath: lockPath,
		hostname: hostname,
	}
}

// IsLeader returns true if this node currently holds the leadership lock.
// If we don't already hold the lock, it attempts to acquire it (non-blocking).
// This is safe to call frequently — once the lock is acquired, subsequent calls
// just return true without any syscall overhead.
func (e *Elector) IsLeader() bool {
	// Fast path: we already hold the lock from a previous call.
	if e.isLeader {
		return true
	}

	// Try to open (or create) the lock file.
	f, err := os.OpenFile(e.lockPath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("leader: cannot open lock file %s: %v", e.lockPath, err)
		return false
	}

	// Attempt a non-blocking exclusive lock.
	// LOCK_EX = exclusive (only one holder)
	// LOCK_NB = non-blocking (return immediately if lock is held by another process)
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		// Another node holds the lock — we're a follower.
		f.Close()
		return false
	}

	// We successfully acquired the lock! We are now the leader.
	// Write our hostname to the file so operators can see who the leader is
	// by reading: cat /etc/pve/priv/pve-drs.lock
	f.Truncate(0)
	f.WriteString(e.hostname + "\n")
	f.Sync()

	// Keep the file handle open to maintain the lock.
	e.lockFile = f
	e.isLeader = true
	log.Printf("leader: acquired leadership (%s)", e.hostname)
	return true
}

// Release explicitly drops the leadership lock.
// Called during graceful shutdown so another node can take over immediately
// instead of waiting for the kernel to release the lock on process exit.
func (e *Elector) Release() {
	if e.lockFile != nil {
		syscall.Flock(int(e.lockFile.Fd()), syscall.LOCK_UN)
		e.lockFile.Close()
		e.lockFile = nil
		e.isLeader = false
		log.Printf("leader: released leadership (%s)", e.hostname)
	}
}
