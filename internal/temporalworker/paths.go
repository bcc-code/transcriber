package temporalworker

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// Path is a file as bcc-media-flows passes it: a named drive and a path on it.
// The JSON shape is flows' paths.Path, so it must not change.
type Path struct {
	Drive string `json:"Drive"`
	Path  string `json:"Path"`
}

// Drives maps a flows drive name to where that drive is mounted on this host.
type Drives map[string]string

// ParseDrives reads "name=/mount,name=/mount".
func ParseDrives(spec string) (Drives, error) {
	drives := Drives{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, mount, ok := strings.Cut(part, "=")
		name, mount = strings.TrimSpace(name), strings.TrimSpace(mount)
		if !ok || name == "" || !filepath.IsAbs(mount) {
			return nil, fmt.Errorf("drive %q: want name=/absolute/mount", part)
		}
		drives[name] = filepath.Clean(mount)
	}
	return drives, nil
}

// Local returns where p is on this host.
func (d Drives) Local(p Path) (string, error) {
	mount, ok := d[p.Drive]
	if !ok {
		return "", fmt.Errorf("drive %q is not mounted on this transcriber", p.Drive)
	}
	local := filepath.Join(mount, p.Path)
	// filepath.Join cleans "..", so this catches a path climbing out of its drive.
	if local != mount && !strings.HasPrefix(local, mount+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q leaves drive %q", p.Path, p.Drive)
	}
	return local, nil
}

// FromLocal turns a file on this host back into a drive path. When mounts
// nest, the deepest one wins.
func (d Drives) FromLocal(local string) (Path, error) {
	local = filepath.Clean(local)
	names := make([]string, 0, len(d))
	for name := range d {
		names = append(names, name)
	}
	// Longest mount first, then by name so the result doesn't depend on map order.
	sort.Slice(names, func(i, j int) bool {
		if len(d[names[i]]) != len(d[names[j]]) {
			return len(d[names[i]]) > len(d[names[j]])
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		rel, ok := strings.CutPrefix(local, d[name]+string(filepath.Separator))
		if ok {
			return Path{Drive: name, Path: rel}, nil
		}
	}
	return Path{}, fmt.Errorf("%s is on none of the transcriber's drives", local)
}
