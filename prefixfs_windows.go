package backupfs

import (
	"io/fs"
	"path/filepath"
	"strings"
)

// virtualAbs anchors unqualified names at the root of their virtual volume.
func virtualAbs(name string) (string, error) {
	if name == "" {
		return "", fs.ErrNotExist
	}
	name = filepath.FromSlash(name)
	if filepath.IsAbs(name) {
		return filepath.Clean(name), nil
	}
	volume := filepath.VolumeName(name)
	return filepath.Abs(filepath.Join(volume+separator, name[len(volume):]))
}

func driveLetter(s string) bool {
	return len(s) == 1 && (s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z')
}

// Drives and ordinary UNC shares retain their on-disk layout. Prefix an '@'
// when a server would collide with a drive or with an already escaped server.
func normalizeVolumePath(path string) string {
	volume := filepath.VolumeName(path)
	if serverShare, unc := strings.CutPrefix(volume, `\\`); unc {
		server, share, _ := strings.Cut(serverShare, separator)
		if driveLetter(strings.TrimLeft(server, "@")) {
			server = "@" + server
		}
		return filepath.Join(server, share, path[len(volume):])
	}
	return filepath.Join(strings.ToUpper(strings.TrimSuffix(volume, ":")), path[len(volume):])
}

func virtualLinkPath(rel string) (string, error) {
	volume, tail, _ := strings.Cut(rel, separator)
	if driveLetter(volume) {
		return filepath.Join(volume+":"+separator, tail), nil
	}
	if tail == "" {
		return "", fs.ErrNotExist
	}
	if driveLetter(strings.TrimLeft(volume, "@")) {
		volume = strings.TrimPrefix(volume, "@")
	}
	return `\\` + volume + separator + tail, nil
}

func (s *PrefixFS) nativeOperand(_ string, physical string) (string, error) {
	rel, err := filepath.Rel(s.prefix, physical)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fs.ErrNotExist
	}
	return physical, nil
}

func (s *PrefixFS) symlinkTarget(target, link, _ string) (string, error) {
	target = filepath.FromSlash(target)
	if filepath.VolumeName(target) == "" && strings.HasPrefix(target, separator) {
		// A root-relative target belongs to the volume containing the link.
		target = filepath.VolumeName(link) + target
	}
	if filepath.VolumeName(target) != "" {
		_, physical, err := s.prefixPath(target)
		return physical, err
	}
	dir := filepath.Dir(link)
	return filepath.Rel(dir, filepath.Join(dir, target))
}
