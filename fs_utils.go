package backupfs

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

var (
	errTooManyLinks = errors.New("too many symbolic links")

	errSymlinkInfoExpected = errors.New("expecting a symlink file-info")
	errDirInfoExpected     = errors.New("expecting a directory file-info")
	errFileInfoExpected    = errors.New("expecting a file file-info")

	// internal package does not expose these errors
	errCopyFileFailed    = errors.New("failed to copy file")
	errCopyDirFailed     = errors.New("failed to copy directory")
	errCopySymlinkFailed = errors.New("failed to copy symlink")
)

// Unix:
// / -> /a -> /a/b -> /a/b/c -> /a/b/c/d
// or Windows:
// c:\ -> c:\a -> c:\a\ -> c:\a\b\c -> c:\a\b\c\d
// IterateDirTree does not clean the passed file name.
func IterateDirTree(name string, visitor func(string) (proceed bool, err error)) (aborted bool, err error) {

	var (
		create      bool
		lastIndex   = 0
		proceed     bool
		volumeIndex = len(filepath.VolumeName(name)) + 1 // works for root dir / and volume c:\
	)
	for i := range len(name) {
		create = false

		if name[i] == filepath.Separator || name[i] == '/' {
			create = true
			lastIndex = max(i, volumeIndex) // root element should be visible with its trailing separator
		}
		if i == len(name)-1 {
			create = true
			lastIndex = i + 1
		}

		if create {
			// /path -> /path/subpath -> /path/subpath/subsubpath etc.
			dirPath := name[:lastIndex]
			proceed, err = visitor(dirPath)
			if err != nil {
				return false, err
			}
			if !proceed {
				return true, nil
			}
		}
	}

	return false, nil
}

// ignoreChownError is solely used in Chown
func ignoreChownError(err error) error {
	// first check os-specific ignorable errors, like on windoes not implemented
	err = ignorableChownError(err)

	// check is permission for chown is denied
	// if no permission for chown, we don't chown
	switch {
	case errors.Is(err, fs.ErrPermission):
		return nil
	default:
		return err
	}
}

// ignoreChtimesError is solely used for Chtimes
func ignoreChtimesError(err error) error {
	err = ignorableChtimesError(err)
	if err == nil {
		return nil
	}

	// check is permission for chown is denied
	// if no permission for chown, we don't chtimes
	switch {
	case errors.Is(err, fs.ErrPermission):
		return nil
	default:
		return err
	}
}

func copyDir(fsys FS, name string, info fs.FileInfo) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %s: %v", errCopyDirFailed, name, err)
		}
	}()

	if !info.IsDir() {
		return fmt.Errorf("%w: %s", errDirInfoExpected, name)
	}

	// do not change the root directory's metadata
	// this is either the OS root directory, which we do not want to change, as
	// on for example redhat it's a read only directory which is not modifiable.
	// on the other hand it is the root directory of the backup folder which has already its permissions
	// set correctly.
	base := filepath.Base(name)
	if base == separator || base == "/" {
		// windows supports both path separators, which is why we check for both
		return fsys.MkdirAll(name, info.Mode()&chmodBits)
	}

	// try to create all dirs as somone might have tempered with the file system
	targetMode := info.Mode() & chmodBits
	err = fsys.MkdirAll(name, targetMode)
	if err != nil {
		return err
	}

	newDirInfo, err := fsys.Lstat(name)
	if err != nil {
		return fmt.Errorf("%w: %v", errCopyDirFailed, err)
	}

	if err := copyModeAndOwner(fsys, name, info, newDirInfo); err != nil {
		return err
	}
	if !newDirInfo.ModTime().Equal(info.ModTime()) {
		return ignoreChtimesError(fsys.Chtimes(name, info.ModTime(), info.ModTime()))
	}
	return nil
}

func copyModeAndOwner(fsys FS, name string, original, current fs.FileInfo) error {
	if err := ignoreChownError(chown(original, current, name, fsys)); err != nil {
		return err
	}
	if !equalMode(current.Mode(), original.Mode()) {
		return fsys.Chmod(name, original.Mode()&chmodBits)
	}
	return nil
}

func copyFile(fsys FS, name string, info fs.FileInfo, sourceFile File, flag int) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %s: %w", errCopyFileFailed, name, err)
		}
	}()

	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", errFileInfoExpected, name)
	}
	targetMode := info.Mode() & chmodBits
	path := name
	open := func(path string) (File, error) {
		return fsys.OpenFile(path, os.O_RDWR|os.O_CREATE|flag, targetMode.Perm())
	}
	target, err := open(path)
	if flag == os.O_EXCL && errors.Is(err, fs.ErrExist) {
		// Publish over an existing backup only after the new copy is complete.
		path = filepath.Join(filepath.Dir(name), ".backupfs-"+rand.Text())
		target, err = open(path)
	}
	if err != nil {
		return err
	}
	if flag == os.O_EXCL {
		// A failed snapshot has no journal entry to clean up its output later.
		defer func() {
			if err != nil {
				err = errors.Join(err, removeRollbackPath(fsys, path))
			}
		}()
	}
	err = writeFile(target, sourceFile)
	if err != nil {
		return err
	}

	newFileInfo, err := fsys.Lstat(path)
	if err != nil {
		return err
	}

	newMode := newFileInfo.Mode() & chmodBits
	if !equalMode(newMode, targetMode) {
		// not equal, update it
		err = fsys.Chmod(path, targetMode)
		if err != nil {
			return err
		}
	}

	targetModTime := info.ModTime()
	currentModTime := newFileInfo.ModTime()

	if !currentModTime.Equal(targetModTime) {
		err = ignoreChtimesError(fsys.Chtimes(path, targetModTime, targetModTime))
		if err != nil {
			return err
		}
	}

	// might cause a windows error that this function is not implemented by the OS
	// in a unix fassion
	// permission and not implemented errors are ignored
	err = ignoreChownError(chown(info, newFileInfo, path, fsys))
	if err != nil {
		return err
	}

	if path != name {
		return fsys.Rename(path, name)
	}
	return nil
}

func writeFile(file File, content io.Reader) (err error) {
	defer func() {
		err = errors.Join(err, file.Close())
	}()

	_, err = io.Copy(file, content)
	return err
}

func copySymlink(source, target FS, name string, info fs.FileInfo) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %s: %v", errCopySymlinkFailed, name, err)
		}
	}()

	if info.Mode()&os.ModeType&os.ModeSymlink == 0 {
		return fmt.Errorf("%w: %s", errSymlinkInfoExpected, name)
	}

	pointsAt, err := source.Readlink(name)
	if err != nil {
		return err
	}

	err = target.Symlink(pointsAt, name)
	if err != nil {
		return err
	}

	uid, gid := toUID(info), toGID(info)
	if uid == -1 && gid == -1 {
		return nil
	}
	return ignoreChownError(target.Lchown(name, uid, gid))
}

// Chown is an operating system dependent implementation.
// only tries to change owner in cas ethat the owner differs
func chown(from, to fs.FileInfo, toName string, fsys FS) error {
	oldUid := toUID(to)
	oldGid := toGID(to)

	newUid := toUID(from)
	newGid := toGID(from)

	// only update when something changed
	if oldUid != newUid || oldGid != newGid {
		return fsys.Chown(toName, newUid, newGid)
	}
	return nil
}

func restoreFile(name string, backupFi fs.FileInfo, base, backup FS) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to restore file: %s: %w", name, err)
		}
	}()
	f, err := backup.Open(name)
	if isNotFoundError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	if backupFi == nil {
		backupFi = fi
	}

	current, exists, err := lexists(base, name)
	if err != nil {
		return err
	}
	if exists && !current.Mode().IsRegular() {
		if err := base.Remove(name); err != nil {
			return err
		}
	} else if exists && current.Mode().Perm()&0200 == 0 {
		// copyFile restores the original mode after writing the contents.
		if err := base.Chmod(name, current.Mode()&chmodBits|0200); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return copyFile(base, name, backupFi, f, os.O_TRUNC)
}

func restoreSymlink(name string, backupFi fs.FileInfo, base, backup FS) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to restore symlink: %s: %w", name, err)
		}
	}()

	info, exists, err := lexists(backup, name)
	if err != nil || !exists {
		return err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return nil
	}
	// Tracked descendants have already been removed. Keep any unrelated children.
	if err := base.Remove(name); err != nil && !isNotFoundError(err) {
		return err
	}
	return copySymlink(backup, base, name, backupFi)
}

// Check if a symlin, file or directory exists.
func lexists(fsys FS, path string) (fs.FileInfo, bool, error) {
	fi, err := fsys.Lstat(path)
	if isNotFoundError(err) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, err
	}

	return fi, true, nil
}

// equalMode is os-Dependent
func equalMode(a, b fs.FileMode) bool {
	// mask with os-specific masks
	a &= chmodBits
	b &= chmodBits

	return a == b
}

// toAbsSymlink always returns the absolute path to a symlink.
// newname is the symlink location, oldname is the location that
// the symlink is supposed point at. If oldname is a relative path,
// then the absolute path is calculated and returned instead.
func toAbsSymlink(oldname, newname string) string {
	if !isAbs(oldname) {
		return filepath.Join(filepath.Dir(newname), oldname)
	}
	return oldname
}

// toRelSymlink always returns the relative path to a symlink.
// newname is the symlink location, oldname is the location that
// the symlink is supposed point at. If oldname is an absolute path,
// then the relative path is calculated and returned instead.
//func toRelSymlink(oldname, newname string) (string, error) {
//	if isAbs(oldname) {
//		return filepath.Rel(filepath.Dir(newname), oldname)
//	}
//	return oldname, nil
//}

func isAbs(name string) bool {
	return filepath.IsAbs(filepath.FromSlash(name))
}

// operationLookup shares path metadata between resolution and backup within one BackupFS call.
type operationLookup struct {
	FS
	paths map[string]pathObservation
}

type pathObservation struct {
	info fs.FileInfo
	err  error
	link string
}

func newOperationLookup(base FS) FS {
	return &operationLookup{FS: base, paths: make(map[string]pathObservation)}
}

func (l *operationLookup) Abs(name string) (string, error) {
	return fsAbs(l.FS, name)
}

func (l *operationLookup) Remove(name string) error {
	// RemoveAll continues walking after each removal, which also changes the parent.
	clear(l.paths)
	return l.FS.Remove(name)
}

func (l *operationLookup) MkdirAll(name string, perm fs.FileMode) error {
	// A later ".." can revisit directories created earlier in this call.
	clear(l.paths)
	return l.FS.MkdirAll(name, perm)
}

func (l *operationLookup) Lstat(name string) (fs.FileInfo, error) {
	if p, ok := l.paths[name]; ok {
		return p.info, p.err
	}
	info, err := l.FS.Lstat(name)
	l.paths[name] = pathObservation{info: info, err: err}
	return info, err
}

func (l *operationLookup) Readlink(name string) (string, error) {
	p, observed := l.paths[name]
	if p.link != "" {
		return p.link, nil
	}
	link, err := l.FS.Readlink(name)
	if observed && err == nil {
		p.link = link
		l.paths[name] = p
	}
	return link, err
}

func resolvePath(fsys FS, filePath string) (resolvedFilePath string, err error) {
	name, _, err := resolvePathWithInfo(fsys, filePath, followFinalSymlink)
	return name, err
}

func resolvePathWithFound(fsys FS, filePath string) (resolvedFilePath string, found bool, err error) {
	name, info, err := resolvePathWithInfo(fsys, filePath, followFinalSymlink)
	return name, info != nil, err
}

type pathResolution uint8

const (
	followFinalSymlink pathResolution = iota
	createEntry
	createDirectories
)

// resolvePathWithInfo restarts at each link target, which can itself contain links.
func resolvePathWithInfo(fsys FS, filePath string, mode pathResolution) (string, fs.FileInfo, error) {
	if filePath == "" {
		return "", nil, errors.New("empty file path")
	}
	resolved, err := absoluteLookupPath(fsys, filepath.FromSlash(filePath))
	if err != nil {
		return "", nil, err
	}

	var info fs.FileInfo
	for links := 0; links <= 255; links++ {
		var next string
		_, err = IterateDirTree(resolved, func(path string) (bool, error) {
			remaining := resolved[len(path):]
			var err error
			info, err = fsys.Lstat(path)
			if isNotFoundError(err) {
				if hasParentComponent(remaining) {
					return false, err
				}
				info = nil
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if info.Mode()&fs.ModeSymlink == 0 || (mode != followFinalSymlink && path == resolved) {
				return true, nil
			}
			// Resolving each link separately would bypass the kernel's limit on
			// the entire pathname. Check once if this is a chain.
			if links == 1 {
				stat := fsys.Stat
				if mode != followFinalSymlink {
					stat = fsys.Lstat
				}
				if _, err := stat(filePath); err != nil && !isNotFoundError(err) {
					return false, err
				}
			}
			// MkdirAll can create missing directories below an existing link target,
			// but it cannot create the missing target of a dangling parent link.
			if mode == createDirectories {
				if dir, err := fsys.Stat(path); err != nil || !dir.IsDir() {
					info = nil
					return false, nil
				}
			}
			target, err := fsys.Readlink(path)
			if err != nil {
				return false, err
			}
			if !isAbs(target) {
				target = filepath.Dir(path) + separator + target
			}
			next, err = absoluteLookupPath(fsys, target+remaining)
			return false, err
		})
		if err != nil {
			return "", nil, err
		}
		if next == "" {
			return filepath.Clean(resolved), info, nil
		}
		resolved = next
	}
	return "", nil, errTooManyLinks
}

func hasParentComponent(name string) bool {
	for range directoriesBeforeDotDot(name) {
		return true
	}
	return false
}

// Filesystems with a virtual working directory supply their own absolute names.
func fsAbs(fsys FS, name string) (string, error) {
	if scoped, ok := fsys.(interface{ Abs(string) (string, error) }); ok {
		return scoped.Abs(name)
	}
	return filepath.Abs(filepath.FromSlash(name))
}

func absoluteLookupPath(fsys FS, name string) (string, error) {
	if !hasParentComponent(name) {
		return fsAbs(fsys, name)
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	wd, err := fsAbs(fsys, ".")
	if err != nil {
		return "", err
	}
	return wd + separator + name, nil
}

// Keep trailing directory syntax for the actual operation. The journal uses
// the canonical name so repeated changes share one snapshot.
func operationPath(resolved, original string) string {
	name := filepath.FromSlash(original)
	end := len(name)
	for end > 0 && os.IsPathSeparator(name[end-1]) {
		end--
	}
	if end >= 2 && name[end-1] == '.' && os.IsPathSeparator(name[end-2]) {
		end -= 2
	}
	if end == 0 || name == "." {
		return original
	}
	return resolved + name[end:]
}

func isNotFoundError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR)
}
