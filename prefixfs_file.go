package backupfs

import (
	"io/fs"
)

var _ File = (*prefixFile)(nil)

// filePath and prefix are expected to be normalized (filepath.Clean) paths
func newPrefixFile(f File, openPath, absolutePath string) File {
	// seemingly on Windows File.Name() and FileInfo.Name() behave differently
	return &prefixFile{
		f:            f,
		openPath:     openPath,
		absolutePath: absolutePath,
	}
}

type prefixFile struct {
	f            File
	openPath     string
	absolutePath string
}

func (pf *prefixFile) Name() string {
	// hide the existence of the prefix
	return pf.openPath
}

func (pf *prefixFile) visibleError(err error) error {
	if err == nil {
		return nil
	}
	return visiblePathError(err, pf.f.Name(), pf.openPath)
}

func (pf *prefixFile) countResult(n int, err error) (int, error) {
	return n, pf.visibleError(err)
}

func (pf *prefixFile) Readdir(count int) ([]fs.FileInfo, error) {
	infos, err := pf.f.Readdir(count)
	return infos, pf.visibleError(err)
}
func (pf *prefixFile) Readdirnames(n int) ([]string, error) {
	names, err := pf.f.Readdirnames(n)
	return names, pf.visibleError(err)
}
func (pf *prefixFile) Stat() (fs.FileInfo, error) {
	fi, err := pf.f.Stat()
	if err != nil {
		return nil, pf.visibleError(err)
	}
	return newPrefixFileInfo(fi, pf.absolutePath), nil
}
func (pf *prefixFile) Sync() error {
	return pf.visibleError(pf.f.Sync())
}
func (pf *prefixFile) Truncate(size int64) error {
	return pf.visibleError(pf.f.Truncate(size))
}
func (pf *prefixFile) WriteString(s string) (int, error) {
	return pf.countResult(pf.f.WriteString(s))
}
func (pf *prefixFile) Close() error {
	return pf.visibleError(pf.f.Close())
}
func (pf *prefixFile) Read(p []byte) (int, error) {
	return pf.countResult(pf.f.Read(p))
}
func (pf *prefixFile) ReadAt(p []byte, off int64) (int, error) {
	return pf.countResult(pf.f.ReadAt(p, off))
}
func (pf *prefixFile) Seek(offset int64, whence int) (int64, error) {
	n, err := pf.f.Seek(offset, whence)
	return n, pf.visibleError(err)
}
func (pf *prefixFile) Write(p []byte) (int, error) {
	return pf.countResult(pf.f.Write(p))
}
func (pf *prefixFile) WriteAt(p []byte, off int64) (int, error) {
	return pf.countResult(pf.f.WriteAt(p, off))
}
