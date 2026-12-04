package backupfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jxsl13/backupfs/internal/testutils"
	"github.com/stretchr/testify/require"
)

func TestCreateThroughSymlinkChainRollsBackTarget(t *testing.T) {
	_, base, backup, bfs := NewTestBackupFS(t)
	createFile(t, base, "/target", "original")
	require.NoError(t, base.Symlink("target", "/second"))
	require.NoError(t, base.Symlink("second", "/first"))

	createFile(t, bfs, "/first", "changed")
	fileMustContainText(t, backup, "/target", "original")
	require.NoError(t, bfs.Rollback())
	fileMustContainText(t, base, "/first", "original")
}

func TestCreateAtDanglingSymlink(t *testing.T) {
	for name, create := range map[string]func(FS) error{
		"Mkdir":          func(fsys FS) error { return fsys.Mkdir("/link", 0755) },
		"MkdirAll":       func(fsys FS) error { return fsys.MkdirAll("/link", 0755) },
		"MkdirAll child": func(fsys FS) error { return fsys.MkdirAll("/link/sub", 0755) },
		"Symlink":        func(fsys FS) error { return fsys.Symlink("another", "/link") },
		"OpenFile": func(fsys FS) error {
			f, err := fsys.OpenFile("/link", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				return f.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, base, _, bfs := NewTestBackupFS(t)
			require.NoError(t, base.Symlink("missing", "/link"))
			require.Error(t, create(base))
			require.Error(t, create(bfs))
			mustNotExist(t, base, "/missing")
		})
	}
}

func TestRollbackRestoresReplacedDirectory(t *testing.T) {
	_, base, _, bfs := NewTestBackupFS(t)
	createFile(t, base, "/dir/child", "original")
	require.NoError(t, bfs.RemoveAll("/dir"))
	createFile(t, bfs, "/dir", "replacement")

	require.NoError(t, bfs.Rollback())
	fileMustContainText(t, base, "/dir/child", "original")
}

func TestRollbackRestoresParentModTimeAfterChildren(t *testing.T) {
	_, base, _, bfs := NewTestBackupFS(t)
	createFile(t, base, "/dir/child", "original")
	past := time.Unix(1000000000, 0)
	require.NoError(t, base.Chtimes("/dir", past, past))
	require.NoError(t, bfs.Remove("/dir/child"))

	require.NoError(t, bfs.Rollback())
	info, err := base.Stat("/dir")
	require.NoError(t, err)
	require.True(t, past.Equal(info.ModTime()), "restored directory mtime: %v", info.ModTime())
}

type unreadableBackup struct {
	FS
}

func (b unreadableBackup) Open(string) (File, error) { return nil, fs.ErrPermission }

func TestRollbackCanRetryUnreadableBackup(t *testing.T) {
	_, base, backup, bfs := NewTestBackupFS(t)
	createFile(t, base, "/file", "original")
	require.NoError(t, bfs.Remove("/file"))
	bfs.backup = unreadableBackup{backup}

	require.ErrorIs(t, bfs.Rollback(), ErrRollbackFailed)
	fileMustContainText(t, backup, "/file", "original")
	bfs.backup = backup
	require.NoError(t, bfs.Rollback())
	fileMustContainText(t, base, "/file", "original")
}

func TestRollbackRetryPreservesRestoredSymlinkTarget(t *testing.T) {
	_, base, backup, bfs := NewTestBackupFS(t)
	link := testutils.AbsFilePath(t, "/link")
	createFile(t, base, "/target/child", "original")
	require.NoError(t, base.Symlink("target", link))
	require.NoError(t, bfs.Remove(link))
	createFile(t, bfs, filepath.Join(link, "child"), "new")

	fault := &chaosFS{FS: backup, op: "remove", path: link, cause: fs.ErrPermission, armed: true}
	bfs.backup = fault
	require.ErrorIs(t, bfs.Rollback(), fs.ErrPermission)
	require.True(t, fault.fired)
	symlinkMustExistWithTragetPath(t, base, link, "target")

	require.NoError(t, bfs.Rollback())
	fileMustContainText(t, base, "/target/child", "original")
}

func TestRollbackPreservesUntrackedChildOfReplacementDirectory(t *testing.T) {
	_, base, _, bfs := NewTestBackupFS(t)
	dir := testutils.AbsFilePath(t, "/entry")
	require.NoError(t, base.Symlink("target", dir))
	require.NoError(t, bfs.Remove(dir))
	require.NoError(t, bfs.Mkdir(dir, 0755))
	child := filepath.Join(dir, "untracked")
	createFile(t, base, child, "keep")

	require.ErrorIs(t, bfs.Rollback(), ErrRollbackFailed)
	fileMustContainText(t, base, child, "keep")
	require.NoError(t, base.Remove(child))
	require.NoError(t, bfs.Rollback())
	symlinkMustExistWithTragetPath(t, base, dir, "target")
}

func TestRollbackAfterChmodReadOnly(t *testing.T) {
	_, base, _, bfs := NewTestBackupFS(t)
	createFile(t, base, "/file", "original")
	original, err := base.Stat("/file")
	require.NoError(t, err)
	require.NoError(t, bfs.Chmod("/file", 0444))

	require.NoError(t, bfs.Rollback())
	info, err := base.Stat("/file")
	require.NoError(t, err)
	require.Equal(t, original.Mode(), info.Mode())
}

func TestRollbackRemovesReadOnlyDirectorySnapshot(t *testing.T) {
	_, base, backup, bfs := NewTestBackupFS(t)
	require.NoError(t, base.Mkdir("/dir", 0755))
	require.NoError(t, base.Chmod("/dir", 0555))
	require.NoError(t, bfs.Chmod("/dir", 0755))
	require.NoError(t, bfs.Rollback())
	mustNotExist(t, backup, "/dir")
}
