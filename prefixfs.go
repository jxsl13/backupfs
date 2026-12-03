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
		_, prefixPath, err = pfs.checkedPath(prefixPath, true)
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

// checkedPath verifies the links that the base operation will follow. Operations
// on a directory entry (including Remove and Readlink) keep the last link itself.
func (s *PrefixFS) checkedPath(name string, followFinal bool) (absolute, physical string, err error) {
	absolute, physical, err = s.prefixPath(name)
	if err != nil {
		return "", "", err
	}
	pending, err := filepath.Rel(s.prefix, physical)
	if err != nil || !filepath.IsLocal(pending) {
		return "", "", fs.ErrNotExist
	}
	if s.opts.EnableSymlinkEscape {
		return absolute, physical, nil
	}
	dir := s.prefix
	links := 0
	for pending != "" {
		var part string
		part, pending, _ = strings.Cut(pending, separator)
		switch part {
		case "", ".":
			continue
		case "..":
			if dir == s.prefix {
				return "", "", fs.ErrNotExist
			}
			dir = filepath.Dir(dir)
			continue
		}
		if pending == "" && !followFinal {
			break
		}
		path := filepath.Join(dir, part)
		info, err := s.base.Lstat(path)
		if isNotFoundError(err) {
			// Leave creation and the native missing-path error to the operation.
			// A dangling link cannot supply a directory for subsequent "..".
			if strings.Contains(pending, "..") {
				for component := range strings.SplitSeq(pending, separator) {
					if component == ".." {
						return "", "", fileErrorCause(err)
					}
				}
			}
			break
		}
		if err != nil {
			return "", "", fileErrorCause(err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			dir = path
			continue
		}
		links++
		if links > 255 {
			return "", "", errTooManyLinks
		}
		target, err := s.base.Readlink(path)
		if err != nil {
			return "", "", fileErrorCause(err)
		}
		target = filepath.FromSlash(target)
		if filepath.IsAbs(target) {
			target, err = s.linkBelowRoot(target)
			if err != nil {
				return "", "", err
			}
			dir = s.prefix
		} else if filepath.VolumeName(target) != "" || strings.HasPrefix(target, separator) {
			return "", "", fs.ErrNotExist
		}
		if pending != "" {
			target += separator + pending
		}
		pending = target
	}
	return absolute, physical, nil
}

// Strip only a complete backing root. Keep internal ".." components so link
// traversal processes them in order.
func (s *PrefixFS) linkBelowRoot(target string) (string, error) {
	if target == s.prefix {
		return ".", nil
	}
	prefix := strings.TrimSuffix(s.prefix, separator) + separator
	if rel, ok := strings.CutPrefix(target, prefix); ok {
		return rel, nil
	}
	return "", fs.ErrNotExist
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
	abs, prefixed, err := s.checkedPath(name, true)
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
	_, prefixed, err := s.checkedPath(name, false)
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: name, Err: err}
	}
	return visiblePathError(s.base.Mkdir(prefixed, perm), prefixed, name)
}

// MkdirAll creates a directory path and all parents that does not exist
// yet.
func (s *PrefixFS) MkdirAll(name string, perm fs.FileMode) error {
	_, prefixed, err := s.checkedPath(name, true)
	if err != nil {
		return &fs.PathError{Op: "mkdir_all", Path: name, Err: err}
	}

	return visiblePathError(s.base.MkdirAll(prefixed, perm), prefixed, name)
}

// Open opens a file, returning it or an error, if any happens.
// This returns a ready only file
func (s *PrefixFS) Open(name string) (File, error) {
	abs, prefixed, err := s.checkedPath(name, true)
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
	const exclusiveCreate = os.O_CREATE | os.O_EXCL
	abs, prefixed, err := s.checkedPath(name, flag&exclusiveCreate != exclusiveCreate)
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
	abs, prefixed, err := s.checkedPath(name, false)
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
	abs, prefixed, err := s.checkedPath(name, false)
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
	oldAbs, oldpath, err := s.checkedPath(oldname, false)
	if err != nil {
		return err
	}
	newAbs, newpath, err := s.checkedPath(newname, false)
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
	abs, prefixed, err := s.checkedPath(name, true)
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
	_, prefixed, err := s.checkedPath(name, true)
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: name, Err: err}
	}

	return visiblePathError(s.base.Chmod(prefixed, mode), prefixed, name)
}

// Chown changes the uid and gid of the named file.
func (s *PrefixFS) Chown(name string, uid, gid int) error {
	_, prefixed, err := s.checkedPath(name, true)
	if err != nil {
		return &fs.PathError{Op: "chown", Path: name, Err: err}
	}

	return visiblePathError(s.base.Chown(prefixed, uid, gid), prefixed, name)
}

// Chtimes changes the access and modification times of the named file
func (s *PrefixFS) Chtimes(name string, atime, mtime time.Time) error {
	_, prefixed, err := s.checkedPath(name, true)
	if err != nil {
		return &fs.PathError{Op: "chtimes", Path: name, Err: err}
	}
	return visiblePathError(s.base.Chtimes(prefixed, atime, mtime), prefixed, name)
}

// Lstat will call Lstat if the filesystem itself is, or it delegates to, the os filesystem.
// Else it will call Stat.
// In addtion to the FileInfo, it will return a boolean telling whether Lstat was called or not.
func (s *PrefixFS) Lstat(name string) (fs.FileInfo, error) {
	absolute, prefixed, err := s.checkedPath(name, false)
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
	newAbs, newPathPrefixed, err := s.checkedPath(newname, false)
	if err != nil {
		return err
	}

	if s.opts.EnableSymlinkEscape || oldname == "" {
		return s.base.Symlink(oldname, newPathPrefixed)
	}
	if isAbs(oldname) || strings.HasPrefix(filepath.FromSlash(oldname), separator) {
		_, target, err := s.prefixPath(oldname)
		if err != nil {
			return err
		}
		return s.base.Symlink(target, newPathPrefixed)
	}

	dir := filepath.Dir(newAbs)
	target, err := filepath.Rel(dir, filepath.Join(dir, oldname))
	if err != nil {
		return err
	}
	return s.base.Symlink(target, newPathPrefixed)
}

// Readlink only returns absolute or relative paths, never root relative paths.
func (s *PrefixFS) Readlink(name string) (_ string, err error) {
	defer func() {
		if err != nil {
			err = &fs.PathError{Op: "readlink", Path: name, Err: fileErrorCause(err)}
		}
	}()
	_, prefixedNewPath, err := s.checkedPath(name, false)
	if err != nil {
		return "", err
	}

	oldname, err := s.base.Readlink(prefixedNewPath)
	if err != nil {
		return "", err
	}
		target := filepath.FromSlash(oldname)
	if s.opts.EnableSymlinkEscape {
		return target, nil
	}
	if filepath.IsAbs(target) {
		rel, err := s.linkBelowRoot(target)
		if err != nil {
			return "", err
		}
		rel = filepath.Clean(rel)
		if !filepath.IsLocal(rel) {
			return "", fs.ErrNotExist
		}
		return virtualLinkPath(rel), nil
	}
	if filepath.VolumeName(target) != "" || strings.HasPrefix(target, separator) {
		return "", fs.ErrNotExist
	}
	dest := filepath.Join(filepath.Dir(prefixedNewPath), target)
	if _, err := s.linkBelowRoot(dest); err != nil {
		return "", err
	}
	return target, nil
}

func (s *PrefixFS) Lchown(name string, uid, gid int) error {
	_, prefixed, err := s.checkedPath(name, false)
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
