package backupfs

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzRollbackPreservesUnrelatedTrees(f *testing.F) {
	const (
		other  = 1
		grow   = 0
		move   = 1 << 1
		alias  = 2 << 1
		remove = 3 << 1
		file   = 4 << 1
		nested = 1 << 4
	)
	f.Add(uint8(0), []byte{}, []byte{})
	f.Add(uint8(5), []byte{move | other, alias | other | nested}, []byte{12, 3})
	f.Add(uint8(11), []byte{file, grow | other, move | other, alias | other}, []byte{13, 17, 2})
	f.Add(uint8(14), []byte{remove | other, grow, alias | nested}, []byte{2, 1})

	f.Fuzz(func(t *testing.T, layout uint8, operations, failures []byte) {
		root, err := filepath.Abs(separator)
		require.NoError(t, err)
		base, backup := chaosTestFS(t, root), chaosTestFS(t, root)
		dir := filepath.Join(root, "work")
		slots := [2]string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
		targets := [2]string{filepath.Join(dir, "target-a"), filepath.Join(dir, "target-b")}
		originals := [2]string{filepath.Join(dir, "first"), filepath.Join(dir, "second")}
		children := [2]string{"leaf", filepath.Join("nested", "leaf")}
		var protected [2][]pathState
		for i, target := range targets {
			for _, child := range children {
				createFile(t, base, filepath.Join(target, child), "original "+target+child)
			}
			protected[i] = createFSState(t, base, target)
			createFile(t, base, originals[i], "original")
			switch layout >> (2 * i) & 3 {
			case 1:
				require.NoError(t, base.Symlink(filepath.Base(target), slots[i]))
			case 2:
				createFile(t, base, slots[i], "original")
			case 3:
				createFile(t, base, filepath.Join(slots[i], children[1]), "original")
			}
		}
		unrelated := filepath.Join(root, "unrelated")
		createFile(t, backup, unrelated, "keep")
		before := createFSState(t, base, dir)
		beforeBackup := createFSState(t, backup, root)

		bfs := NewBackupFS(base, backup)
		// Start with a directory renamed away from a path that becomes a symlink.
		program := append([]byte{grow | nested, move, alias}, operations[:min(len(operations), 10)]...)
		for _, step := range program {
			index := step & other
			slot, destination := slots[index], slots[1-index]
			variant := (step & nested) >> 4
			switch step & 0x0e {
			case grow:
				require.NoError(t, bfs.RemoveAll(slot))
				createFile(t, bfs, filepath.Join(slot, children[variant]), "temporary")
			case move:
				info, exists, err := lexists(base, slot)
				require.NoError(t, err)
				if exists && info.IsDir() {
					require.NoError(t, bfs.RemoveAll(destination))
					require.NoError(t, bfs.Rename(slot, destination))
				}
			case alias:
				require.NoError(t, bfs.RemoveAll(slot))
				require.NoError(t, bfs.Symlink(filepath.Base(targets[variant]), slot))
			case remove:
				require.NoError(t, bfs.RemoveAll(slot))
			case file:
				require.NoError(t, bfs.RemoveAll(slot))
				createFile(t, bfs, slot, "temporary")
			}
		}
		addition := filepath.Join(dir, "added")
		createFile(t, bfs, addition, "temporary")
		for _, path := range originals {
			require.NoError(t, bfs.Remove(path))
		}

		retryAfter := func(op, path string, backupSide bool, after int) {
			t.Helper()
			fault := &chaosFS{op: op, path: path, cause: fs.ErrPermission, armed: true, after: after}
			if backupSide {
				fault.FS, bfs.backup = backup, fault
			} else {
				fault.FS, bfs.base = base, fault
			}
			t.Logf("rollback fault: %s %s (backup=%t, after=%d)", op, path, backupSide, after)
			err := bfs.Rollback()
			require.True(t, fault.fired, "rollback never reached the fault: %v", err)
			require.ErrorIs(t, err, ErrRollbackFailed)
			require.ErrorIs(t, err, fault.cause)
			for i, target := range targets {
				mustEqualFSState(t, protected[i], base, target)
			}
			fileMustContainText(t, backup, unrelated, "keep")

			journal, err := bfs.MarshalJSON()
			require.NoError(t, err)
			bfs = NewBackupFS(base, backup)
			require.NoError(t, bfs.UnmarshalJSON(journal))
		}

		retryAfter("remove", addition, false, 0)
		// Restore faults retain the snapshots for later attempts, including partial I/O.
		ops := [...]string{"read", "write", "close"}
		for _, selector := range failures[:min(len(failures), 3)] {
			op := ops[selector%3]
			retryAfter(op, originals[(selector/3)%2], op == "read", int(selector/6)%8)
		}
		retryAfter("remove", originals[0], true, 0)

		require.NoError(t, bfs.Rollback())
		require.Empty(t, bfs.Map())
		require.NoError(t, bfs.Rollback())
		mustEqualFSState(t, before, base, dir)
		mustEqualFSState(t, beforeBackup, backup, root)
	})
}
