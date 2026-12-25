package wayland

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

func memfdCreate() (int, error) {
	return unix.MemfdCreate("wingtip", 0)
}

func ftruncate(fd int, size int64) error {
	return unix.Ftruncate(fd, size)
}

func mmapAnonymous(fd int, size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("wayland: bad pool size %d", size)
	}
	b, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("wayland: mmap: %w", err)
	}
	return b, nil
}

func munmap(b []byte) {
	if len(b) > 0 {
		_ = unix.Munmap(b)
	}
}

func unixClose(fd int) { _ = unix.Close(fd) }

var _ = unsafe.Pointer(nil)
