package backupfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// OSFS calls the corresponding os functions directly. Both implementations see
// the same paths so the operation, filename and platform error can be compared.
func TestBackupFSMatchesOSErrors(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "file")
	missing := filepath.Join(dir, "missing")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
	require.NoError(t, os.Symlink("missing", link))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0755))
	bfs := New(t.TempDir())

	for _, tc := range []struct {
		name string
		call func(FS) error
	}{
		{"Stat", func(f FS) error { _, err := f.Stat(missing); return err }},
		{"Lstat", func(f FS) error { _, err := f.Lstat(missing); return err }},
		{"Readlink", func(f FS) error { _, err := f.Readlink(file); return err }},
		{"Open", func(f FS) error { _, err := f.Open(missing); return err }},
		{"Create", func(f FS) error { _, err := f.Create(dir); return err }},
		{"Create empty", func(f FS) error { _, err := f.Create(""); return err }},
		{"MkdirAll empty", func(f FS) error { return f.MkdirAll("", 0755) }},
		{"Remove empty", func(f FS) error { return f.Remove("") }},
		{"Rename empty", func(f FS) error { return f.Rename(file, "") }},
		{"Lchown empty", func(f FS) error { return f.Lchown("", -1, -1) }},
		{"OpenFile", func(f FS) error {
			_, err := f.OpenFile(link, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			return err
		}},
		{"Create below file", func(f FS) error {
			_, err := f.Create(filepath.Join(file, "child"))
			return err
		}},
		{"Mkdir", func(f FS) error { return f.Mkdir(link, 0755) }},
		{"MkdirAll file", func(f FS) error { return f.MkdirAll(file, 0755) }},
		{"MkdirAll relative parent", func(f FS) error { return f.MkdirAll(filepath.FromSlash("file/../file"), 0755) }},
		{"MkdirAll link", func(f FS) error { return f.MkdirAll(filepath.Join(link, "sub"), 0755) }},
		{"Remove", func(f FS) error { return f.Remove(missing) }},
		{"Rename", func(f FS) error { return f.Rename(missing, file) }},
		{"Rename parent", func(f FS) error {
			return f.Rename(filepath.Join(dir, "sub")+string(os.PathSeparator)+"..", filepath.Join(dir, "destination"))
		}},
		{"Symlink", func(f FS) error { return f.Symlink("another", link) }},
		{"Chmod", func(f FS) error { return f.Chmod(missing, 0600) }},
		{"Chown", func(f FS) error { return f.Chown(missing, -1, -1) }},
		{"Lchown", func(f FS) error { return f.Lchown(missing, -1, -1) }},
		{"Chtimes", func(f FS) error { return f.Chtimes(missing, time.Now(), time.Now()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.call(NewOSFS())
			require.Error(t, want)
			got := tc.call(bfs)
			require.Error(t, got)
			var errno syscall.Errno
			if errors.As(want, &errno) {
				require.ErrorIs(t, got, errno)
			}
			require.Equal(t, os.IsNotExist(want), os.IsNotExist(got))
			require.Equal(t, os.IsExist(want), os.IsExist(got))
			require.Equal(t, os.IsPermission(want), os.IsPermission(got))
			require.Equal(t, want.Error(), got.Error())
		})
	}
}

func TestBackupFSRemoveAllSpecialPaths(t *testing.T) {
	bfs := New(t.TempDir())
	require.Equal(t, os.RemoveAll(""), bfs.RemoveAll(""))
	dir := t.TempDir()
	file := filepath.Join(dir, "keep")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	dot := dir + string(os.PathSeparator) + "."
	want := os.RemoveAll(dot)
	require.Error(t, want)
	var pathErr *fs.PathError
	require.ErrorAs(t, want, &pathErr)
	got := bfs.RemoveAll(dot)
	require.ErrorIs(t, got, pathErr.Err)
	require.EqualError(t, got, want.Error())
	_, err := os.Stat(file)
	require.NoError(t, err)
}

func TestBackupFSOpenedFileNameMatchesOS(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "alias")
	require.NoError(t, os.Symlink("target", link))
	bfs := New(t.TempDir())
	for _, open := range []func(FS) (File, error){
		func(f FS) (File, error) { return f.Create(link) },
		func(f FS) (File, error) { return f.OpenFile(link, os.O_RDWR, 0600) },
	} {
		want, err := open(NewOSFS())
		require.NoError(t, err)
		got, err := open(bfs)
		require.NoError(t, err)
		require.Equal(t, want.Name(), got.Name())
		require.NoError(t, want.Close())
		require.NoError(t, got.Close())
	}
}

func TestBackupFSCreateMatchesOSPath(t *testing.T) {
	for _, suffix := range []string{"file/", "missing/../file", "alias/../file"} {
		t.Run(suffix, func(t *testing.T) {
			run := func(fsys FS) ([]byte, []byte, error) {
				dir := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested", "dir"), 0755))
				require.NoError(t, os.Symlink(filepath.Join("nested", "dir"), filepath.Join(dir, "alias")))
				local := filepath.Join(dir, "file")
				nested := filepath.Join(dir, "nested", "file")
				require.NoError(t, os.WriteFile(local, []byte("local"), 0600))
				require.NoError(t, os.WriteFile(nested, []byte("nested"), 0600))
				f, err := fsys.Create(dir + string(os.PathSeparator) + filepath.FromSlash(suffix))
				if err == nil {
					require.NoError(t, f.Close())
				}
				localData, readErr := os.ReadFile(local)
				require.NoError(t, readErr)
				nestedData, readErr := os.ReadFile(nested)
				require.NoError(t, readErr)
				return localData, nestedData, err
			}
			wantLocal, wantNested, want := run(NewOSFS())
			gotLocal, gotNested, got := run(New(t.TempDir()))
			if want == nil {
				require.NoError(t, got)
			} else {
				var errno syscall.Errno
				require.ErrorAs(t, want, &errno)
				require.ErrorIs(t, got, errno)
			}
			require.Equal(t, wantLocal, gotLocal)
			require.Equal(t, wantNested, gotNested)
		})
	}
}

func TestBackupFSMkdirAllMatchesOSParentTraversal(t *testing.T) {
	run := func(t *testing.T, fsys FS, dir, suffix string) (bool, bool) {
		path := dir + string(os.PathSeparator) + filepath.FromSlash(suffix)
		require.NoError(t, fsys.MkdirAll(path, 0755))
		isDir := func(name string) bool {
			info, err := fsys.Stat(filepath.Join(dir, name))
			return err == nil && info.IsDir()
		}
		first, last := isDir("first"), isDir("last")
		if bfs, ok := fsys.(*BackupFS); ok {
			require.NoError(t, bfs.Rollback())
			require.False(t, isDir("first"))
			require.False(t, isDir("last"))
		}
		return first, last
	}
	for _, suffix := range []string{"first/../last", "first/../"} {
		t.Run(suffix, func(t *testing.T) {
			wantFirst, wantLast := run(t, NewOSFS(), t.TempDir(), suffix)
			_, base, _, bfs := NewTestBackupFS(t)
			require.NoError(t, base.Mkdir("/work", 0755))
			gotFirst, gotLast := run(t, bfs, "/work", suffix)
			require.Equal(t, wantFirst, gotFirst)
			require.Equal(t, wantLast, gotLast)
		})
	}
}

func TestBackupFSMatchesOSSymlinkLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	for i := range 64 {
		link := filepath.Join(dir, strconv.Itoa(i))
		require.NoError(t, os.Symlink(filepath.Base(path), link))
		path = link
	}
	open := func(fsys FS) error {
		f, err := fsys.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		return f.Close()
	}
	want := open(NewOSFS())
	got := open(New(t.TempDir()))
	if want == nil {
		require.NoError(t, got)
	} else {
		require.EqualError(t, got, want.Error())
	}
}

func TestBackupFSRemoveAllMatchesOSDotPaths(t *testing.T) {
	for _, suffix := range []string{"./", "sub/.."} {
		t.Run(suffix, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "dir")
			path := dir + string(os.PathSeparator) + filepath.FromSlash(suffix)
			file := filepath.Join(dir, "child")
			run := func(fsys FS) (bool, bool, error) {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0755))
				require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
				err := fsys.RemoveAll(path)
				_, dirErr := os.Stat(dir)
				_, fileErr := os.Stat(file)
				return dirErr == nil, fileErr == nil, err
			}
			wantDir, wantFile, want := run(NewOSFS())
			bfs := New(t.TempDir())
			gotDir, gotFile, got := run(bfs)
			require.Equal(t, want, got)
			require.Equal(t, wantDir, gotDir)
			require.Equal(t, wantFile, gotFile)
			require.NoError(t, bfs.Rollback())
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "original", string(data))
			_, err = os.Stat(filepath.Join(dir, "sub"))
			require.NoError(t, err)
		})
	}
}
