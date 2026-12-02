//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package rowindex

import (
	"errors"
	"os"
	"runtime"
	"syscall"
)

func MapFile(f *os.File, size int64) ([]byte, error) {
	if size <= 0 || uint64(size) > uint64(^uint(0)>>1) {
		return nil, errors.New("行索引超过当前平台地址空间")
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	runtime.KeepAlive(f)
	return data, err
}

func UnmapFile(data []byte) error { return syscall.Munmap(data) }
