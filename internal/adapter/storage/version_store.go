package storage

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/KarpelesLab/reflink"
)

// VersionStore manages the .versions/ directory. It operates outside of
// LocalStorage's os.Root sandbox because reflink requires filesystem paths.
// All inputs come from trusted server code, not user input.
type VersionStore struct {
	dataDir     string
	realDataDir string
	versionsDir string
}

func NewVersionStore(dataDir, versionsDir string) (*VersionStore, error) {
	if err := os.MkdirAll(versionsDir, 0755); err != nil {
		return nil, fmt.Errorf("create versions directory: %w", err)
	}
	realDataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	// Half-written versions from a crash
	if left, err := filepath.Glob(filepath.Join(versionsDir, tempPrefix+"*")); err == nil {
		for _, p := range left {
			os.Remove(p)
		}
	}
	return &VersionStore{
		dataDir:     dataDir,
		realDataDir: realDataDir,
		versionsDir: versionsDir,
	}, nil
}

// safeDataPath lexically validates a data-relative path (leading slash
// optional) and returns the absolute filesystem path under dataDir.
func (s *VersionStore) safeDataPath(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimLeft(rel, "/")))
	sep := string(filepath.Separator)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+sep) {
		return "", fmt.Errorf("invalid data path: %q", rel)
	}
	return filepath.Join(s.dataDir, clean), nil
}

// safeVersionsPath lexically validates a versions-relative path and returns
// the absolute filesystem path under versionsDir.
func (s *VersionStore) safeVersionsPath(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimLeft(rel, "/")))
	sep := string(filepath.Separator)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+sep) {
		return "", fmt.Errorf("invalid versions path: %q", rel)
	}
	return filepath.Join(s.versionsDir, clean), nil
}

// TestReflink probes whether the versions directory filesystem supports
// reflinks by creating a temp file and attempting reflink.Always. Logs the
// result. Returns true if supported.
func (s *VersionStore) TestReflink() bool {
	src := filepath.Join(s.versionsDir, ".reflink_test")
	dst := filepath.Join(s.versionsDir, ".reflink_test.ref")

	if err := os.WriteFile(src, []byte("probe"), 0644); err != nil {
		slog.Info("reflink test: cannot write probe file", "error", err)
		return false
	}
	defer os.Remove(src)

	err := reflink.Always(src, dst)
	if err != nil {
		os.Remove(dst)
		slog.Info("reflinks unsupported; versioning will fall back to io.Copy", "error", err)
		return false
	}
	os.Remove(dst)
	slog.Info("reflinks supported on versions filesystem")
	return true
}

// StoreVersion copies the file at data-relative filePath into the versions
// directory. Returns the versions-relative path of the copy, which stays fixed
// when the file is later renamed.
func (s *VersionStore) StoreVersion(filePath string, timestampNs int64) (string, error) {
	srcAbs, err := s.safeDataPath(filePath)
	if err != nil {
		return "", err
	}
	parent, err := ResolveInside(s.realDataDir, filepath.Dir(srcAbs))
	if err != nil {
		return "", fmt.Errorf("resolve version source: %w", err)
	}
	srcAbs = filepath.Join(parent, filepath.Base(srcAbs))

	versionRel := versionBlobPath(strings.TrimPrefix(filePath, "/"), timestampNs)
	dstAbs, err := s.safeVersionsPath(versionRel)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(dstAbs), 0755); err != nil {
		return "", fmt.Errorf("create version parent dir: %w", err)
	}

	if err := copyOver(srcAbs, dstAbs, s.versionsDir, 0); err != nil {
		return "", fmt.Errorf("copy version: %w", err)
	}

	return versionRel, nil
}

// versionBlobPath appends the timestamp, shortening the name to fit NAME_MAX
func versionBlobPath(rel string, timestampNs int64) string {
	dir, base := path.Split(rel)
	suffix := fmt.Sprintf(".%d", timestampNs)
	for len(base)+len(suffix) > 255 {
		_, size := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-size]
	}
	return dir + base + suffix
}

// RestoreVersion copies the version file over the current file, keeping the
// current file's permissions.
func (s *VersionStore) RestoreVersion(filePath, versionRel string) error {
	srcAbs, err := s.safeVersionsPath(versionRel)
	if err != nil {
		return err
	}
	dstAbs, err := s.safeDataPath(filePath)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(dstAbs), 0755); err != nil {
		return fmt.Errorf("create data parent dir: %w", err)
	}

	// Post-MkdirAll symlink resolution: defense-in-depth against a
	// symlink-in-ancestor escape, mirroring trash restore containment.
	parent, err := ResolveInside(s.realDataDir, filepath.Dir(dstAbs))
	if err != nil {
		return fmt.Errorf("restore destination: %w", err)
	}
	dstAbs = filepath.Join(parent, filepath.Base(dstAbs))

	var mode os.FileMode
	if info, err := os.Lstat(dstAbs); err == nil && info.Mode().IsRegular() {
		mode = info.Mode().Perm()
	}
	if err := copyOver(srcAbs, dstAbs, parent, mode); err != nil {
		// Same Windows check as LocalStorage.replace
		if perr := os.Rename(dstAbs, dstAbs); IsInUse(perr) {
			err = perr
		}
		return fmt.Errorf("restore version: %w", err)
	}
	return nil
}

// copyOver clones or copies src to a temp file in tmpDir, then renames it over dst. dst is untouched on failure.
// Mode 0 keeps the default permissions.
func copyOver(src, dst, tmpDir string, mode os.FileMode) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}

	tmp := filepath.Join(tmpDir, TempName())
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(tmp)
		}
	}()

	// reflink's own fallback stops at 2 GiB, so copy here instead
	if reflink.Reflink(out, in, false) != nil {
		if _, err = io.Copy(out, in); err != nil {
			return err
		}
	}
	written, err := out.Stat()
	if err != nil {
		return err
	}
	if written.Size() < info.Size() {
		return fmt.Errorf("copied %d of %d bytes", written.Size(), info.Size())
	}
	if mode != 0 {
		if err = out.Chmod(mode); err != nil {
			return err
		}
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// DeleteVersion removes a version file from disk.
func (s *VersionStore) DeleteVersion(versionRel string) error {
	abs, err := s.safeVersionsPath(versionRel)
	if err != nil {
		return err
	}
	if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete version file: %w", err)
	}
	return nil
}
