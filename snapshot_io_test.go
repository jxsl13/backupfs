package backupfs

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func snapshotFixture(t testing.TB, size int) (*BackupFS, string, []byte) {
	t.Helper()
	base, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	root, err := filepath.Abs(separator)
	require.NoError(t, err)
	dir := filepath.Join(root, "work", "one", "two")
	require.NoError(t, base.MkdirAll(dir, 0700))
	name := filepath.Join(dir, "file")
	data := bytes.Repeat([]byte("abcd"), size/4)
	f, err := base.Create(name)
	require.NoError(t, err)
	_, err = f.Write(data)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return NewWithFS(base, filepath.Join(root, "backup")), name, data
}

func TestSnapshotRollbackAccesses(t *testing.T) {
	bfs, name, data := snapshotFixture(t, 4<<20)
	base, backup := newCountingFS(bfs.BaseFS()), newCountingFS(bfs.BackupFS())
	bfs = NewBackupFS(base, backup)
	f, err := bfs.Create(name)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	checkTransfer := func(source, target map[string]int) {
		t.Helper()
		if source["File.Read"] > 17 || target["File.Write"] > 16 {
			t.Errorf("4 MiB transfer: %d reads, %d writes", source["File.Read"], target["File.Write"])
		}
	}
	checkTransfer(base.takeCounts(), backup.takeCounts())
	require.NoError(t, bfs.Rollback())
	baseCalls := base.takeCounts()
	checkTransfer(backup.takeCounts(), baseCalls)
	require.Zero(t, baseCalls["MkdirAll"], "all original parent directories still exist")
	f, err = bfs.Open(name)
	require.NoError(t, err)
	got, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, data, got)
}

func BenchmarkSnapshotRollback(b *testing.B) {
	for _, size := range []int{4 << 10, 4 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			bfs, name, _ := snapshotFixture(b, size)
			b.SetBytes(int64(2 * size))
			b.ReportAllocs()
			for b.Loop() {
				f, err := bfs.Create(name)
				if err != nil {
					b.Fatal(err)
				}
				if err := f.Close(); err != nil {
					b.Fatal(err)
				}
				if err := bfs.Rollback(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
