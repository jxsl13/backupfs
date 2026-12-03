package backupfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// chaosFS fails one selected call. All other calls go to the real filesystem,
// including the bytes transferred before a read or write fails.
type chaosFS struct {
	FS
	op, path string
	after    int
	cause    error
	armed    bool
	fired    bool
}

func (c *chaosFS) fault(op, path string) error {
	if !c.armed || c.fired || op != c.op || path != c.path {
		return nil
	}
	c.fired = true
	return &fs.PathError{Op: op, Path: path, Err: c.cause}
}

func (c *chaosFS) Open(name string) (File, error) {
	f, err := c.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &chaosFile{File: f, fsys: c}, nil
}

func (c *chaosFS) OpenFile(name string, flag int, perm fs.FileMode) (File, error) {
	f, err := c.FS.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &chaosFile{File: f, fsys: c}, nil
}

func (c *chaosFS) Remove(name string) error {
	if err := c.fault("remove", name); err != nil {
		return err
	}
	return c.FS.Remove(name)
}

type chaosFile struct {
	File
	fsys *chaosFS
}

func (f *chaosFile) Read(p []byte) (int, error) {
	if err := f.fsys.fault("read", f.Name()); err != nil {
		n, readErr := f.File.Read(p[:min(f.fsys.after, len(p))])
		return n, errors.Join(err, readErr)
	}
	return f.File.Read(p)
}

func (f *chaosFile) Write(p []byte) (int, error) {
	if err := f.fsys.fault("write", f.Name()); err != nil {
		n, writeErr := f.File.Write(p[:min(f.fsys.after, len(p))])
		return n, errors.Join(err, writeErr)
	}
	return f.File.Write(p)
}

// Obtain the host's actual error for an incompatible file handle or a
// nonempty directory. This also works when the tests run as an administrator.
func nativeFault(t *testing.T, op string) error {
	t.Helper()
	dir := t.TempDir()
	flag := os.O_RDONLY
	if op == "read" {
		flag = os.O_WRONLY
	}
	f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|flag, 0600)
	require.NoError(t, err)
	switch op {
	case "read":
		_, err = f.Read(make([]byte, 1))
	case "write":
		_, err = f.Write([]byte{1})
	case "remove":
		err = os.Remove(dir)
	}
	require.NoError(t, f.Close())
	var pe *fs.PathError
	require.ErrorAs(t, err, &pe)
	return pe.Err
}

func FuzzBackupFSIOFailures(f *testing.F) {
	cases := []struct {
		op       string
		backup   bool
		rollback bool
	}{
		{op: "read"},
		{op: "write", backup: true},
		{op: "remove"},
		{op: "read", backup: true, rollback: true},
		{op: "write", rollback: true},
		{op: "remove", backup: true, rollback: true},
	}
	for i := range cases {
		f.Add(uint8(i), uint8(0), uint8(0))
		f.Add(uint8(i), uint8(1), uint8(5))
	}
	f.Fuzz(func(t *testing.T, scenario, entry, offset uint8) {
		root, err := filepath.Abs(separator)
		require.NoError(t, err)
		tempFS := func() FS {
			p, err := NewPrefixFS(NewOSFS(), t.TempDir())
			require.NoError(t, err)
			require.NoError(t, p.MkdirAll(root, 0700))
			return p
		}
		base, backup := tempFS(), tempFS()
		dir := filepath.Join(root, "work")
		files := []string{filepath.Join(dir, "first"), filepath.Join(dir, "second")}
		for _, name := range files {
			createFile(t, base, name, "original "+filepath.Base(name))
		}
		createFile(t, backup, filepath.Join(root, "unrelated"), "keep")
		before := createFSState(t, base, root)
		beforeBackup := createFSState(t, backup, root)

		tc := cases[int(scenario)%len(cases)]
		name := files[int(entry)%len(files)]
		c := &chaosFS{
			op: tc.op, path: name, after: int(offset) % len("original "+filepath.Base(name)),
			cause: nativeFault(t, tc.op), armed: !tc.rollback,
		}
		if tc.op == "remove" {
			c.path = dir
		}
		baseFS, backupFS := base, backup
		if tc.backup {
			c.FS, backupFS = backup, c
		} else {
			c.FS, baseFS = base, c
		}
		bfs := NewBackupFS(baseFS, backupFS)
		err = bfs.RemoveAll(dir)
		if tc.rollback {
			require.NoError(t, err)
			c.armed = true
			err = bfs.Rollback()
			require.ErrorIs(t, err, ErrRollbackFailed)
		}
		require.True(t, c.fired, "unreached %s fault on %s", c.op, c.path)
		require.Error(t, err)
		if !errors.Is(err, c.cause) {
			t.Errorf("%s lost native cause %v: %v", c.op, c.cause, err)
		}
		if !tc.rollback && tc.op != "remove" {
			fileMustContainText(t, base, name, "original "+filepath.Base(name))
		}
		require.NoError(t, bfs.Rollback())
		mustEqualFSState(t, before, base, root)
		mustEqualFSState(t, beforeBackup, backup, root)
		require.Empty(t, bfs.Map())
		require.NoError(t, bfs.Rollback())
	})
}
