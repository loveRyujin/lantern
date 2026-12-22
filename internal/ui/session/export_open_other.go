//go:build !unix

package session

import "os"

func writeExclusiveFile(path string, body []byte, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return os.ErrExist
		}
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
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
