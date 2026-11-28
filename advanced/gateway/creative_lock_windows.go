//go:build windows

package main

import (
	"golang.org/x/sys/windows"
	"os"
)

func lockCreativeStore(path string) (*os.File, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	var o windows.Overlapped
	if e = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &o); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}
func unlockCreativeStore(f *os.File) {
	if f != nil {
		var o windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &o)
		_ = f.Close()
	}
}
func syncCreativeDirectory(path string) error { return nil } // Windows directory handles do not expose POSIX fsync.
