package backupfs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrefixFSRemoveAllSymlinksBehavior tests the behavior of os.RemoveAll and PrefixFS.RemoveAll
// for symlinks and compares the resulting directory content to ensure they are identical.
func TestPrefixFS_RemoveAllSymlinksBehavior(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		setupFunc    func(t *testing.T, osDir, prefixDir string)
		removeTarget string
	}{
		{
			name: "remove_directory_with_symlink_to_file",
			setupFunc: func(t *testing.T, osSetupDir, prefixSetupDir string) {
				// we compare the removal of os.RemoveAll with osDir as base directory
				// as well as PrefixFS.RemoveAll with prefixDir in order to compare the behavior of both implementations

				for _, basePath := range []string{osSetupDir, prefixSetupDir} {
					// Create a target file
					targetFile := filepath.Join(basePath, "target.txt")
					require.NoError(t, os.WriteFile(targetFile, []byte("test content"), 0644))

					// Create a directory with a symlink to the file
					testDir := filepath.Join(basePath, "testdir")
					require.NoError(t, os.Mkdir(testDir, 0755))
					symlinkPath := filepath.Join(testDir, "link_to_file")
					require.NoError(t, os.Symlink(targetFile, symlinkPath))
				}

			},
			removeTarget: "testdir",
		},
		{
			name: "remove_directory_with_symlink_to_directory",
			setupFunc: func(t *testing.T, osSetupDir, prefixSetupDir string) {

				for _, basePath := range []string{osSetupDir, prefixSetupDir} {
					// Create a target directory
					targetDir := filepath.Join(basePath, "targetdir")
					require.NoError(t, os.Mkdir(targetDir, 0755))
					require.NoError(t, os.WriteFile(filepath.Join(targetDir, "file.txt"), []byte("content"), 0644))

					// Create a directory with a symlink to the directory
					testDir := filepath.Join(basePath, "testdir")
					require.NoError(t, os.Mkdir(testDir, 0755))
					symlinkPath := filepath.Join(testDir, "link_to_dir")
					require.NoError(t, os.Symlink(targetDir, symlinkPath))

				}

			},
			removeTarget: "testdir",
		},
		{
			name: "remove_symlink_directly",
			setupFunc: func(t *testing.T, osSetupDir, prefixSetupDir string) {
				for _, basePath := range []string{osSetupDir, prefixSetupDir} {
					// Create a target file
					targetFile := filepath.Join(basePath, "target.txt")
					require.NoError(t, os.WriteFile(targetFile, []byte("test content"), 0644))

					// Create a symlink to the file
					symlinkPath := filepath.Join(basePath, "link_to_file")
					require.NoError(t, os.Symlink(targetFile, symlinkPath))
				}
			},
			removeTarget: "link_to_file",
		},
		{
			name: "remove_directory_with_nested_symlinks",
			setupFunc: func(t *testing.T, osSetupDir, prefixSetupDir string) {
				for _, basePath := range []string{osSetupDir, prefixSetupDir} {
					// Create target files and directories
					targetFile := filepath.Join(basePath, "target.txt")
					require.NoError(t, os.WriteFile(targetFile, []byte("test content"), 0644))

					targetDir := filepath.Join(basePath, "targetdir")
					require.NoError(t, os.Mkdir(targetDir, 0755))
					require.NoError(t, os.WriteFile(filepath.Join(targetDir, "nested.txt"), []byte("nested content"), 0644))

					// Create a directory structure with nested symlinks
					testDir := filepath.Join(basePath, "testdir")
					require.NoError(t, os.Mkdir(testDir, 0755))
					subDir := filepath.Join(testDir, "subdir")
					require.NoError(t, os.Mkdir(subDir, 0755))

					// Symlinks at different levels
					require.NoError(t, os.Symlink(targetFile, filepath.Join(testDir, "link1")))
					require.NoError(t, os.Symlink(targetDir, filepath.Join(testDir, "link2")))
					require.NoError(t, os.Symlink(targetFile, filepath.Join(subDir, "link3")))
				}

			},
			removeTarget: "testdir",
		},
	}

	// Create temporary directories for testing using the standard pattern
	rootPath := FuncPathTmp()

	for _, tc := range testCases {
		tc := tc // capture loop variable
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rootPath := filepath.Join(rootPath, tc.name)
			osFS := NewOSFS()

			// Create a unique base directory for this test
			testBasePath, err := TempDir(osFS, rootPath, fmt.Sprintf("%s-", TimesStamp()))
			require.NoError(t, err)

			// Create subdirectories for OS and PrefixFS testing
			osSetupDir := filepath.Join(testBasePath, "ostest")
			require.NoError(t, os.MkdirAll(osSetupDir, 0755))

			prefixTestDir := filepath.Join(testBasePath, "prefixtest")
			prefixSetupDir := filepath.Join(prefixTestDir, currentVolumeDriverLetter())
			require.NoError(t, os.MkdirAll(prefixSetupDir, 0755))

			// Setup the test scenario using the OS filesystem directly
			tc.setupFunc(t, osSetupDir, prefixSetupDir)

			prefixFS, err := NewPrefixFS(NewOSFS(), prefixTestDir)
			require.NoError(t, err)

			// Get initial directory contents before removal
			osContentsBefore, err := newFSState(osFS, osSetupDir, true)
			require.NoError(t, err)
			prefixContentsBefore, err := newFSState(prefixFS, currentVolumePrefix(), true) // root directory
			require.NoError(t, err)

			// Verify both directories have the same initial content
			require.Equal(t, osContentsBefore, prefixContentsBefore, "Initial directory contents should be identical")

			// Perform removal with OSFS.RemoveAll
			osErr := osFS.RemoveAll(filepath.Join(osSetupDir, tc.removeTarget))
			require.NoError(t, err)
			// Perform removal with PrefixFS.RemoveAll
			prefixErr := prefixFS.RemoveAll(filepath.Join(currentVolumePrefix(), tc.removeTarget))

			// Compare errors (both should succeed or fail in the same way)
			if osErr != nil {
				assert.Error(t, prefixErr, "PrefixFS.RemoveAll should fail if OSFS.RemoveAll fails")
			} else {
				assert.NoError(t, prefixErr, "PrefixFS.RemoveAll should succeed if OSFS.RemoveAll succeeds")
			}

			// Get directory contents after removal
			osContentsAfter, err := newFSState(osFS, osSetupDir, true)
			require.NoError(t, err)
			prefixContentsAfter, err := newFSState(prefixFS, currentVolumePrefix(), true)
			require.NoError(t, err)

			// Compare final directory contents
			assert.Equal(t, osContentsAfter, prefixContentsAfter, "Directory contents should be identical after RemoveAll operations")

			t.Logf("Initial contents: %d items", len(osContentsBefore))
			t.Logf("Final contents: %d items", len(osContentsAfter))
			t.Logf("Removed items: %d", len(osContentsBefore)-len(osContentsAfter))
		})
	}
}

func TestPrefixFSVirtualRoot(t *testing.T) {
	fsys, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll(separator, 0755))
	root, err := filepath.Abs(separator)
	require.NoError(t, err)
	t.Run("relative paths", func(t *testing.T) {
		f, err := fsys.Create("entry")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = fsys.Stat(filepath.Join(root, "entry"))
		require.NoError(t, err)
		_, err = fsys.Stat(filepath.FromSlash("../entry"))
		require.NoError(t, err)
	})
	t.Run("lookup error", func(t *testing.T) {
		_, err := fsys.Open("missing")
		var pe *os.PathError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, "missing", pe.Path)
		require.True(t, os.IsNotExist(err))
	})
	t.Run("failing parent", func(t *testing.T) {
		f, err := fsys.Create(filepath.Join(root, "file"))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		err = fsys.MkdirAll(filepath.Join(root, "file", "child"), 0755)
		var pe *os.PathError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, filepath.Join(root, "file"), pe.Path)
	})
	t.Run("rename error", func(t *testing.T) {
		err := fsys.Rename("missing", "new")
		var le *os.LinkError
		require.ErrorAs(t, err, &le)
		require.Equal(t, "missing", le.Old)
		require.Equal(t, "new", le.New)
		require.True(t, os.IsNotExist(err))
	})
	t.Run("closed file", func(t *testing.T) {
		f, err := fsys.Open(root)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = f.Stat()
		var pe *os.PathError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, root, pe.Path)
	})
	t.Run("link to root", func(t *testing.T) {
		link := filepath.Join(root, "root-link")
		require.NoError(t, fsys.Symlink(root, link))
		target, err := fsys.Readlink(link)
		require.NoError(t, err)
		require.Equal(t, root, target)
	})
}

func TestBackupFSUsesPrefixRootForRelativeNames(t *testing.T) {
	_, base, _, bfs := NewTestBackupFS(t)
	createFile(t, base, "/entry", "original")
	createFile(t, bfs, "entry", "changed")
	fileMustContainText(t, base, "/entry", "changed")
	require.NoError(t, bfs.Rollback())
	fileMustContainText(t, base, "/entry", "original")
}

func TestPrefixFSLinkBelowRootRequiresDirectoryBoundary(t *testing.T) {
	fsys, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	_, err = fsys.linkBelowRoot(fsys.prefix + "-other")
	require.ErrorIs(t, err, os.ErrNotExist)
}
