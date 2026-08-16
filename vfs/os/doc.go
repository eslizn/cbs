// Package osvfs implements vfs.VFS / vfs.File on top of the local file
// system.
//
// Each File holds a small pool of read-only fds plus a single writer fd.
// ReadAt borrows a reader fd, registers a
// goroutine that closes that one fd on ctx.Done(), then issues pread. Cancel
// affects only the borrowed fd; concurrent ReadAt calls are unaffected.
//
// WriteAt / Truncate / Sync are serialised through writeMu and use writeFd.
// Cancelling a writer mid-flight closes writeFd and marks the file closed:
// SQLite write-ahead semantics treat this as "transaction lost / rolled back".
//
// The lock state machine is in-memory per File (cross-goroutine). For
// cross-process interop with sqlite3 CLI on the same path we use OFD locks
// (Linux) on writeFd; see lock_linux.go.
package osvfs
