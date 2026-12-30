package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// ErrFileAtPath: a directory target is occupied by a non-directory.
var ErrFileAtPath = errors.New("a file occupies the path")

// MakeDir creates a single directory. The parent must already exist.
func (s *LocalStorage) MakeDir(dirPath string) error {
	dirPath = cleanPath(dirPath)
	err := s.root.Mkdir(dirPath, 0755)
	if err != nil && os.IsExist(err) {
		// Stat, not Lstat: a symlink to a dir can be used as a folder.
		// A dangling symlink fails Stat and counts as a non-directory blocker.
		if info, serr := s.root.Stat(dirPath); serr != nil || !info.IsDir() {
			return fmt.Errorf("mkdir %s: %w", dirPath, ErrFileAtPath)
		}
	}
	return err
}

// SameEntry reports whether two paths name one directory entry, at most in different case.
// A link and its target, or two hardlinks, are different entries.
func (s *LocalStorage) SameEntry(path1, path2 string) bool {
	path1, path2 = cleanPath(path1), cleanPath(path2)
	if !strings.EqualFold(path1, path2) {
		return false
	}
	fi1, err := s.root.Lstat(path1)
	if err != nil {
		return false
	}
	fi2, err := s.root.Lstat(path2)
	if err != nil {
		return false
	}
	return os.SameFile(fi1, fi2)
}

// Rename changes the name of a file or directory within the same parent.
// newName must not contain path separators.
func (s *LocalStorage) Rename(filePath, newName string) error {
	filePath = cleanPath(filePath)
	parent := path.Dir(filePath)
	newPath := path.Join(parent, newName)
	return s.root.Rename(filePath, newPath)
}

// Move relocates paths into a destination directory.
// If os.Rename fails with EXDEV (cross-device), it falls back to copy+delete.
// Returns per-item results.
func (s *LocalStorage) Move(paths []string, destination string) []OpResult {
	destination = cleanPath(destination)
	results := make([]OpResult, len(paths))

	for i, p := range paths {
		p = cleanPath(p)
		// The EXDEV fallback copies, and copying a tree into itself never ends
		if s.insideSelf(p, destination) {
			results[i] = OpResult{Path: "/" + p, Error: "cannot move a directory into itself"}
			continue
		}
		results[i] = s.moveLocked(p, path.Join(destination, path.Base(p)))
	}

	return results
}

// moveLocked holds dst's lock from the conflict check through the rename, so an upload can't land between
func (s *LocalStorage) moveLocked(p, dst string) OpResult {
	defer s.lockDest(dst)()

	// os.Rename silently replaces an existing destination; fail the item
	// instead. SameEntry allows no-op moves into the current parent.
	if _, statErr := s.root.Lstat(dst); statErr == nil && !s.SameEntry(p, dst) {
		return OpResult{Path: "/" + p, Error: "a file or directory already exists at /" + dst}
	}

	err := s.root.Rename(p, dst)
	if err != nil && IsCrossDevice(err) {
		// Cross-device: copy then delete original
		err = s.copyOne(context.Background(), p, dst, true)
		if err == nil {
			SyncDir(filepath.Join(s.dataPath, path.Dir(dst)))
			err = s.root.RemoveAll(p)
		}
	}

	res := OpResult{Path: "/" + p, Success: err == nil}
	if err != nil {
		res.Error = opError("move", p, err)
	}
	return res
}

// Copy duplicates paths into a destination directory.
// Files are streamed; directories are copied recursively.
// If the destination name already exists, a unique name is generated.
// Stops when ctx ends. Returns per-item results.
func (s *LocalStorage) Copy(ctx context.Context, paths []string, destination string) []OpResult {
	destination = cleanPath(destination)
	results := make([]OpResult, len(paths))

	for i, p := range paths {
		p = cleanPath(p)
		// Copying a tree into itself recurses unboundedly (copyDir creates
		// dst before reading src), so reject self-containment up front.
		if s.insideSelf(p, destination) {
			results[i] = OpResult{Path: "/" + p, Error: "cannot copy a directory into itself"}
			continue
		}
		results[i] = s.copyLocked(ctx, p, path.Join(destination, path.Base(p)))
	}

	return results
}

// copyLocked copies under the chosen name's lock, picking again if an upload took the name meanwhile
func (s *LocalStorage) copyLocked(ctx context.Context, p, want string) OpResult {
	for {
		dst, err := s.uniqueName(want)
		if err != nil {
			return OpResult{Path: "/" + want, Error: err.Error()}
		}
		unlock := s.lockDest(dst)
		if _, err := s.root.Lstat(dst); err == nil {
			unlock()
			continue
		}
		err = s.copyOne(ctx, p, dst, false)
		unlock()
		res := OpResult{Path: "/" + dst, Success: err == nil}
		if err != nil {
			res.Error = opError("copy", p, err)
		}
		return res
	}
}

// SetPathLocker shares the upload finalize lock, so Move and Copy can't race an upload to one name
func (s *LocalStorage) SetPathLocker(lock func(p string) (unlock func())) {
	s.lockPath = lock
}

func (s *LocalStorage) lockDest(p string) func() {
	if s.lockPath == nil {
		return func() {}
	}
	return s.lockPath(p)
}

// insideSelf reports whether dst is p or under it, by file identity so case and alias forms count
func (s *LocalStorage) insideSelf(p, dst string) bool {
	if p == "." || dst == p || strings.HasPrefix(dst, p+"/") {
		return true
	}
	// Lstat: a link is moved or copied as a link, so it can go anywhere
	src, err := s.root.Lstat(p)
	if err != nil || !src.IsDir() {
		return false
	}
	// Windows also splits on \ and folds x\..\y
	for d := filepath.ToSlash(filepath.Clean(filepath.FromSlash(dst))); ; d = path.Dir(d) {
		if fi, err := s.root.Stat(d); err == nil && os.SameFile(src, fi) {
			return true
		}
		if d == "." || d == "/" {
			return false
		}
	}
}

// uniqueName returns dst unchanged if it doesn't exist, otherwise appends
// " (copy)", " (copy 2)", etc. until a free name is found.
func (s *LocalStorage) uniqueName(dst string) (string, error) {
	if _, err := s.root.Lstat(dst); err != nil {
		return dst, nil
	}

	dir := path.Dir(dst)
	name, ext := SplitName(path.Base(dst))

	candidate := path.Join(dir, name+" (copy)"+ext)
	if _, err := s.root.Lstat(candidate); err != nil {
		return candidate, nil
	}

	for i := 2; i <= 99; i++ {
		candidate = path.Join(dir, fmt.Sprintf("%s (copy %d)%s", name, i, ext))
		if _, err := s.root.Lstat(candidate); err != nil {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("too many copies of %s", path.Base(dst))
}

// Delete removes paths (files or directories, recursively).
// Returns per-item results. Reports an error if a path does not exist.
func (s *LocalStorage) Delete(paths []string) []OpResult {
	results := make([]OpResult, len(paths))

	for i, p := range paths {
		p = cleanPath(p)

		// Check existence first; RemoveAll is idempotent on missing paths
		if _, err := s.root.Lstat(p); err != nil {
			results[i] = OpResult{Path: "/" + p, Success: false, Error: opError("delete", p, err)}
			continue
		}

		err := s.root.RemoveAll(p)
		results[i] = OpResult{Path: "/" + p, Success: err == nil}
		if err != nil {
			results[i].Error = opError("delete", p, err)
		}
	}

	return results
}

var errSpecialFile = errors.New("pipe, socket or device")

// opError logs err and returns a fixed client-facing message, so syscall text never leaks.
func opError(op, p string, err error) string {
	switch {
	case IsInUse(err):
		return "file is in use, try again"
	case errors.Is(err, os.ErrNotExist):
		return "not found"
	case errors.Is(err, os.ErrExist):
		return "already exists"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, syscall.ENOSPC):
		return "not enough disk space"
	case errors.Is(err, errSpecialFile):
		return "pipes, sockets and devices can't be copied"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	slog.Warn("storage operation failed", "op", op, "path", p, "error", err)
	return op + " failed"
}

// SplitName splits base into stem and extension, keeping dotfiles like ".env" whole.
func SplitName(base string) (string, string) {
	ext := path.Ext(base)
	if ext == base {
		return base, ""
	}
	return base[:len(base)-len(ext)], ext
}

// OpResult reports the outcome of a single item in a batch operation.
type OpResult struct {
	Path    string `json:"path"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// copyOne copies a single file or directory recursively from src to dst. durable forces a folder's files to disk
// first, for callers that delete the original.
func (s *LocalStorage) copyOne(ctx context.Context, src, dst string, durable bool) error {
	info, err := s.root.Lstat(src)
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return s.copyFile(ctx, src, dst, info.Mode(), s.WriteFile)
	}
	// Build under a temp name so a failed copy leaves no partial folder
	tmp := path.Join(path.Dir(dst), TempName())
	write := func(p string, r io.Reader) error { return s.writeNew(p, r, durable) }
	if err = s.copyDir(ctx, src, tmp, write); err == nil {
		err = s.root.Rename(tmp, dst)
	}
	if err != nil {
		_ = s.root.RemoveAll(tmp)
	}
	return err
}

// copyFile copies a single file from src to dst, storing its content with write.
func (s *LocalStorage) copyFile(ctx context.Context, src, dst string, mode os.FileMode, write writeFunc) error {
	if s.isLink(src, mode) {
		if mode&os.ModeIrregular != 0 {
			return CopyJunction(filepath.Join(s.dataPath, src), filepath.Join(s.dataPath, dst))
		}
		// Keep links to folders, and links the root can't follow, as links
		if info, err := s.root.Stat(src); err != nil || info.IsDir() {
			target, err := s.root.Readlink(src)
			if err != nil {
				return err
			}
			return s.root.Symlink(target, dst)
		}
	}

	// Opening a pipe waits for a writer forever
	if info, err := s.root.Stat(src); err == nil && isSpecial(info.Mode()) {
		return fmt.Errorf("copy %s: %w", src, errSpecialFile)
	}
	srcFile, err := s.root.Open(src)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer srcFile.Close()

	return write(dst, ContextReader(ctx, srcFile))
}

// SyncDir forces a finished rename in dir to disk, before the original is deleted. No-op where folders can't be synced.
func SyncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

type writeFunc func(p string, r io.Reader) error

// writeNew writes a file straight to its name. Only for a folder still under a temp name, which hides partial files.
func (s *LocalStorage) writeNew(p string, r io.Reader, durable bool) error {
	f, err := s.root.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return fmt.Errorf("write data: %w", err)
	}
	if durable {
		if err := f.Sync(); err != nil {
			return fmt.Errorf("sync: %w", err)
		}
	}
	return f.Close()
}

// ContextReader fails reads once ctx ends
func ContextReader(ctx context.Context, r io.Reader) io.Reader {
	return &contextReader{ctx, r}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// copyDir recursively copies a directory tree from src to dst.
func (s *LocalStorage) copyDir(ctx context.Context, src, dst string, write writeFunc) error {
	if err := s.root.Mkdir(dst, 0755); err != nil {
		return fmt.Errorf("mkdir %q: %w", dst, err)
	}

	dir, err := s.root.Open(src)
	if err != nil {
		return err
	}

	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcChild := path.Join(src, entry.Name())
		dstChild := path.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := s.copyDir(ctx, srcChild, dstChild, write); err != nil {
				return err
			}
		} else {
			if err := s.copyFile(ctx, srcChild, dstChild, entry.Type(), write); err != nil {
				return err
			}
		}
	}

	return nil
}

// Exists reports whether a path exists inside the root.
func (s *LocalStorage) Exists(filePath string) (bool, error) {
	filePath = cleanPath(filePath)
	_, err := s.root.Lstat(filePath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	// Match Lstat: Linux reports a path under a file as ENOTDIR. Windows
	// reports both that and a merely-missing parent as ERROR_PATH_NOT_FOUND,
	// matching ENOTDIR and ErrNotExist alike, so the not-exist check above
	// must stay first. Normalize so a file blocker classifies either way.
	if errors.Is(err, syscall.ENOTDIR) {
		return false, fmt.Errorf("lstat %s: %w", filePath, ErrNotADirectory)
	}
	return false, err
}

// WriteFile writes data from src to the given path, creating parent
// directories as needed. Atomic replace: bytes go to an O_EXCL temp sibling,
// fsync, then rename over the destination; a mid-write failure leaves any
// existing file untouched.
func (s *LocalStorage) WriteFile(filePath string, src io.Reader) error {
	filePath = cleanPath(filePath)

	// Ensure parent directories exist
	dir := path.Dir(filePath)
	if dir != "." {
		if err := s.mkdirAll(dir); err != nil {
			return fmt.Errorf("create parent dirs: %w", err)
		}
	}

	tmpPath := path.Join(dir, TempName())

	f, err := s.root.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}

	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		_ = s.root.Remove(tmpPath)
		return fmt.Errorf("write data: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = s.root.Remove(tmpPath)
		return fmt.Errorf("sync: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = s.root.Remove(tmpPath)
		return fmt.Errorf("close: %w", err)
	}

	if err := s.replace(tmpPath, filePath); err != nil {
		_ = s.root.Remove(tmpPath)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// replace renames tmp over dst. IsInUse error if dst is open elsewhere.
func (s *LocalStorage) replace(tmp, dst string) error {
	err := s.root.Rename(tmp, dst)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	// Windows says only "access denied" here; renaming dst to itself gives the real reason
	if perr := s.root.Rename(dst, dst); IsInUse(perr) {
		return perr
	}
	return err
}

// AdoptFile moves an externally-stored file (a path OUTSIDE the root, e.g.
// the tus upload store) to destPath inside the root without copying: fsync
// the source (upload chunks are never fsynced upstream), hardlink it to a
// temp sibling of the destination, then rename into place through os.Root so
// containment and atomic-replace semantics match WriteFile. The source name
// is left for its owner's cleanup. Any link failure (cross-device,
// filesystem without hardlinks) falls back to an atomic copy of the source.
func (s *LocalStorage) AdoptFile(srcPath, destPath string) error {
	destPath = cleanPath(destPath)

	dir := path.Dir(destPath)
	if dir != "." {
		if err := s.mkdirAll(dir); err != nil {
			return fmt.Errorf("create parent dirs: %w", err)
		}
	}

	// O_RDWR: Windows refuses to flush read-only handles.
	src, err := os.OpenFile(srcPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	if err := src.Sync(); err != nil {
		src.Close()
		return fmt.Errorf("sync source: %w", err)
	}

	tmpPath := path.Join(dir, TempName())

	// os.Link takes a raw OS path, so alone among the writes here it is not
	// confined by s.root: a symlinked parent segment (which mkdirAll lets pass
	// when root.Stat cannot follow it) would land the file outside the root,
	// where the rename and its cleanup then both fail and strand the bytes.
	if dir != "." {
		if info, serr := s.root.Stat(dir); serr != nil || !info.IsDir() {
			defer src.Close()
			return s.WriteFile(destPath, src)
		}
	}

	linkPath := filepath.Join(s.dataPath, filepath.FromSlash(tmpPath))
	if err := os.Link(srcPath, linkPath); err != nil {
		// Any link failure (cross-device, no-hardlink filesystem, permissions)
		// streams through the atomic copy path instead.
		defer src.Close()
		return s.WriteFile(destPath, src)
	}
	src.Close()

	if err := s.replace(tmpPath, destPath); err != nil {
		// Raw path: the link was made raw, so root.Remove cannot reach it.
		_ = os.Remove(linkPath)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// CheckHardlink reports whether a file in dir can be hardlinked into the data
// root, which is the fast path AdoptFile takes on upload finalization. Its
// fallback to a full copy is correct but silent, so callers surface the
// degradation. Separate bind mounts of one filesystem fail here with EXDEV
// even though both report the same device, so only an attempt settles it.
func (s *LocalStorage) CheckHardlink(dir string) error {
	f, err := os.CreateTemp(dir, ".onyx-linkprobe-*")
	if err != nil {
		return fmt.Errorf("create probe file: %w", err)
	}
	srcPath := f.Name()
	f.Close()
	defer os.Remove(srcPath)

	linkPath := filepath.Join(s.dataPath, filepath.Base(srcPath))
	if err := os.Link(srcPath, linkPath); err != nil {
		return err
	}
	// Linking succeeded; a failed cleanup must not be reported as a link failure.
	if err := os.Remove(linkPath); err != nil {
		slog.Warn("hardlink probe cleanup failed", "path", linkPath, "error", err)
	}
	return nil
}

// UniqueName returns the path unchanged if it doesn't exist, otherwise
// appends " (1)", " (2)", etc. until a free name is found.
// Exported for use by the upload system.
func (s *LocalStorage) UniqueName(filePath string) (string, error) {
	filePath = cleanPath(filePath)
	taken, err := s.Exists(filePath)
	if err != nil {
		return "", err
	}
	if !taken {
		return filePath, nil
	}

	dir := path.Dir(filePath)
	name, ext := SplitName(path.Base(filePath))

	for i := 1; i <= 999; i++ {
		candidate := path.Join(dir, fmt.Sprintf("%s (%d)%s", name, i, ext))
		taken, err := s.Exists(candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("too many copies of %s", path.Base(filePath))
}

// ErrNotADirectory: a path segment that must be a directory exists as a file.
var ErrNotADirectory = errors.New("path segment is not a directory")

// mkdirAll creates a directory and all parents inside the root.
func (s *LocalStorage) mkdirAll(dirPath string) error {
	if info, err := s.root.Stat(dirPath); err == nil && info.IsDir() {
		return nil
	}
	parts := strings.Split(dirPath, "/")
	current := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if current == "" {
			current = part
		} else {
			current = current + "/" + part
		}
		err := s.root.Mkdir(current, 0755)
		if err != nil {
			if !os.IsExist(err) {
				return err
			}
			// Stat, not Lstat: a symlink-to-dir segment is traversable, keep it.
			if info, serr := s.root.Stat(current); serr == nil && !info.IsDir() {
				return fmt.Errorf("mkdir %s: %w", current, ErrNotADirectory)
			}
		}
	}
	return nil
}

// Windows ERROR_NOT_SAME_DEVICE from a rename across drives. EEXIST on Linux, so Windows only.
const errorNotSameDevice = syscall.Errno(17)

// IsCrossDevice reports whether a rename or link failed because the two paths are on different devices
func IsCrossDevice(err error) bool {
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) {
		return false
	}
	if errors.Is(linkErr.Err, syscall.EXDEV) {
		return true
	}
	return runtime.GOOS == "windows" && errors.Is(linkErr.Err, errorNotSameDevice)
}

// Windows ERROR_SHARING_VIOLATION. EPIPE on Linux, so Windows only.
const errorSharingViolation = syscall.Errno(32)

// IsInUse reports whether Windows refused because another program has the file open
func IsInUse(err error) bool {
	return runtime.GOOS == "windows" && errors.Is(err, errorSharingViolation)
}
