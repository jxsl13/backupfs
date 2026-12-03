package backupfs

import (
	"io/fs"
	"os"
)

func (fsys *BackupFS) Lstat(name string) (fs.FileInfo, error) {
	return fsys.base.Lstat(name)
}

func (fsys *BackupFS) Stat(name string) (fs.FileInfo, error) {
	return fsys.base.Stat(name)
}

func (fsys *BackupFS) Readlink(name string) (string, error) {
	return fsys.base.Readlink(name)
}

// Open opens a file, returning it or an error, if any happens.
// This returns a ready only file
func (fsys *BackupFS) Open(name string) (File, error) {
	return fsys.OpenFile(name, os.O_RDONLY, 0)
}
