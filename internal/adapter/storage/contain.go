package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveInside follows links in abs and returns the real path. Error if it leaves realRoot or crosses a junction.
func ResolveInside(realRoot, abs string) (string, error) {
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	sep := string(filepath.Separator)
	// A drive root keeps its separator
	root := strings.TrimSuffix(realRoot, sep)
	if resolved == realRoot {
		return resolved, nil
	}
	if !strings.HasPrefix(resolved, root+sep) {
		return "", fmt.Errorf("path escapes data directory")
	}
	// EvalSymlinks leaves junctions unresolved
	cur := root
	for _, seg := range strings.Split(strings.TrimPrefix(resolved, root+sep), sep) {
		cur += sep + seg
		info, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if IsLink(cur, info.Mode()) {
			return "", fmt.Errorf("path crosses a link")
		}
	}
	return resolved, nil
}

// IsLink reports whether the entry at the OS path abs is a symlink or junction
func IsLink(abs string, mode os.FileMode) bool {
	if mode&os.ModeSymlink != 0 {
		return true
	}
	// Junctions read as irregular, but so do cloud placeholder files
	if mode&os.ModeIrregular == 0 {
		return false
	}
	_, err := os.Readlink(abs)
	return err == nil
}
