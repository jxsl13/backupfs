package backupfs

import (
	"io/fs"
	"sync"
	"time"
)

// countingFS counts calls at one FS boundary, including calls on the files it opens.
// Name is an accessor on both interfaces and does not access the filesystem.
type countingFS struct {
	FS
	mu    sync.Mutex
	calls map[string]int
}

func newCountingFS(base FS) *countingFS {
	return &countingFS{FS: base, calls: make(map[string]int)}
}

func (c *countingFS) count(op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[op]++
}

// takeCounts starts a fresh interval and returns the completed interval.
func (c *countingFS) takeCounts() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := c.calls
	c.calls = make(map[string]int)
	return counts
}

func (c *countingFS) wrap(file File, err error) (File, error) {
	if err != nil {
		return nil, err
	}
	return &countingFile{File: file, counter: c}, nil
}

func (c *countingFS) Create(name string) (File, error) {
	c.count("Create")
	return c.wrap(c.FS.Create(name))
}

func (c *countingFS) Open(name string) (File, error) {
	c.count("Open")
	return c.wrap(c.FS.Open(name))
}

func (c *countingFS) OpenFile(name string, flag int, perm fs.FileMode) (File, error) {
	c.count("OpenFile")
	return c.wrap(c.FS.OpenFile(name, flag, perm))
}

func (c *countingFS) Mkdir(name string, perm fs.FileMode) error {
	c.count("Mkdir")
	return c.FS.Mkdir(name, perm)
}

func (c *countingFS) MkdirAll(name string, perm fs.FileMode) error {
	c.count("MkdirAll")
	return c.FS.MkdirAll(name, perm)
}

func (c *countingFS) Remove(name string) error {
	c.count("Remove")
	return c.FS.Remove(name)
}

func (c *countingFS) RemoveAll(name string) error {
	c.count("RemoveAll")
	return c.FS.RemoveAll(name)
}

func (c *countingFS) Rename(from, to string) error {
	c.count("Rename")
	return c.FS.Rename(from, to)
}

func (c *countingFS) Stat(name string) (fs.FileInfo, error) {
	c.count("Stat")
	return c.FS.Stat(name)
}

func (c *countingFS) Lstat(name string) (fs.FileInfo, error) {
	c.count("Lstat")
	return c.FS.Lstat(name)
}

func (c *countingFS) Chmod(name string, mode fs.FileMode) error {
	c.count("Chmod")
	return c.FS.Chmod(name, mode)
}

func (c *countingFS) Chown(name string, uid, gid int) error {
	c.count("Chown")
	return c.FS.Chown(name, uid, gid)
}

func (c *countingFS) Chtimes(name string, atime, mtime time.Time) error {
	c.count("Chtimes")
	return c.FS.Chtimes(name, atime, mtime)
}

func (c *countingFS) Symlink(from, to string) error {
	c.count("Symlink")
	return c.FS.Symlink(from, to)
}

func (c *countingFS) Readlink(name string) (string, error) {
	c.count("Readlink")
	return c.FS.Readlink(name)
}

func (c *countingFS) Lchown(name string, uid, gid int) error {
	c.count("Lchown")
	return c.FS.Lchown(name, uid, gid)
}

type countingFile struct {
	File
	counter *countingFS
}

func (f *countingFile) Read(p []byte) (int, error) {
	f.counter.count("File.Read")
	return f.File.Read(p)
}

func (f *countingFile) ReadAt(p []byte, off int64) (int, error) {
	f.counter.count("File.ReadAt")
	return f.File.ReadAt(p, off)
}

func (f *countingFile) Write(p []byte) (int, error) {
	f.counter.count("File.Write")
	return f.File.Write(p)
}

func (f *countingFile) WriteAt(p []byte, off int64) (int, error) {
	f.counter.count("File.WriteAt")
	return f.File.WriteAt(p, off)
}

func (f *countingFile) WriteString(s string) (int, error) {
	f.counter.count("File.WriteString")
	return f.File.WriteString(s)
}

func (f *countingFile) Seek(offset int64, whence int) (int64, error) {
	f.counter.count("File.Seek")
	return f.File.Seek(offset, whence)
}

func (f *countingFile) Stat() (fs.FileInfo, error) {
	f.counter.count("File.Stat")
	return f.File.Stat()
}

func (f *countingFile) Readdir(n int) ([]fs.FileInfo, error) {
	f.counter.count("File.Readdir")
	return f.File.Readdir(n)
}

func (f *countingFile) Readdirnames(n int) ([]string, error) {
	f.counter.count("File.Readdirnames")
	return f.File.Readdirnames(n)
}

func (f *countingFile) Sync() error {
	f.counter.count("File.Sync")
	return f.File.Sync()
}

func (f *countingFile) Truncate(size int64) error {
	f.counter.count("File.Truncate")
	return f.File.Truncate(size)
}

func (f *countingFile) Close() error {
	f.counter.count("File.Close")
	return f.File.Close()
}
