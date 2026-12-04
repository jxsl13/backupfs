package backupfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// assert interfaces implemented
	_ FS = (*BackupFS)(nil)

	// ErrRollbackFailed is returned when the rollback fails due to e.g. network problems.
	// when this error is returned it might make sense to retry the rollback
	ErrRollbackFailed = errors.New("rollback failed")
)

// Options in order to manipulate the behavior of the BackupFS
type BackupFSOption func(*backupFSOptions)

// New creates a new layered backup file system that backups files from the OS filesystem the backup location in case that an
// existing file in the OS filesystem is about to be overwritten or removed.
// The backup location is hidden from the user's access in order to prevent infinite backup recursions.
// The returned BackupFS is OS-independent and can also be used with Windows paths.
func New(backupLocation string, opts ...BackupFSOption) *BackupFS {
	return NewWithFS(NewOSFS(), backupLocation, opts...)
}

// NewWithFS creates a new layered backup file system that backups files from fs to backup in case that an
// existing file in fs is about to be overwritten or removed.
// The backup location is hidden from the user's access i norder to prevent infinite backup recursions.
// The returned BackupFS is OS-independent and can also be used with Windows paths.
func NewWithFS(baseFS FS, backupLocation string, opts ...BackupFSOption) *BackupFS {

	hiddenFS, err := NewHiddenFS(baseFS, backupLocation)
	if err != nil {
		panic(err) // not supposed to happen, because we trim the volume prefix above
	}

	backupFS, err := NewPrefixFS(baseFS, backupLocation)
	if err != nil {
		panic(err) // not supposed to happen, because we trim the volume prefix above
	}

	fsys := NewBackupFS(
		hiddenFS,
		backupFS,
		// put our default option first in order for it to be overwritable later
		append([]BackupFSOption{ /* default options that can be overwritten afterwards */ }, opts...)...,
	)
	return fsys
}

// NewBackupFS creates a new layered backup file system that backups files from fs to backup in case that an
// existing file in fs is about to be overwritten or removed.
func NewBackupFS(base, backup FS, opts ...BackupFSOption) *BackupFS {
	opt := &backupFSOptions{}

	for _, o := range opts {
		o(opt)
	}

	bfsys := &BackupFS{
		base:   base,
		backup: backup,

		// this map is needed in order to keep track of non existing files
		// consecutive changes might lead to files being backed up
		// that were never there before
		// but could have been written by us in the mean time.
		// without this structure we would never know whether there was actually
		// no previous file to be backed up.
		baseInfos: make(map[string]fs.FileInfo),
	}
	return bfsys
}

// BackupFS is a file system abstraction that takes two underlying filesystems.
// One filesystem that is is being used to read and write files and a second filesystem
// which is used as backup target in case that a file of the base filesystem is about to be
// modified.
type BackupFS struct {
	// base filesystem which may be overwritten
	base FS
	// any initially overwritten file will be backed up to this filesystem
	backup FS

	// keeps track of base file system initial file state infos
	// fs.FileInfo may be nil in case that the file never existed on the base
	// file system.
	// it is not nil in case that the file existed on the base file system
	baseInfos map[string]fs.FileInfo

	mu sync.Mutex
}

// Abs returns an absolute name in the base filesystem.
func (fsys *BackupFS) Abs(name string) (string, error) {
	return fsAbs(fsys.base, name)
}

// BaseFS returns the fs layer that is being written to
func (fsys *BackupFS) BaseFS() FS {
	return fsys.base
}

// BackupFS returns the fs layer that is used to store the backups
func (fsys *BackupFS) BackupFS() FS {
	return fsys.backup
}

// The name of this FileSystem
func (fsys *BackupFS) Name() string {
	return "BackupFS"
}

func (fsys *BackupFS) Map() (metadata map[string]fs.FileInfo) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	m := make(map[string]fs.FileInfo, len(fsys.baseInfos))
	for path, info := range fsys.baseInfos {
		if info == nil {
			m[path] = nil // nil w/o type information is needed here
			continue
		}

		m[path] = info
	}
	return m
}

func (fsys *BackupFS) SetMap(metadata map[string]fs.FileInfo) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	// clone state
	m := make(map[string]fs.FileInfo, len(metadata))
	for path, info := range metadata {
		if info == nil {
			m[path] = nil
			continue
		}
		m[path] = info
	}

	fsys.baseInfos = m
}

func (fsys *BackupFS) MarshalJSON() ([]byte, error) {
	m := fsys.Map()

	fiMap := make(map[string]*fInfo, len(m))

	for path, fi := range m {
		if fi == nil {
			fiMap[path] = nil
			continue
		}

		fiMap[path] = toFInfo(path, fi)
	}

	return json.Marshal(fiMap)
}

func (fsys *BackupFS) UnmarshalJSON(data []byte) error {

	fiMap := make(map[string]*fInfo)

	err := json.Unmarshal(data, &fiMap)
	if err != nil {
		return err
	}

	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	fsys.baseInfos = make(map[string]fs.FileInfo, len(fiMap))
	for k, v := range fiMap {
		if v == nil {
			// required, otherwise the value cannot be checked whethe rit's nil or not
			// due to the additional type information of k, which is of type *fInfo
			fsys.baseInfos[k] = nil
			continue
		}
		fsys.baseInfos[k] = v
	}

	return nil
}

func (fsys *BackupFS) ForceBackup(name string) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "force_backup", Err: err, Path: name}
		}
	}()

	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	lookup := newOperationLookup(fsys.base)
	resolved, info, err := resolvePathWithInfo(lookup, name, followFinalSymlink)
	if err != nil {
		return err
	}

	err = fsys.tryRemoveBackup(resolved)
	if err != nil {
		return err
	}
	err = fsys.tryBackup(lookup, resolved, info)
	if err != nil {
		return err
	}

	return nil
}

// Create creates a file in the filesystem, returning the file and an
// error, if any happens.
func (fsys *BackupFS) Create(name string) (_ File, err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "open", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, followFinalSymlink)
	if err != nil {
		return nil, err
	}

	// create or truncate file
	file, err := fsys.base.Create(operationPath(resolvedName, name))
	if err != nil {
		return nil, err
	}
	if resolvedName != name {
		return newPrefixFile(file, name, name), nil
	}
	return file, nil
}

// Mkdir creates a directory in the filesystem, return an error if any
// happens.
func (fsys *BackupFS) Mkdir(name string, perm fs.FileMode) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "mkdir", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, createEntry)
	if err != nil {
		return err
	}

	err = fsys.base.Mkdir(operationPath(resolvedName, name), perm)
	if err != nil {
		return err
	}
	return nil
}

// MkdirAll creates a directory path and all
// parents that does not exist yet.
func (fsys *BackupFS) MkdirAll(name string, perm fs.FileMode) (err error) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	lookup := newOperationLookup(fsys.base)

	// os.MkdirAll creates missing prefixes even when a later ".." leaves them.
	for parent := range directoriesBeforeDotDot(name) {
		if parent == "" {
			continue
		}
		if info, err := lookup.Stat(parent); err == nil && info.IsDir() {
			continue
		}
		if err := fsys.mkdirAll(lookup, parent, perm); err != nil {
			return err
		}
	}
	return fsys.mkdirAll(lookup, name, perm)
}

func (fsys *BackupFS) mkdirAll(lookup FS, name string, perm fs.FileMode) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "mkdir", Path: name, Err: fileErrorCause(err)}
		}
	}()
	resolvedName, err := fsys.resolveAndBackup(lookup, name, createDirectories)
	if err != nil {
		return err
	}

	err = lookup.MkdirAll(operationPath(resolvedName, name), perm)
	if pe, ok := err.(*os.PathError); ok {
		// os.MkdirAll reports the parent at which creation first failed.
		if rest, ok := strings.CutPrefix(resolvedName, pe.Path+separator); ok {
			for range strings.Count(rest, separator) + 1 {
				name = filepath.Dir(name)
			}
		}
	}
	return err
}

// OpenFile opens a file using the given flags and the given mode.
func (fsys *BackupFS) OpenFile(name string, flag int, perm fs.FileMode) (_ File, err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "open", Path: name, Err: fileErrorCause(err)}
		}
	}()

	const writeFlags = os.O_WRONLY | os.O_RDWR | os.O_APPEND | os.O_CREATE | os.O_TRUNC
	if flag&writeFlags == 0 {
		return fsys.base.OpenFile(name, flag, perm)
	}

	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	// write operations require path resolution due to
	// potentially required backups
	const exclusiveCreate = os.O_CREATE | os.O_EXCL
	mode := followFinalSymlink
	if flag&exclusiveCreate == exclusiveCreate {
		mode = createEntry
	}
	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, mode)
	if err != nil {
		return nil, err
	}

	file, err := fsys.base.OpenFile(operationPath(resolvedName, name), flag, perm)
	if err != nil {
		return nil, err
	}
	if resolvedName != name {
		return newPrefixFile(file, name, name), nil
	}
	return file, nil
}

// Remove removes a file identified by name, returning an error, if any
// happens.
func (fsys *BackupFS) Remove(name string) (err error) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	return fsys.remove(newOperationLookup(fsys.base), name)
}

func (fsys *BackupFS) remove(lookup FS, name string, resolvedInfo ...fs.FileInfo) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "remove", Path: name, Err: fileErrorCause(err)}
		}
	}()

	if name == "" {
		return lookup.Remove(name)
	}
	// we do not resolve the final part of the path, because that is the
	// symlink or file or directory that we want to backup.
	// contrary to othe roperations, removing does remove the symlink, in case it is a symlink.
	resolvedName := name
	if len(resolvedInfo) == 0 {
		resolvedName, err = realParentPath(lookup, name)
		if err != nil {
			return err
		}
	}

	err = fsys.tryBackup(lookup, filepath.Clean(resolvedName), resolvedInfo...)
	if err != nil {
		return err
	}

	err = lookup.Remove(operationPath(resolvedName, name))
	if err != nil {
		return err
	}
	return nil
}

// A terminal ".." or "./" can make os.RemoveAll remove some entries and
// still return an error. Cleaning the operand can also change which entries survive.
func removeAllNeedsOriginalPath(name string) bool {
	base := filepath.Base(name)
	return base == ".." || (base == "." && name != "" && os.IsPathSeparator(name[len(name)-1]))
}

// RemoveAll removes a directory path and any children it contains. It
// does not fail if the path does not exist (return nil).
func (fsys *BackupFS) RemoveAll(name string) (err error) {
	if name == "" {
		return nil
	}
	if name == "." || (len(name) >= 2 && name[len(name)-1] == '.' && os.IsPathSeparator(name[len(name)-2])) {
		return &os.PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	lookup := newOperationLookup(fsys.base)

	if removeAllNeedsOriginalPath(name) {
		// Snapshot the reachable subtree before delegating the original operand.
		root, info, err := resolvePathWithInfo(lookup, name, followFinalSymlink)
		if err != nil {
			return err
		}
		if info != nil {
			err = walk(lookup, root, info, func(path string, info fs.FileInfo, err error) error {
				if err != nil {
					return err
				}
				return fsys.tryBackup(lookup, path, info)
			})
			if err != nil {
				return err
			}
		}
		return fsys.base.RemoveAll(name)
	}
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "remove_all", Path: name, Err: fileErrorCause(err)}
		}
	}()

	// we do not want to resolve the final symlink part of the path in order to actually
	// interact with the symlink, in this case remove it instead of the file that it points to.
	resolvedName, err := realParentPath(lookup, name)
	if err != nil {
		return err
	}

	// does not exist or no access, nothing to do
	fi, err := lookup.Lstat(resolvedName)
	if isNotFoundError(err) {
		return nil
	} else if err != nil {
		return err
	}

	if !fi.IsDir() {
		// if it's a file or a symlink, directly remove it
		err = fsys.remove(lookup, resolvedName, fi)
		if err != nil {
			return err
		}
		return nil
	}

	type resolvedDirectory struct {
		path string
		info fs.FileInfo
	}
	resolvedDirs := make([]resolvedDirectory, 0, 1)
	var firstErr error
	record := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	err = walk(lookup, resolvedName, fi, func(resolvedSubPath string, info fs.FileInfo, err error) error {
		if err != nil {
			record(err)
			return nil
		}

		if info.IsDir() {
			// initially we want to delete all files before we delete all of the directories
			// but we also want to keep track of all found directories in order not to walk the
			// dir tree again.
			resolvedDirs = append(resolvedDirs, resolvedDirectory{path: resolvedSubPath, info: info})
			return nil
		}

		record(fsys.remove(lookup, resolvedSubPath, info))
		return nil
	})
	record(err)

	// after deleting all of the files
	//now we want to sort all of the file paths from the most
	//nested file to the least nested file (count file path separators)
	sort.Slice(resolvedDirs, func(first, second int) bool {
		return LessFilePathSeparators(resolvedDirs[second].path, resolvedDirs[first].path)
	})

	for _, emptyDir := range resolvedDirs {
		record(fsys.remove(lookup, emptyDir.path, emptyDir.info))
	}

	return firstErr
}

// Rename renames a file.
func (fsys *BackupFS) Rename(oldname, newname string) (err error) {
	defer func() {
		if err != nil {
			err = &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	if oldname == "" || newname == "" {
		return fsys.base.Rename(oldname, newname)
	}
	lookup := newOperationLookup(fsys.base)
	oldPath, err := realParentPath(lookup, oldname)
	if err != nil {
		return err
	}
	newPath, err := realParentPath(lookup, newname)
	if err != nil {
		return err
	}
	rename := func() error {
		return lookup.Rename(operationPath(oldPath, oldname), operationPath(newPath, newname))
	}
	resolvedOldname, resolvedNewname := filepath.Clean(oldPath), filepath.Clean(newPath)
	if resolvedOldname == resolvedNewname {
		return rename()
	}

	sourceInfo, err := lookup.Lstat(resolvedOldname)
	if err != nil {
		return err
	}
	if err := fsys.tryBackup(lookup, resolvedOldname, sourceInfo); err != nil {
		return err
	}
	if sourceInfo.IsDir() {
		return fsys.renameDir(lookup, resolvedOldname, resolvedNewname, sourceInfo, rename)
	}
	if err := fsys.tryBackup(lookup, resolvedNewname); err != nil {
		return err
	}
	return rename()
}

func (fsys *BackupFS) renameDir(lookup FS, oldDir, newDir string, sourceInfo fs.FileInfo, rename func() error) error {
	targetInfo, _, err := lexists(lookup, newDir)
	if err != nil {
		return err
	}
	if err := fsys.tryBackup(lookup, newDir, targetInfo); err != nil {
		return err
	}

	targetIsDir := targetInfo != nil && targetInfo.IsDir()
	var newPaths []string
	err = walk(lookup, oldDir, sourceInfo, func(path string, info fs.FileInfo, err error) error {
		if err != nil || path == oldDir {
			return err
		}
		if !fsys.alreadySeen(path) {
			if err := fsys.tryBackup(lookup, path, info); err != nil {
				return err
			}
		}

		target := filepath.Join(newDir, strings.TrimPrefix(path, oldDir))
		if targetIsDir {
			return fsys.tryBackup(lookup, target)
		}
		// Record new children only after the rename succeeds.
		newPaths = append(newPaths, target)
		return nil
	})
	if err != nil {
		return err
	}
	if err := rename(); err != nil {
		return err
	}
	for _, path := range newPaths {
		fsys.setInfoIfNotAlreadySeen(path, nil)
	}
	return nil
}

// Chmod changes the mode of the named file to mode.
func (fsys *BackupFS) Chmod(name string, mode fs.FileMode) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "chmod", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, followFinalSymlink)
	if err != nil {
		return err
	}

	err = fsys.base.Chmod(operationPath(resolvedName, name), mode)
	if err != nil {
		return err
	}
	return nil
}

// Chown changes the uid and gid of the named file.
func (fsys *BackupFS) Chown(name string, uid, gid int) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "chown", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, followFinalSymlink)
	if err != nil {
		return err
	}

	err = fsys.base.Chown(operationPath(resolvedName, name), uid, gid)
	if err != nil {
		return err
	}
	return nil
}

// Chtimes changes the access and modification times of the named file
func (fsys *BackupFS) Chtimes(name string, atime, mtime time.Time) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "chtimes", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	resolvedName, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), name, followFinalSymlink)
	if err != nil {
		return err
	}
	err = fsys.base.Chtimes(operationPath(resolvedName, name), atime, mtime)
	if err != nil {
		return err
	}

	return nil
}

// Symlink changes the access and modification times of the named file
func (fsys *BackupFS) Symlink(oldname, newname string) (err error) {
	defer func() {
		if err != nil {
			err = &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	// cannot resolve oldname because it is not touched and it may also contain relative paths
	resolvedNewname, err := fsys.resolveAndBackup(newOperationLookup(fsys.base), newname, createEntry)
	if err != nil {
		return err
	}

	err = fsys.base.Symlink(oldname, operationPath(resolvedNewname, newname))
	if err != nil {
		return err
	}
	return nil
}

// Lchown does not fallback to chown. It does return an error in case that lchown cannot be called.
func (fsys *BackupFS) Lchown(name string, uid, gid int) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "lchown", Path: name, Err: fileErrorCause(err)}
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	if name == "" {
		return fsys.base.Lchown(name, uid, gid)
	}
	// Lchown operates on the symlink itself, so the final path component must
	// NOT be resolved through the symlink. realParentPath resolves only the
	// parent directories and keeps the final component intact, ensuring the
	// backup and the lchown target are the same link. (§B B1)
	lookup := newOperationLookup(fsys.base)
	resolvedName, err := realParentPath(lookup, name)
	if err != nil {
		return err
	}

	//TODO: check if the owner stays equal and then backup the file if the owner changes
	// at this point we do modify the owner -> require backup
	err = fsys.tryBackup(lookup, filepath.Clean(resolvedName))
	if err != nil {
		return err
	}

	return fsys.base.Lchown(operationPath(resolvedName, name), uid, gid)
}

// Rollback restores the original entries and removes tracked additions. Missing
// backup entries are skipped. A restoration error retains the snapshots and
// pending journal entries for a retry. Rollback blocks other BackupFS mutations.
func (fsys *BackupFS) Rollback() (multiErr error) {
	defer func() {
		if multiErr != nil {
			multiErr = errors.Join(ErrRollbackFailed, multiErr)
		}
	}()
	fsys.mu.Lock()
	defer fsys.mu.Unlock()

	var (
		// these file sneed to be removed in a certain order, so we keep track of them
		// from most nested to least nested files
		// can be any file type, dir, file, symlink
		removeBasePaths = make([]string, 0, 1)

		// these files also need to be restored in a certain order
		// from least nested to most nested
		restoreDirPaths     = make([]string, 0, 4)
		restoreFilePaths    = make([]string, 0, 4)
		restoreSymlinkPaths = make([]string, 0, 4)

		err error
	)

	for path, info := range fsys.baseInfos {
		if info == nil {
			removeBasePaths = append(removeBasePaths, path)
			continue
		} else if filepath.Base(path) == separator {
			// skip root directory from restoration
			continue
		}

		mode := info.Mode()
		switch {
		case mode.IsDir():
			restoreDirPaths = append(restoreDirPaths, path)
		case mode.IsRegular():
			restoreFilePaths = append(restoreFilePaths, path)
		case mode&os.ModeSymlink != 0:
			restoreSymlinkPaths = append(restoreSymlinkPaths, path)
		default:
			log.Printf("unknown file type: %s\n", path)
		}
	}

	// Restore directory types before addressing any of their children.
	sort.Sort(ByLeastFilePathSeparators(restoreDirPaths))
	dirInfos := make([]fs.FileInfo, len(restoreDirPaths))
	for i, path := range restoreDirPaths {
		dirInfos[i], err = fsys.prepareRestoreDir(path)
		if err != nil {
			return fmt.Errorf("prepare directory %s: %w", path, err)
		}
	}

	multiErr = fsys.removeBaseAdditions(removeBasePaths)

	err = fsys.tryRestoreFilePaths(restoreFilePaths)
	if err != nil {
		multiErr = errors.Join(multiErr, err)
	}

	multiErr = errors.Join(multiErr, fsys.tryRestoreSymlinkPaths(restoreSymlinkPaths))

	// Creating and removing children changes the parent's mtime. Restore directory
	// metadata last, before tightening permissions on its parents.
	for i := len(restoreDirPaths) - 1; i >= 0; i-- {
		path := restoreDirPaths[i]
		info := fsys.baseInfos[path]
		if err := copyModeAndOwner(fsys.base, path, info, dirInfos[i]); err != nil {
			multiErr = errors.Join(multiErr, err)
		}
		if err := ignoreChtimesError(fsys.base.Chtimes(path, info.ModTime(), info.ModTime())); err != nil {
			multiErr = errors.Join(multiErr, err)
		}
	}
	if multiErr != nil {
		return multiErr // Keep the snapshots and journal for a retry.
	}

	err = removeRollbackPaths(fsys.backup, restoreSymlinkPaths, "symlink in backup filesystem")
	if err != nil {
		multiErr = errors.Join(multiErr, err)
	}

	// delete files before directories in order for directories to be empty
	err = removeRollbackPaths(fsys.backup, restoreFilePaths, "file in backup filesystem")
	if err != nil {
		multiErr = errors.Join(multiErr, err)
	}

	// best effort deletion of backup files
	// so we ignore the error
	// we only delete directories that we did create.
	// any user created content in directories is not touched

	err = removeRollbackPaths(fsys.backup, restoreDirPaths, "directory in backup filesystem")
	if err != nil {
		multiErr = errors.Join(multiErr, err)
	}

	if multiErr == nil {
		fsys.baseInfos = make(map[string]fs.FileInfo)
	}
	return multiErr
}

func (fsys *BackupFS) removeBaseAdditions(paths []string) (multiErr error) {
	if len(paths) == 0 {
		return nil
	}
	// Removing descendants first keeps the cached parent types valid.
	lookup := newOperationLookup(fsys.base)
	isDirectory := func(parent string) (bool, error) {
		original := fsys.baseInfos[parent]
		if filepath.Dir(parent) == parent || (original != nil && original.IsDir() && original.Mode()&fs.ModeSymlink == 0) {
			return true, nil // Original directories were prepared before removals.
		}
		current, exists, err := lexists(lookup, parent)
		return exists && current.IsDir() && current.Mode()&fs.ModeSymlink == 0, err
	}
	sort.Sort(ByMostFilePathSeparators(paths))
	for _, path := range paths {
		// Recorded names refer to directory entries, even if a parent has since become a symlink.
		var blocked bool
		var err error
		if parent := filepath.Dir(path); filepath.Dir(parent) != parent {
			blocked, err = IterateDirTree(parent, isDirectory)
		}
		if err == nil && !blocked {
			err = removeRollbackPath(fsys.base, path)
		}
		if err != nil {
			multiErr = errors.Join(multiErr, fmt.Errorf("failed to remove path in base filesystem %s: %w", path, err))
			continue
		}
		delete(fsys.baseInfos, path)
	}
	return multiErr
}

func removeRollbackPaths(fsys FS, paths []string, description string) (multiErr error) {
	sort.Sort(ByMostFilePathSeparators(paths))
	for _, path := range paths {
		if err := removeRollbackPath(fsys, path); err != nil {
			multiErr = errors.Join(multiErr, fmt.Errorf("failed to remove %s %s: %w", description, path, err))
		}
	}
	return multiErr
}

func removeRollbackPath(fsys FS, path string) error {
	// Remove only tracked entries. An untracked child must keep its directory alive.
	err := fsys.Remove(path)
	if err == nil || isNotFoundError(err) {
		return nil
	}
	// A layer can hide an entry on lookup but deny its removal.
	info, exists, statErr := lexists(fsys, path)
	if statErr != nil {
		return err
	}
	if !exists {
		return nil
	}
	return retryReadOnlyDir(fsys, path, info, err)
}

func (fsys *BackupFS) prepareRestoreDir(path string) (fs.FileInfo, error) {
	mode := fsys.baseInfos[path].Mode() & chmodBits
	// MkdirAll also succeeds for a symlink to a directory. Check the entry itself.
	mkdirErr := fsys.base.MkdirAll(path, mode|0700)
	current, err := fsys.base.Lstat(path)
	if err != nil {
		return nil, errors.Join(mkdirErr, err)
	}
	if !current.IsDir() {
		if err := fsys.base.Remove(path); err != nil {
			return nil, err
		}
		if err := fsys.base.MkdirAll(path, mode|0700); err != nil {
			return nil, err
		}
		return fsys.base.Lstat(path)
	}
	if mkdirErr != nil {
		return nil, mkdirErr
	}
	// Undo restrictive permission changes before restoring children.
	if missing := mode & 0700 &^ current.Mode(); missing != 0 {
		if err := fsys.base.Chmod(path, current.Mode()&chmodBits|missing); err != nil {
			return nil, err
		}
	}
	return current, nil
}

func (fsys *BackupFS) tryRestoreSymlinkPaths(restoreSymlinkPaths []string) (multiErr error) {
	// in this case it does not matter whether we sort the symlink paths or not
	// we prefer to sort them in order to see potential errors better
	sort.Strings(restoreSymlinkPaths)
	var err error
	for _, symlinkPath := range restoreSymlinkPaths {
		err = restoreSymlink(
			symlinkPath,
			fsys.baseInfos[symlinkPath],
			fsys.base,
			fsys.backup,
		)
		if err != nil {
			// in this case it might make sense to retry the rollback
			multiErr = errors.Join(multiErr, err)
		}
	}

	return multiErr
}

func (fsys *BackupFS) tryRestoreFilePaths(restoreFilePaths []string) (multiErr error) {
	// in this case it does not matter whether we sort the file paths or not
	// we prefer to sort them in order to see potential errors better
	sort.Strings(restoreFilePaths)
	var err error
	for _, filePath := range restoreFilePaths {
		err = restoreFile(filePath, fsys.baseInfos[filePath], fsys.base, fsys.backup)
		if err != nil {
			// in this case it might make sense to retry the rollback
			multiErr = errors.Join(multiErr, err)
		}
	}

	return multiErr
}

// returns the cleaned path
func (fsys *BackupFS) realPath(name string) (resolvedName string, err error) {
	return resolvePath(fsys, name)
}

// does not resolve final part of the path (filepath.Base)
// this method is used by Remove and RemoveAll methods.
// all parent directories that are symlinks are sesolved to be the actual directories
// in order not to backup the same files twice, in case they are toched through the symlink or through the
// original path.
func realParentPath(fsys FS, name string) (resolvedName string, err error) {
	if name == "" {
		return "", errors.New("empty file path")
	}
	cpath := strings.TrimRight(filepath.FromSlash(name), separator)
	if cpath == "" || cpath == filepath.VolumeName(cpath) {
		return filepath.Abs(name)
	}
	dir, base := filepath.Split(cpath)
	if dir == "" {
		dir = "."
	}
	parent, err := resolvePath(fsys, dir)
	if err != nil {
		return "", err
	}
	if base == ".." {
		// Native entry operations distinguish "dir/.." from its canonical name.
		return parent + separator + base, nil
	}
	return filepath.Join(parent, base), nil
}

func (fsys *BackupFS) realPathWithFound(name string) (resolvedName string, found bool, err error) {
	return resolvePathWithFound(fsys, name)
}

// keeps track of files in the base filesystem.
// Files are saved only once, any consecutive update is ignored.
func (fsys *BackupFS) setInfoIfNotAlreadySeen(path string, info fs.FileInfo) {
	_, found := fsys.baseInfos[path]
	if !found {
		fsys.baseInfos[path] = info
	}
}

func (fsys *BackupFS) alreadySeen(path string) bool {
	_, found := fsys.baseInfos[path]
	return found
}

func (fsys *BackupFS) alreadySeenWithInfo(path string) (fs.FileInfo, bool) {
	fi, found := fsys.baseInfos[path]
	return fi, found
}

func (fsys *BackupFS) tryRemoveBackup(resolvedName string) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "try_remove_backup", Path: resolvedName, Err: err}
		}
	}()

	if !fsys.alreadySeen(resolvedName) {
		// nothing to remove
		return nil
	}

	fi, err := fsys.backup.Lstat(resolvedName)
	if err != nil && !isNotFoundError(err) {
		return err
	}

	// file not found
	if fi == nil {
		// nothing to remove, except internal state if it exists

		delete(fsys.baseInfos, resolvedName)
		return nil
	}

	if !fi.IsDir() {
		// remove file or symlink
		err := fsys.backup.Remove(resolvedName)
		if err != nil {
			return err
		}
		// only delete from internal state
		// when file has been deleted
		// this allows to retry the deletion attempt
		delete(fsys.baseInfos, resolvedName)
		return nil
	}

	dirs := make([]string, 0)

	err = walk(fsys.backup, resolvedName, fi, func(path string, info fs.FileInfo, err error) (e error) {
		// and then check for error
		if err != nil {
			return err
		}

		if info.IsDir() {
			// keep track of dirs
			dirs = append(dirs, path)
			return nil
		}

		// delete files
		err = fsys.backup.Remove(path)
		if err != nil {
			return err
		}
		// delete dirs and files from internal map
		// but only after re have removed the file successfully
		delete(fsys.baseInfos, path)
		return nil
	})
	if err != nil {
		return err
	}

	sort.Sort(ByMostFilePathSeparators(dirs))

	for _, dir := range dirs {
		// remove directory and potential content which should not be there
		err = fsys.backup.RemoveAll(dir)
		if err != nil {
			return err
		}

		// delete directory from internal
		// state only after it has been actually deleted
		delete(fsys.baseInfos, dir)
	}

	return nil
}

func (fsys *BackupFS) resolveAndBackup(lookup FS, name string, mode pathResolution) (string, error) {
	if name == "" {
		// Pass an empty operand to the base operation for its native error.
		return "", nil
	}
	resolved, info, err := resolvePathWithInfo(lookup, name, mode)
	if err != nil {
		return "", err
	}
	if info != nil && (mode == createEntry || mode == createDirectories) {
		// Creation never overwrites an existing entry. Let the base report the result.
		return resolved, nil
	}
	return resolved, fsys.tryBackup(lookup, resolved, info)
}

func (fsys *BackupFS) tryBackup(lookup FS, resolvedName string, knownInfo ...fs.FileInfo) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "try_backup", Path: resolvedName, Err: err}
		}
	}()

	info, needsBackup, err := fsys.backupRequired(lookup, resolvedName, knownInfo...)
	if err != nil {
		return err
	}

	if parent := filepath.Dir(resolvedName); parent != resolvedName {
		if err := fsys.backupDirs(lookup, parent); err != nil {
			return err
		}
	}

	if !needsBackup {
		// either not found or already backed up
		// nothing to backup
		return nil
	}

	fileMode := info.Mode()
	switch {
	case fileMode.IsDir():
		err = copyDir(fsys.backup, resolvedName, info)
	case fileMode.IsRegular():
		var file File
		file, err = lookup.Open(resolvedName)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		err = copyFile(fsys.backup, resolvedName, info, file, os.O_EXCL)
	case fileMode&os.ModeSymlink != 0:
		err = copySymlink(lookup, fsys.backup, resolvedName, info)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	fsys.setInfoIfNotAlreadySeen(resolvedName, info)
	return nil
}

// this method does not need to care about symlinks because it is passed a resolved path already which
// doe snot contain any directores that are symlinks
// resolvedDirPath MUST BE a directory
func (fsys *BackupFS) backupDirs(lookup FS, resolvedDirPath string) (err error) {
	parentMissing := false
	_, err = IterateDirTree(resolvedDirPath, func(path string) (bool, error) {
		if fsys.alreadySeen(path) {
			return true, nil
		}

		var info fs.FileInfo
		if !parentMissing {
			var exists bool
			var err error
			info, exists, err = lexists(lookup, path)
			if err != nil {
				return false, err
			}
			if exists {
				if !info.IsDir() {
					// The requested child is unreachable. The base operation reports
					// the native error for this parent.
					return false, nil
				}
				if err := copyDir(fsys.backup, path, info); err != nil {
					return false, err
				}
			} else {
				// Descendants of this observed missing directory are missing too.
				parentMissing = true
			}
		}
		fsys.setInfoIfNotAlreadySeen(path, info)
		return true, nil
	})
	if err != nil {
		return &os.PathError{Op: "backup_dirs", Path: resolvedDirPath, Err: err}
	}
	return nil
}

// backupRequired checks whether a file that is about to be changed needs to be backed up.
// files that do not exist in the BackupFS need to be backed up.
// files that do exist in the BackupFS either as files or in the baseInfos map as non-existing files
// do not  need to be backed up (again)
func (fsys *BackupFS) backupRequired(lookup FS, resolvedName string, knownInfo ...fs.FileInfo) (info fs.FileInfo, required bool, err error) {

	info, found := fsys.alreadySeenWithInfo(resolvedName)
	if found {
		// base infos is the truth, if nothing is found, nothing needs to be backed up
		return info, false, nil
	}

	// fill fsys.baseInfos
	// of symlink, file & directory as well as their parent directories.
	if len(knownInfo) > 0 && (knownInfo[0] == nil || knownInfo[0].Mode()&os.ModeSymlink == 0) {
		info = knownInfo[0]
	} else {
		info, err = lookup.Lstat(resolvedName)
		if isNotFoundError(err) {
			info = nil
		} else if err != nil {
			return nil, false, err
		}
	}
	if info == nil {
		fsys.setInfoIfNotAlreadySeen(resolvedName, nil)
		// not found, no backup needed
		return nil, false, nil
	}

	return info, true, nil
}

// The os.Is* predicates inspect one PathError or LinkError. Expose the native
// cause directly while keeping snapshot errors and their context intact.
func fileErrorCause(err error) error {
	for {
		switch e := err.(type) {
		case *os.PathError:
			if e.Op == "try_backup" {
				return err
			}
			err = e.Err
		case *os.LinkError:
			err = e.Err
		default:
			return err
		}
	}
}
