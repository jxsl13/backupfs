package backupfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// assert interfaces implemented
var (
	_ FS = (*PrefixFS)(nil)
)

type prefixFSOptions struct {
	// EnableSymlinkEscape makes symlinks point outside of the filesystem abstraction folder
	EnableSymlinkEscape bool
}

type PrefixFSOption func(*prefixFSOptions) error

// PrefixFSWithAllowSymlinkEscape sets whether symlinks are allowed to point outside of the PrefixFS.
// When this option is enabled, all absolute symlink paths will point directly into the root filesystem.
func PrefixFSWithEnableSymlinkEscape(enable bool) PrefixFSOption {
	return func(o *prefixFSOptions) error {
		o.EnableSymlinkEscape = enable
		return nil
	}
}

// NewPrefixFS creates a new file system abstraction that forces any path to be prepended with
// the provided prefix.
// The prefix is the root for both absolute and relative names. Files and native
// filesystem errors report names in this virtual filesystem.
// The prefix path MUST NOT contain a Windows (OS) volume prefix like C:, D:, etc.
// Wrap the base filesystem in a VolumeFS if you want to target a specific volume.
func NewPrefixFS(fsys FS, prefixPath string, opts ...PrefixFSOption) (_ *PrefixFS, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to create PrefixFS: %w", err)
		}
	}()
	prefixPath = filepath.FromSlash(prefixPath)

	options := prefixFSOptions{}

	// unwrap other PrefixFS - required in order to properly support Windows
	// nested drive letters
	if pfs, ok := fsys.(*PrefixFS); ok {
		_, prefixPath, err = pfs.prefixPath(prefixPath)
		if err != nil {
			return nil, err
		}
		fsys = pfs.base

		// inherit options from unwrapped PrefixFS
		options = pfs.opts
	}

	for _, o := range opts {
		err = o(&options)
		if err != nil {
			return nil, err
		}
	}

	absPrefixPath, err := filepath.Abs(prefixPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create absolute path from provided path %s: %w", prefixPath, err)
	}

	return &PrefixFS{
		prefix: absPrefixPath,
		base:   fsys,
		opts:   options,
	}, nil
}

// PrefixFS, contrary to BasePathFS, does abstract away the existence of a base path.
// The prefixed path is seen as the root directory.
type PrefixFS struct {
	prefix string
	base   FS
	opts   prefixFSOptions
}

// c:\\test -> \\c\\test
func normalizeVolumePath(p string) string {
	volume := filepath.VolumeName(p)
	if volume != "" {
		// interesting for windows, as this backup mechanism does not exactly work
		// with prefixed directories otherwise. A colon is not allowed inisde of the file path.
		// prefix path with volume letter but without the :
		volumeName := strings.TrimRight(volume, ":")
		nameWithoutVolume := p[len(volume):]
		return filepath.Join(separator+strings.ToUpper(volumeName), nameWithoutVolume)
	}
	return p
}

// virtualAbs anchors unqualified names at the root of their virtual volume.
func virtualAbs(name string) (string, error) {
	if name == "" {
		return "", fs.ErrNotExist
	}
	name = filepath.FromSlash(name)
	if filepath.IsAbs(name) {
		return filepath.Clean(name), nil
	}
	volume := filepath.VolumeName(name)
	return filepath.Abs(filepath.Join(volume+separator, name[len(volume):]))
}

// Abs returns an absolute name in the virtual filesystem.
func (s *PrefixFS) Abs(name string) (string, error) {
	return virtualAbs(name)
}

func (s *PrefixFS) prefixPath(name string) (absolute, prefixed string, err error) {
	absolute, err = virtualAbs(name)
	if err != nil {
		return "", "", err
	}
	return absolute, filepath.Join(s.prefix, normalizeVolumePath(absolute)), nil
}

// Translate a native error at the boundary that introduced the physical path.
// Recursive operations can fail at a parent or a child of the requested name.
func visiblePathError(err error, physical, name string) error {
	pe, ok := err.(*fs.PathError)
	if !ok {
		return err
	}
	if pe.Path != physical {
		if child, err := filepath.Rel(physical, pe.Path); err == nil && filepath.IsLocal(child) {
			name = filepath.Join(name, child)
		} else if tail, err := filepath.Rel(pe.Path, physical); err == nil && filepath.IsLocal(tail) {
			for range strings.SplitSeq(tail, separator) {
				name = filepath.Dir(name)
			}
		}
	}
	return &fs.PathError{Op: pe.Op, Path: name, Err: fileErrorCause(pe.Err)}
}

// Create creates a file in the filesystem, returning the file and an
// error, if any happens.
func (s *PrefixFS) Create(name string) (File, error) {
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "create", Path: name, Err: err}
	}
	f, err := s.base.Create(prefixed)
	if err != nil {
		return nil, visiblePathError(err, prefixed, name)
	}

	return newPrefixFile(f, name, abs), nil
}

// Mkdir creates a directory in the filesystem, return an error if any
// happens.
func (s *PrefixFS) Mkdir(name string, perm fs.FileMode) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: name, Err: err}
	}
	return visiblePathError(s.base.Mkdir(prefixed, perm), prefixed, name)
}

// MkdirAll creates a directory path and all parents that does not exist
// yet.
func (s *PrefixFS) MkdirAll(name string, perm fs.FileMode) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "mkdir_all", Path: name, Err: err}
	}

	return visiblePathError(s.base.MkdirAll(prefixed, perm), prefixed, name)
}

// Open opens a file, returning it or an error, if any happens.
// This returns a ready only file
func (s *PrefixFS) Open(name string) (File, error) {
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}

	f, err := s.base.Open(prefixed)
	if err != nil {
		return nil, visiblePathError(err, prefixed, name)
	}

	return newPrefixFile(f, name, abs), nil
}

// OpenFile opens a file using the given flags and the given mode.
func (s *PrefixFS) OpenFile(name string, flag int, perm fs.FileMode) (File, error) {
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open_file", Path: name, Err: err}
	}

	f, err := s.base.OpenFile(prefixed, flag, perm)
	if err != nil {
		return nil, visiblePathError(err, prefixed, name)
	}

	return newPrefixFile(f, name, abs), nil
}

// Remove removes a file identified by name, returning an error, if any
// happens.
func (s *PrefixFS) Remove(name string) error {
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "remove", Path: name, Err: err}
	}

	// Prevent removing the root directory of the PrefixFS
	// This would make the filesystem inconsistent
	if filepath.Dir(abs) == abs {
		return &fs.PathError{Op: "remove", Path: name, Err: syscall.EPERM}
	}

	return visiblePathError(s.base.Remove(prefixed), prefixed, name)
}

// RemoveAll removes a directory path and any children it contains. It
// does not fail if the path does not exist (return nil).
func (s *PrefixFS) RemoveAll(name string) error {
	if name == "" {
		return nil
	}
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "remove_all", Path: name, Err: err}
	}

	// Prevent removing the root directory of the PrefixFS
	// This would make the filesystem inconsistent
	if filepath.Dir(abs) == abs {
		return &fs.PathError{Op: "remove_all", Path: name, Err: syscall.EPERM}
	}

	return visiblePathError(s.base.RemoveAll(prefixed), prefixed, name)
}

// Rename renames a file.
func (s *PrefixFS) Rename(oldname, newname string) (err error) {
	defer func() {
		if err != nil {
			err = &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fileErrorCause(err)}
		}
	}()
	oldAbs, oldpath, err := s.prefixPath(oldname)
	if err != nil {
		return err
	}
	newAbs, newpath, err := s.prefixPath(newname)
	if err != nil {
		return err
	}
	if filepath.Dir(oldAbs) == oldAbs || filepath.Dir(newAbs) == newAbs {
		return syscall.EPERM
	}
	return s.base.Rename(oldpath, newpath)
}

// Stat returns a FileInfo describing the named file, or an error, if any
// happens.
func (s *PrefixFS) Stat(name string) (fs.FileInfo, error) {
	abs, prefixed, err := s.prefixPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}

	fi, err := s.base.Stat(prefixed)
	if err != nil {
		return nil, visiblePathError(err, prefixed, name)
	}

	return newPrefixFileInfo(fi, abs), nil
}

// The name of this FileSystem
func (s *PrefixFS) Name() string {
	return "PrefixFS"
}

// Chmod changes the mode of the named file to mode.
func (s *PrefixFS) Chmod(name string, mode fs.FileMode) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return err
	}

	return visiblePathError(s.base.Chmod(prefixed, mode), prefixed, name)
}

// Chown changes the uid and gid of the named file.
func (s *PrefixFS) Chown(name string, uid, gid int) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "chown", Path: name, Err: err}
	}

	return visiblePathError(s.base.Chown(prefixed, uid, gid), prefixed, name)
}

// Chtimes changes the access and modification times of the named file
func (s *PrefixFS) Chtimes(name string, atime, mtime time.Time) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "chtimes", Path: name, Err: err}
	}
	return visiblePathError(s.base.Chtimes(prefixed, atime, mtime), prefixed, name)
}

// Lstat will call Lstat if the filesystem itself is, or it delegates to, the os filesystem.
// Else it will call Stat.
// In addtion to the FileInfo, it will return a boolean telling whether Lstat was called or not.
func (s *PrefixFS) Lstat(name string) (fs.FileInfo, error) {
	absolute, prefixed, err := s.prefixPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}

	fi, err := s.base.Lstat(prefixed)
	if err != nil {
		return nil, visiblePathError(err, prefixed, name)
	}
	return newPrefixFileInfo(fi, absolute), nil
}

// Symlink changes the access and modification times of the named file
// On Windows root relative symlinks ( \\User\\abs\\...) will be converted to relative (..\\abc\\... ) symlinks.

func (s *PrefixFS) Symlink(oldname, newname string) (err error) {
	defer func() {
		if err != nil {
			err = &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fileErrorCause(err)}
		}
	}()
	// links may be relative paths
	newAbs, newPathPrefixed, err := s.prefixPath(newname)
	if err != nil {
		return err
	}

	if s.opts.EnableSymlinkEscape {
		// make symlinks point outside of the prefix fs
		// just create the symlink as is but inside the prefixed fs
		err = s.base.Symlink(oldname, newPathPrefixed)
		if err != nil {
			return err
		}
		return nil
	} else if isAbs(oldname) || strings.HasPrefix(filepath.FromSlash(oldname), separator) {
		_, oldPathPrefixed, err := s.prefixPath(oldname)
		if err != nil {
			return err
		}
		err = s.base.Symlink(oldPathPrefixed, newPathPrefixed)
		if err != nil {
			return err
		}
		return nil
	}

	// symlink is relative
	newAbsDirPath := filepath.Dir(newAbs)
	oldAbs := filepath.Join(newAbsDirPath, oldname)

	_, _, err = s.prefixPath(oldAbs)
	if err != nil {
		return err
	}

	rel, err := filepath.Rel(newAbsDirPath, oldAbs)
	if err != nil {
		return err
	}

	err = s.base.Symlink(rel, newPathPrefixed)
	if err != nil {
		return err
	}
	return nil
}

// Readlink only returns absolute or relative paths, never root relative paths.
func (s *PrefixFS) Readlink(name string) (_ string, err error) {
	defer func() {
		if err != nil {
			err = &fs.PathError{Op: "readlink", Path: name, Err: fileErrorCause(err)}
		}
	}()
	_, prefixedNewPath, err := s.prefixPath(name)
	if err != nil {
		return "", err
	}

	oldname, err := s.base.Readlink(prefixedNewPath)
	if err != nil {
		return "", err
	}
	cleanedOldname := filepath.Clean(filepath.FromSlash(oldname))

	if s.opts.EnableSymlinkEscape {
		// in this case we return just what we got from the symlink
		return cleanedOldname, nil
	} else if isAbs(cleanedOldname) {
		rel, err := filepath.Rel(s.prefix, cleanedOldname)
		if err != nil || !filepath.IsLocal(rel) {
			return "", fs.ErrNotExist
		}
		return virtualLinkPath(rel), nil
	}

	return cleanedOldname, nil
}

func (s *PrefixFS) Lchown(name string, uid, gid int) error {
	_, prefixed, err := s.prefixPath(name)
	if err != nil {
		return &fs.PathError{Op: "lchown", Path: name, Err: err}
	}

	return visiblePathError(s.base.Lchown(prefixed, uid, gid), prefixed, name)
}

// Windows stores a virtual drive as the first directory below the prefix.
func virtualLinkPath(rel string) string {
	if rel == "." {
		return separator
	}
	if filepath.Separator == '\\' {
		drive, rest, _ := strings.Cut(rel, separator)
		return filepath.Join(drive+":"+separator, rest)
	}
	return separator + rel
}

// PrefixPath joins two paths together, making sure the resulting path is absolute
// and normalized (volume names are converted to root relative paths).
// On Windows the volume name is preserved, but the colon is removed.
func PrefixPath(prefix, name string) (string, error) {
	absolute, err := virtualAbs(name)
	if err != nil {
		return "", fmt.Errorf("failed to make path absolute %s: %w", name, err)
	}
	absolute = normalizeVolumePath(absolute)
	absolute = filepath.Join(prefix, absolute)
	return absolute, nil
}
