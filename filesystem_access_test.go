package backupfs

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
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
	// Per-operation limits override the original measured counts where they differ.
	var reference struct {
		Workloads map[string]map[string]struct {
			Baseline map[string]int
			Limits   map[string]int
		}
	}
	data, err := os.ReadFile("testdata/fs_access_baseline.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &reference))
	measure := func(name string, run func()) {
		t.Helper()
		run()
		for _, layer := range []struct {
			name  string
			calls map[string]int
		}{
			{"base", baseCalls.takeCounts()},
			{"backup", backupCalls.takeCounts()},
		} {
			budget, ok := reference.Workloads[name][layer.name]
			require.True(t, ok, "missing reference for %s %s", name, layer.name)
			before, total := 0, 0
			for _, n := range budget.Baseline {
				before += n
			}
			for op, n := range layer.calls {
				total += n
				limit, ok := budget.Limits[op]
				if !ok {
					limit = budget.Baseline[op]
				}
				if n > limit {
					t.Errorf("%s %s: %d %s calls, budget %d", name, layer.name, n, op, limit)
				}
			}
			t.Logf("%s | %s | baseline=%d total=%d | %v", name, layer.name, before, total, layer.calls)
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

	measure("read only", func() {
		f, err := fsys.OpenFile(file, os.O_RDONLY, 0)
		require.NoError(t, err)
		b, err := io.ReadAll(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.Equal(t, "original", string(b))
	})
	measure("first overwrite", func() { write(file, "first") })
	measure("repeat overwrite", func() { write(file, "second") })
	measure("overwrite via link", func() { write(link, "third") })
	measure("create directories", func() { require.NoError(t, fsys.MkdirAll(stage, 0755)) })
	measure("create file", func() { write(filepath.Join(stage, "new"), "new") })
	measure("rename sibling", func() {
		require.NoError(t, fsys.Rename(filepath.Join(stage, "new"), filepath.Join(stage, "renamed")))
	})
	measure("refresh snapshot", func() {
		require.NoError(t, fsys.ForceBackup(leaf))
		require.NoError(t, fsys.ForceBackup(leaf))
	})
	measure("rename tree", func() { require.NoError(t, fsys.Rename(tree, moved)) })
	measure("remove moved tree", func() { require.NoError(t, fsys.RemoveAll(moved)) })
	measure("rollback", func() { require.NoError(t, fsys.Rollback()) })
	mustEqualFSState(t, baseState, base, root)
	mustEqualFSState(t, backupState, backup, "/")

	measure("remove original tree", func() { require.NoError(t, fsys.RemoveAll(tree)) })
	measure("rollback removal", func() { require.NoError(t, fsys.Rollback()) })
	mustEqualFSState(t, baseState, base, root)
	mustEqualFSState(t, backupState, backup, "/")
}

func TestRenameDirLooksUpSymlinkOnce(t *testing.T) {
	_, base, backup, _ := NewTestBackupFS(t)
	dir := testutils.AbsFilePath(t, "/tree")
	link := filepath.Join(dir, "link")
	require.NoError(t, base.Mkdir(dir, 0755))
	require.NoError(t, base.Symlink("target", link))
	counted := &lstatCountingFS{FS: base, calls: make(map[string]int)}

	require.NoError(t, NewBackupFS(counted, backup).Rename(dir, dir+"-moved"))
	require.Equal(t, 1, counted.calls[link])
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
	calls := counted.takeCounts()
	require.Equal(t, 1, calls["Open"]+calls["OpenFile"], "only enumerate the visible root")
	require.Equal(t, 2, calls["Lstat"], "only inspect the root and its visible file")
	fileMustContainText(t, base, kept, "keep")
	mustNotExist(t, base, visible)
}

func TestHiddenFSRemoveAllWithoutHiddenPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tree")
	createFile(t, NewOSFS(), filepath.Join(dir, "sub", "file"), "data")
	calls := newCountingFS(NewOSFS())
	fsys, err := NewHiddenFS(calls)
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, fsys.RemoveAll(dir))
		require.Equal(t, map[string]int{"RemoveAll": 1}, calls.takeCounts())
	}
}

func TestHiddenFSRemoveAllReusesResolvedDirectory(t *testing.T) {
	base := NewOSFS()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sub, hidden, visible := filepath.Join(root, "sub"), filepath.Join(root, "hidden"), filepath.Join(root, "visible")
	require.NoError(t, base.Mkdir(sub, 0700))
	createFile(t, base, hidden, "keep")
	createFile(t, base, visible, "remove")
	calls := newCountingFS(base)
	fsys, err := NewHiddenFS(calls, hidden)
	require.NoError(t, err)
	name := sub + separator + ".."

	_, _, err = resolvePathWithInfo(calls, name, followFinalSymlink)
	require.NoError(t, err)
	resolution := calls.takeCounts()["Lstat"]
	require.NoError(t, fsys.RemoveAll(name))
	require.Equal(t, resolution+2, calls.takeCounts()["Lstat"], "resolution plus the two visible children")
	fileMustContainText(t, base, hidden, "keep")
	mustNotExist(t, base, visible)
}

func TestCopySymlinkOwnershipAccesses(t *testing.T) {
	src, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	calls := newCountingFS(NewOSFS())
	dst, err := NewPrefixFS(calls, t.TempDir())
	require.NoError(t, err)
	createFile(t, src, "target", "source")
	createFile(t, dst, "target", "copied link target")
	require.NoError(t, src.Symlink("target", "link"))
	info, err := src.Lstat("link")
	require.NoError(t, err)
	calls.takeCounts()

	require.NoError(t, copySymlink(src, dst, "link", info))
	want := map[string]int{"Symlink": 1}
	if runtime.GOOS == "windows" {
		want["Lstat"] = 1 // PrefixFS checks the mapped volume directory.
	} else {
		want["Lchown"] = 1
	}
	require.Equal(t, want, calls.takeCounts())
	fileMustContainText(t, dst, "link", "copied link target")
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

func TestStatRegularFileAccesses(t *testing.T) {
	counted := newCountingFS(NewOSFS())
	base, err := NewPrefixFS(counted, t.TempDir())
	require.NoError(t, err)
	name := filepath.Join("one", "two", "file")
	createFile(t, base, name, "data")
	counted.takeCounts()

	want, err := base.Lstat(name)
	require.NoError(t, err)
	budget := counted.takeCounts()
	got, err := base.Stat(name)
	require.NoError(t, err)
	require.Equal(t, want.Size(), got.Size())
	require.Equal(t, budget, counted.takeCounts())
}

func TestPrefixFSMkdirAllExistingDirectory(t *testing.T) {
	calls := newCountingFS(NewOSFS())
	fsys, err := NewPrefixFS(calls, t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join("one", "two")
	require.NoError(t, fsys.MkdirAll(dir, 0700))
	calls.takeCounts()

	_, err = fsys.Lstat(dir)
	require.NoError(t, err)
	want := calls.takeCounts()
	require.NoError(t, fsys.MkdirAll(dir, 0755))
	require.Equal(t, want, calls.takeCounts())
}

func TestMkdirAllExistingEntrySkipsBackup(t *testing.T) {
	_, base, _, _ := NewTestBackupFS(t)
	counted := newCountingFS(NewOSFS())
	backup, err := NewPrefixFS(counted, t.TempDir())
	require.NoError(t, err)
	dir := testutils.AbsFilePath(t, "/one/two")
	require.NoError(t, base.MkdirAll(dir, 0700))

	fsys := NewBackupFS(base, backup)
	require.NoError(t, fsys.MkdirAll(dir, 0755))
	require.Empty(t, counted.takeCounts())

	t.Run("file", func(t *testing.T) {
		name := filepath.Join(dir, "file")
		createFile(t, base, name, "keep")
		require.Error(t, fsys.MkdirAll(name, 0755))
		require.Empty(t, counted.takeCounts())
		fileMustContainText(t, base, name, "keep")
	})
	t.Run("link to directory", func(t *testing.T) {
		link := dir + "-link"
		require.NoError(t, base.Symlink(filepath.Base(dir), link))
		require.NoError(t, fsys.MkdirAll(link, 0755))
		require.Empty(t, counted.takeCounts())
	})
}

func TestCreateExistingEntrySkipsBackup(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(FS, string) error
	}{
		{"Mkdir", func(f FS, path string) error { return f.Mkdir(path, 0755) }},
		{"Symlink", func(f FS, path string) error { return f.Symlink("target", path) }},
		{"OpenFile", func(f FS, path string) error {
			file, err := f.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				err = file.Close()
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, base, backup, _ := NewTestBackupFS(t)
			path := testutils.AbsFilePath(t, "/work/file")
			createFile(t, base, path, "original")
			calls := newCountingFS(backup)
			fsys := NewBackupFS(base, calls)

			require.ErrorIs(t, tc.call(fsys, path), os.ErrExist)
			require.Empty(t, calls.takeCounts())
			createFile(t, fsys, path, "changed")
			require.NoError(t, fsys.Rollback())
			fileMustContainText(t, base, path, "original")
		})
	}
}

func TestPrefixFSRenameChecksSharedParentOnce(t *testing.T) {
	calls := newCountingFS(NewOSFS())
	fsys, err := NewPrefixFS(calls, t.TempDir())
	require.NoError(t, err)
	from, to := filepath.Join("alias", "from"), filepath.Join("alias", "to")
	for _, dir := range []string{"one", "two"} {
		createFile(t, fsys, filepath.Join(dir, "from"), dir)
		require.NoError(t, fsys.Symlink(dir, "alias"))
		calls.takeCounts()
		_, err := fsys.Lstat(from)
		require.NoError(t, err)
		budget := calls.takeCounts()
		budget["Lstat"]-- // Rename only inspects the parent.
		budget["Rename"] = 1

		require.NoError(t, fsys.Rename(from, to))
		require.Equal(t, budget, calls.takeCounts())
		fileMustContainText(t, fsys, filepath.Join(dir, "to"), dir)
		require.NoError(t, fsys.Remove("alias"))
	}
}

func TestRollbackPreservesUntrackedChild(t *testing.T) {
	_, base, _, fsys := NewTestBackupFS(t)
	dir := testutils.AbsFilePath(t, "/new")
	child := filepath.Join(dir, "untracked")
	require.NoError(t, fsys.Mkdir(dir, 0755))
	createFile(t, base, child, "keep")

	require.ErrorIs(t, fsys.Rollback(), ErrRollbackFailed)
	fileMustContainText(t, base, child, "keep")
}
