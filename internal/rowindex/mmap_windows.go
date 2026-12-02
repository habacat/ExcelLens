//go:build windows

package rowindex

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

func MapFile(f *os.File, size int64) ([]byte, error) {
	if size <= 0 || uint64(size) > uint64(^uint(0)>>1) {
		return nil, errors.New("行索引超过当前平台地址空间")
	}
	handle, err := syscall.CreateFileMapping(syscall.Handle(f.Fd()), nil, syscall.PAGE_READONLY, 0, 0, nil)
	runtime.KeepAlive(f)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(handle)
	address, err := syscall.MapViewOfFile(handle, syscall.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		return nil, err
	}
	// MapViewOfFile returns a native address, not a Go allocation. Store the
	// address into a pointer variable before creating the slice so vet/checkptr
	// do not treat the native handle as Go pointer arithmetic.
	var ptr *byte
	*(*uintptr)(unsafe.Pointer(&ptr)) = address
	return unsafe.Slice(ptr, int(size)), nil
}

func UnmapFile(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return syscall.UnmapViewOfFile(uintptr(unsafe.Pointer(&data[0])))
}
