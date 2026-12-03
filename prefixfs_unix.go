//go:build linux || darwin

package backupfs

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
)

func virtualAbs(name string) (string, error) {
	if name == "" {
		return "", fs.ErrNotExist
	}
	return filepath.Join("/", name), nil
}

func normalizeVolumePath(path string) string { return path }

func virtualLinkPath(rel string) (string, error) {
	if rel == "." {
		return "/", nil
	}
	return "/" + rel, nil
}

// The kernel must see trailing slashes and traverse each directory before "..".
// Clamp a parent step at the virtual root, including one reached via a symlink.
func (s *PrefixFS) nativeOperand(name, _ string) (string, error) {
	rel := strings.TrimLeft(name, "/")
	if rel == "" {
		return s.prefix, nil
	}
	rel, err := s.clampParents("", rel)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(s.prefix, "/") + "/" + rel, nil
}

func (s *PrefixFS) symlinkTarget(target, _, physicalLink string) (string, error) {
	if filepath.IsAbs(target) {
		return s.nativeOperand(target, "")
	}
	link, err := s.linkBelowRoot(physicalLink)
	if err != nil {
		return "", err
	}
	dir, _ := filepath.Split(link)
	return s.clampParents(dir, target)
}

// dir is relative to the backing root and includes its final slash when nonempty.
func (s *PrefixFS) clampParents(dir, rel string) (string, error) {
	if !hasParentComponent(rel) {
		return rel, nil
	}
	var path strings.Builder
	var parent string
	for component := range strings.SplitSeq(rel, "/") {
		if component == ".." {
			if parent == "" {
				var err error
				parent, _, err = s.resolveBackingPath(dir+path.String(), true)
				// With external links enabled, leave traversal beyond the mount to the base.
				if err != nil && (!s.opts.EnableSymlinkEscape || !errors.Is(err, fs.ErrNotExist)) {
					return "", err
				}
			}
			if parent == s.prefix {
				component = "."
			} else if parent != "" {
				// A consecutive ".." starts at this already resolved directory.
				parent = filepath.Dir(parent)
			}
		} else {
			parent = ""
		}
		if path.Len() > 0 {
			path.WriteByte('/')
		}
		path.WriteString(component)
	}
	return path.String(), nil
}
