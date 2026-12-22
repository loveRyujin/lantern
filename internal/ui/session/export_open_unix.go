//go:build unix

package session

import (
	"os"
	"syscall"
)

func writeExclusiveFile(path string, body []byte, mode os.FileMode) error {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(mode))
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = syscall.Close(fd)
		_ = os.Remove(path)
		return os.ErrInvalid
	}
	_, err = f.Write(body)
	cerr := f.Close()
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	if cerr != nil {
		_ = os.Remove(path)
		return cerr
	}
	return nil
}
