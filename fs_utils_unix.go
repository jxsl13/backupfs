//go:build linux || darwin
// +build linux darwin

package backupfs

import (
	"io/fs"
	"iter"
	"strings"
	"syscall"
)

// reference: os package
var chmodBits fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

func toUID(from fs.FileInfo) int {
	if stat, ok := from.Sys().(*syscall.Stat_t); ok {
		return int(stat.Uid)
	}
	// invalid uid = default value
	return -1
}

func toGID(from fs.FileInfo) int {
	if stat, ok := from.Sys().(*syscall.Stat_t); ok {
		return int(stat.Gid)
	}
	// invalid uid = default value
	return -1
}

func ignorableChownError(err error) error {
	return err
}

func ignorableChtimesError(err error) error {
	return err
}

// On Unix, each ".." is reached through the preceding directory.
func directoriesBeforeDotDot(name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if !strings.Contains(name, "..") {
			return
		}
		start := 0
		for component := range strings.SplitSeq(name, "/") {
			if component == ".." && !yield(name[:max(0, start-1)]) {
				return
			}
			start += len(component) + 1
		}
	}
}

func retryReadOnlyDir(_ FS, _ string, _ fs.FileInfo, err error) error {
	return err
}
