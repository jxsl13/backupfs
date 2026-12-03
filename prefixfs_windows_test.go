package backupfs

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrefixFSWindowsVolumeLinks(t *testing.T) {
	fsys, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll("links", 0755))
	for _, target := range []string{
		`X:\folder\item`,
		`\\SERVER\SHARE\folder\item`,
		`\\X\SHARE\folder\item`,
	} {
		link := filepath.Join("links", "alias")
		require.NoError(t, fsys.Symlink(target, link))
		got, err := fsys.Readlink(link)
		require.NoError(t, err)
		require.Equal(t, target, got)
		require.NoError(t, fsys.Remove(link))
	}
}

func TestPrefixFSWindowsRootRelativeLink(t *testing.T) {
	fsys, err := NewPrefixFS(NewOSFS(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll(`X:\dir`, 0755))
	require.NoError(t, fsys.Symlink(`\item`, `X:\dir\alias`))
	got, err := fsys.Readlink(`X:\dir\alias`)
	require.NoError(t, err)
	require.Equal(t, `X:\item`, got)

	drive, err := PrefixPath(fsys.prefix, `X:\SHARE\item`)
	require.NoError(t, err)
	share, err := PrefixPath(fsys.prefix, `\\X\SHARE\item`)
	require.NoError(t, err)
	require.NotEqual(t, drive, share)
}
