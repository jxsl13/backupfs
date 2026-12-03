//go:build darwin || windows

package backupfs

import "strings"

// HiddenFS conservatively hides case variants on macOS and Windows.
func foldPath(path string) string { return strings.ToLower(path) }
