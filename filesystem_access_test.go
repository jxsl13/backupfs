package backupfs

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/jxsl13/backupfs/internal/testutils"
	"github.com/stretchr/testify/require"
)

// Run with go test -v -run '^TestFilesystemAccesses$' to see every operation.
// Setup and verification use the underlying filesystems and are not counted.
func TestFilesystemAccesses(t *testing.T) {
	_, base, backup, _ := NewTestBackupFS(t)
	root := testutils.AbsFilePath(t, "/work")
	tree := filepath.Join(root, "tree")
	file := filepath.Join(tree, "file")
	leaf := filepath.Join(tree, "sub", "leaf")
	link := filepath.Join(root, "current")
	stage := filepath.Join(root, "stage", "deep")
	moved := filepath.Join(root, "moved")

	createFile(t, base, file, "original")
	createFile(t, base, leaf, "leaf")
	require.NoError(t, base.Symlink(filepath.Join("tree", "file"), link))
	baseState := createFSState(t, base, root)
	backupState := createFSState(t, backup, "/")

	baseCalls, backupCalls := newCountingFS(base), newCountingFS(backup)
	fsys := NewBackupFS(baseCalls, backupCalls)
	measure := func(name string, maxBase, maxBackup int, run func()) {
		t.Helper()
		run()
		for _, layer := range []struct {
			name  string
			calls map[string]int
			limit int
		}{
			{"base", baseCalls.takeCounts(), maxBase},
			{"backup", backupCalls.takeCounts(), maxBackup},
		} {
			total := 0
			for _, n := range layer.calls {
				total += n
			}
			t.Logf("%s | %s | total=%d | %v", name, layer.name, total, layer.calls)
			if layer.calls["Lstat"] > layer.limit {
				t.Errorf("%s %s: %d Lstat calls, budget %d", name, layer.name, layer.calls["Lstat"], layer.limit)
			}
		}
	}
	write := func(path, contents string) {
		t.Helper()
		f, err := fsys.Create(path)
		require.NoError(t, err)
		_, err = f.WriteString(contents)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	measure("read only", 0, 0, func() {
		f, err := fsys.OpenFile(file, os.O_RDONLY, 0)
		require.NoError(t, err)
		b, err := io.ReadAll(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.Equal(t, "original", string(b))
	})
	measure("first overwrite", 0, 0, func() { write(file, "first") })
	measure("repeat overwrite", 0, 0, func() { write(file, "second") })
	measure("overwrite via link", 0, 0, func() { write(link, "third") })
	measure("create directories", 0, 0, func() { require.NoError(t, fsys.MkdirAll(stage, 0755)) })
	measure("create file", 0, 0, func() { write(filepath.Join(stage, "new"), "new") })
	measure("rename sibling", 0, 0, func() {
		require.NoError(t, fsys.Rename(filepath.Join(stage, "new"), filepath.Join(stage, "renamed")))
	})
	measure("refresh snapshot", 0, 0, func() {
		require.NoError(t, fsys.ForceBackup(leaf))
		require.NoError(t, fsys.ForceBackup(leaf))
	})
	measure("rename tree", 0, 0, func() { require.NoError(t, fsys.Rename(tree, moved)) })
	measure("remove moved tree", 0, 0, func() { require.NoError(t, fsys.RemoveAll(moved)) })
	measure("rollback", 0, 0, func() { require.NoError(t, fsys.Rollback()) })
	mustEqualFSState(t, baseState, base, root)
	mustEqualFSState(t, backupState, backup, "/")

	measure("remove original tree", 0, 0, func() { require.NoError(t, fsys.RemoveAll(tree)) })
	measure("rollback removal", 0, 0, func() { require.NoError(t, fsys.Rollback()) })
	mustEqualFSState(t, baseState, base, root)
	mustEqualFSState(t, backupState, backup, "/")
}

func TestRenameRechecksSymlinkParent(t *testing.T) {
	_, base, backup, _ := NewTestBackupFS(t)
	counted := newCountingFS(base)
	fsys := NewBackupFS(counted, backup)
	root := testutils.AbsFilePath(t, "/work")
	link := filepath.Join(root, "view")

	for _, dir := range []string{"one", "two"} {
		createFile(t, base, filepath.Join(root, dir, "from"), dir)
		require.NoError(t, base.Symlink(dir, link))
		require.NoError(t, fsys.Rename(filepath.Join(link, "from"), filepath.Join(link, "to")))
		fileMustContainText(t, base, filepath.Join(root, dir, "to"), dir)
		require.Equal(t, 1, counted.takeCounts()["Readlink"])
		require.NoError(t, base.Remove(link))
	}
}

func TestHiddenFSRemoveAllSkipsHiddenSubtree(t *testing.T) {
	_, base, _, _ := NewTestBackupFS(t)
	root := testutils.AbsFilePath(t, "/work")
	hidden := filepath.Join(root, "hidden")
	kept := filepath.Join(hidden, "nested", "file")
	visible := filepath.Join(root, "visible")
	createFile(t, base, kept, "keep")
	createFile(t, base, visible, "remove")
	counted := newCountingFS(base)
	fsys, err := NewHiddenFS(counted, hidden)
	require.NoError(t, err)

	require.NoError(t, fsys.RemoveAll(root))
	require.Equal(t, 1, counted.takeCounts()["Open"], "only enumerate the visible root")
	fileMustContainText(t, base, kept, "keep")
	mustNotExist(t, base, visible)
}

func TestMkdirAllBelowMissingParent(t *testing.T) {
	_, base, backup, _ := NewTestBackupFS(t)
	counted := newCountingFS(base)
	fsys := NewBackupFS(counted, backup)
	root := testutils.AbsFilePath(t, "/new")

	require.NoError(t, fsys.MkdirAll(filepath.Join(root, "a", "b", "c", "d", "e"), 0755))
	require.Equal(t, 2, counted.takeCounts()["Lstat"], "volume root and first missing directory")
	require.NoError(t, fsys.Rollback())
	mustNotExist(t, base, root)
}
