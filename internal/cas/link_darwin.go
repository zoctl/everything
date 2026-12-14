package cas

import (
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// clonefileat(2), which the syscall package has no name for, and the
// "relative to the working directory" its two names are given with.
const sysClonefileat = 462

var atCwd = -2

// cloneless is set once the cache's volume turns out not to clone: HFS+
// doesn't, nor does a network one.
var cloneless atomic.Bool

// link puts the file src at dst, which mustn't exist: a clone where the
// volume makes them, APFS, as a hard link there costs three times as
// much to make, and it's most of what an action with many inputs waits
// for. A clone shares its blocks with src until one of them is written,
// which neither is.
func link(src, dst string) error {
	if !cloneless.Load() {
		err := clonefile(src, dst)
		if err == nil {
			return nil
		}
		if err == syscall.ENOTSUP || err == syscall.ENOSYS {
			cloneless.Store(true)
		}
	}
	return os.Link(src, dst)
}

func clonefile(src, dst string) error {
	s, err := syscall.BytePtrFromString(src)
	if err != nil {
		return err
	}
	d, err := syscall.BytePtrFromString(dst)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(sysClonefileat, uintptr(atCwd), uintptr(unsafe.Pointer(s)), uintptr(atCwd), uintptr(unsafe.Pointer(d)), 0, 0); e != 0 {
		return e
	}
	return nil
}
