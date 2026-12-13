//go:build unix

package jobs

import (
	"io/fs"
	"os"
	"syscall"
)

func fileOwner(info fs.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// withLock runs f holding an exclusive lock on base+".steer.lock", so a
// message being queued and a hook taking the queue never interleave.
func withLock(base string, f func() error) error {
	l, err := os.OpenFile(base+".steer.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(l.Fd()), syscall.LOCK_UN)
	return f()
}
