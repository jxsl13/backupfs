package backupfs

import (
	"errors"
	"io/fs"
	"iter"
	"syscall"
)

// reference: os package
var chmodBits fs.FileMode = 0600

func toUID(_ fs.FileInfo) int {
	return -1
}

func toGID(_ fs.FileInfo) int {
	return -1
}

// ignorableError errors that are due to such functions not being implemented on windows
func ignorableChownError(err error) error {
	switch {
	case errors.Is(err, syscall.EWINDOWS):
		return nil
	default:
		return err
	}
}

func ignorableChtimesError(err error) error {
	return err
}

// Windows resolves parent components lexically before directory creation.
func directoriesBeforeDotDot(string) iter.Seq[string] {
	return func(func(string) bool) {}
}

func retryReadOnlyDir(fsys FS, path string, info fs.FileInfo, err error) error {
	// Windows denies removal of a directory with the read-only attribute.
	if !errors.Is(err, fs.ErrPermission) || !info.IsDir() || info.Mode()&0200 != 0 {
		return err
	}
	mode := info.Mode().Perm()
	if err := fsys.Chmod(path, mode|0200); err != nil {
		return err
	}
	if err := fsys.Remove(path); err != nil && !isNotFoundError(err) {
		return errors.Join(err, fsys.Chmod(path, mode))
	}
	return nil
}
