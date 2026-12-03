//go:build linux || darwin

package backupfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrefixFSConsecutiveParents(t *testing.T) {
	base := newCountingFS(NewOSFS())
	fsys, err := NewPrefixFS(base, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll("one/two", 0755))
	require.NoError(t, fsys.Symlink("one/two", "alias"))
	createFile(t, fsys, "file", "data")
	base.takeCounts()

	info, err := fsys.Stat("alias/../../file")
	require.NoError(t, err)
	require.EqualValues(t, 4, info.Size())
	require.Equal(t, 2, base.takeCounts()["Readlink"])
}

func TestPrefixFSMkdirAllCreatesDirectoryBeforeDotDot(t *testing.T) {
	root := t.TempDir()
	fsys, err := NewPrefixFS(NewOSFS(), root)
	require.NoError(t, err)
	require.NoError(t, fsys.Mkdir("existing", 0755))
	require.NoError(t, fsys.MkdirAll("missing/../existing", 0755))
	require.DirExists(t, filepath.Join(root, "missing"))
}

func TestPrefixFSUnixOpenPathMatchesOS(t *testing.T) {
	for _, path := range []string{"file/", "alias/../file", "missing/../file", `C:\literal`} {
		t.Run(path, func(t *testing.T) {
			run := func(prefix, allowExternal bool) (string, string, error) {
				dir := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested", "dir"), 0755))
				require.NoError(t, os.Symlink("nested/dir", filepath.Join(dir, "alias")))
				for _, name := range []string{"file", "nested/file"} {
					require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0600))
				}
				var fsys FS = NewOSFS()
				name := dir + "/" + path
				if prefix {
					var err error
					fsys, err = NewPrefixFS(fsys, dir, PrefixFSWithEnableSymlinkEscape(allowExternal))
					require.NoError(t, err)
					name = path
				}
				f, err := fsys.Create(name)
				if err == nil {
					require.NoError(t, f.Close())
				}
				read := func(name string) string {
					data, err := os.ReadFile(filepath.Join(dir, name))
					require.NoError(t, err)
					return string(data)
				}
				return read("file"), read("nested/file"), err
			}
			wantFile, wantNested, wantErr := run(false, false)
			for _, allowExternal := range []bool{false, true} {
				gotFile, gotNested, gotErr := run(true, allowExternal)
				if wantErr == nil {
					require.NoError(t, gotErr)
				} else {
					var errno syscall.Errno
					require.ErrorAs(t, wantErr, &errno)
					require.ErrorIs(t, gotErr, errno)
				}
				require.Equal(t, wantFile, gotFile)
				require.Equal(t, wantNested, gotNested)
			}
		})
	}
}

func TestPrefixFSUnixNestedRootThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested", "dir"), 0755))
	require.NoError(t, os.Symlink("nested/dir", filepath.Join(dir, "alias")))
	parent, err := NewPrefixFS(NewOSFS(), dir)
	require.NoError(t, err)
	child, err := NewPrefixFS(parent, "alias/..")
	require.NoError(t, err)
	f, err := child.Create("entry")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = os.Stat(filepath.Join(dir, "nested", "entry"))
	require.NoError(t, err)
}

func TestPrefixFSUnixReadlinkPreservesParentComponents(t *testing.T) {
	fsys, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll("nested/dir", 0755))
	require.NoError(t, fsys.Symlink("nested/dir", "alias"))
	for _, target := range []string{"alias/../../item", "/alias/../../item"} {
		require.NoError(t, fsys.Symlink(target, "link"))
		got, err := fsys.Readlink("link")
		require.NoError(t, err)
		require.Equal(t, target, got)
		require.NoError(t, fsys.Remove("link"))
	}
}
