package storage

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Elexation/onyx/internal/domain"
)

// LocalStorage provides traversal-safe filesystem access through os.Root.
type LocalStorage struct {
	root     *os.Root
	dataPath string
	realPath string // dataPath, absolute and with links resolved
	lockPath func(p string) (unlock func())
}

// NewLocalStorage opens dataPath as an os.Root; only AdoptFile, CheckHardlink and the junction copy in copyFile bypass it
func NewLocalStorage(dataPath string) (*LocalStorage, error) {
	root, err := os.OpenRoot(dataPath)
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", dataPath, err)
	}
	realPath, err := filepath.Abs(dataPath)
	if err == nil {
		realPath, err = filepath.EvalSymlinks(realPath)
	}
	if err != nil {
		root.Close()
		return nil, fmt.Errorf("resolve root %q: %w", dataPath, err)
	}
	return &LocalStorage{root: root, dataPath: dataPath, realPath: realPath}, nil
}

// DiskUsage returns the used and total byte counts for the filesystem
// containing the data directory.
func (s *LocalStorage) DiskUsage() (used, total uint64, err error) {
	return diskUsage(s.dataPath)
}

// Close releases the root handle.
func (s *LocalStorage) Close() error {
	return s.root.Close()
}

// FS returns an fs.FS backed by the confined os.Root. Walks through this FS
// cannot escape the data directory via symlinks, unlike os.DirFS.
func (s *LocalStorage) FS() fs.FS {
	return s.root.FS()
}

// ListDir returns the contents of a directory.
func (s *LocalStorage) ListDir(dirPath string) ([]domain.FileInfo, error) {
	dirPath = cleanPath(dirPath)

	f, err := s.root.Open(dirPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	items := make([]domain.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		itemPath := path.Join(dirPath, entry.Name())
		fi := domain.FileInfo{
			Name:    entry.Name(),
			Path:    "/" + itemPath,
			IsDir:   entry.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		}

		folder := itemPath
		if s.isLink(itemPath, entry.Type()) {
			folder, fi.IsDir = s.FolderBehindLink(itemPath)
		}
		if fi.IsDir {
			if sub, err := s.root.Open(cleanPath(folder)); err == nil {
				if subEntries, err := sub.ReadDir(-1); err == nil {
					fi.ItemCount = int64(len(subEntries))
					for _, se := range subEntries {
						if se.IsDir() {
							fi.HasSubDirs = true
							break
						}
					}
				}
				sub.Close()
			}
		} else {
			fi.MIMEType = s.detectFileMIME(itemPath, entry.Name())
		}

		items = append(items, fi)
	}

	return items, nil
}

// ListDirs returns only directory entries, skipping files and MIME detection.
// For each directory it checks whether it contains subdirectories (HasSubDirs)
// but does not compute ItemCount.
func (s *LocalStorage) ListDirs(dirPath string) ([]domain.FileInfo, error) {
	dirPath = cleanPath(dirPath)

	f, err := s.root.Open(dirPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	items := make([]domain.FileInfo, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		itemPath := path.Join(dirPath, entry.Name())
		fi := domain.FileInfo{
			Name:    entry.Name(),
			Path:    "/" + itemPath,
			IsDir:   true,
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		}

		if sub, err := s.root.Open(itemPath); err == nil {
			if subEntries, err := sub.ReadDir(-1); err == nil {
				for _, se := range subEntries {
					if se.IsDir() {
						fi.HasSubDirs = true
						break
					}
				}
			}
			sub.Close()
		}

		items = append(items, fi)
	}

	return items, nil
}

// Stat returns metadata for a single path.
func (s *LocalStorage) Stat(filePath string) (*domain.FileInfo, error) {
	filePath = cleanPath(filePath)

	info, err := s.root.Stat(filePath)
	if err != nil {
		return nil, err
	}

	fi := &domain.FileInfo{
		Name:    info.Name(),
		Path:    path.Join("/", filePath),
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().Unix(),
	}

	if !info.IsDir() {
		fi.MIMEType = s.detectFileMIME(filePath, info.Name())
	}

	return fi, nil
}

// Lstat returns metadata for a single path without following symlinks.
func (s *LocalStorage) Lstat(filePath string) (*domain.FileInfo, error) {
	filePath = cleanPath(filePath)

	info, err := s.root.Lstat(filePath)
	if err != nil {
		// Linux reports a path under a file as ENOTDIR. Windows reports both that
		// and a merely-missing parent as ERROR_PATH_NOT_FOUND, which matches
		// ENOTDIR and ErrNotExist alike, so not-exist must win: this wrap drops the
		// original error, and classifying a missing parent as a blocker fails every
		// upload into a folder that does not exist yet.
		if !os.IsNotExist(err) && errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("lstat %s: %w", filePath, ErrNotADirectory)
		}
		return nil, err
	}

	return &domain.FileInfo{
		Name:    info.Name(),
		Path:    path.Join("/", filePath),
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().Unix(),
	}, nil
}

// Open returns a ReadSeekCloser for the file at the given path,
// along with its modification time and size (for http.ServeContent).
func (s *LocalStorage) Open(filePath string) (io.ReadSeekCloser, time.Time, int64, error) {
	filePath = cleanPath(filePath)

	// Opening a pipe waits for a writer forever
	if info, err := s.root.Stat(filePath); err == nil && isSpecial(info.Mode()) {
		return nil, time.Time{}, 0, &os.PathError{Op: "open", Path: filePath, Err: syscall.EINVAL}
	}
	f, err := s.root.Open(filePath)
	if err != nil {
		return nil, time.Time{}, 0, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, time.Time{}, 0, err
	}

	if info.IsDir() {
		f.Close()
		return nil, time.Time{}, 0, &os.PathError{Op: "open", Path: filePath, Err: syscall.EINVAL}
	}

	return f, info.ModTime(), info.Size(), nil
}

// detectFileMIME detects MIME for a file, reading header bytes if the
// extension map doesn't have a match.
func (s *LocalStorage) detectFileMIME(filePath, name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext != "" {
		if mime := DetectMIME(name, nil); mime != "application/octet-stream" {
			return mime
		}
	}

	// Extension unknown: read first 512 bytes for magic-byte detection
	if info, err := s.root.Stat(filePath); err != nil || !info.Mode().IsRegular() {
		return "application/octet-stream"
	}
	f, err := s.root.Open(filePath)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()

	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	if n == 0 {
		return "application/octet-stream"
	}

	return DetectMIME(name, buf[:n])
}

// WriteZip streams paths as a zip; forShare leaves out dot-named entries and links inside folders
func (s *LocalStorage) WriteZip(w io.Writer, paths []string, forShare bool) error {
	zw := zip.NewWriter(w)
	// No deferred Close: it writes the central directory, sealing a partial archive as valid

	for _, p := range paths {
		p = cleanPath(p)
		baseName := path.Base(p)
		if real, ok := s.FolderBehindLink(p); ok {
			p = cleanPath(real)
		}
		info, err := s.root.Stat(p)
		if err != nil {
			return err
		}

		if info.IsDir() {
			if err := s.zipDir(zw, p, baseName, forShare, nil); err != nil {
				return err
			}
		} else if isSpecial(info.Mode()) {
			return &os.PathError{Op: "zip", Path: p, Err: syscall.EINVAL}
		} else {
			if err := s.zipFile(zw, p, baseName, info); err != nil {
				return err
			}
		}
	}

	return zw.Close()
}

func (s *LocalStorage) zipFile(zw *zip.Writer, fsPath, archivePath string, info fs.FileInfo) error {
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	header.Name = archivePath
	header.Method = zip.Deflate
	if alreadyCompressed(fsPath) {
		header.Method = zip.Store
	}

	writer, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}

	f, err := s.root.Open(fsPath)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.Copy(writer, f)
	return err
}

// zipDir adds a folder; parents are the folders being zipped above it
func (s *LocalStorage) zipDir(zw *zip.Writer, fsPath, archivePath string, forShare bool, parents []fs.FileInfo) error {
	self, err := s.root.Stat(fsPath)
	if err != nil {
		return err
	}
	for _, p := range parents {
		// A link led back up; going in again never ends
		if os.SameFile(p, self) {
			return nil
		}
	}
	parents = append(parents, self)

	dir, err := s.root.Open(fsPath)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return err
	}

	if _, err := zw.Create(archivePath + "/"); err != nil {
		return err
	}

	for _, entry := range entries {
		if forShare && strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		childFs := path.Join(fsPath, entry.Name())
		childArchive := archivePath + "/" + entry.Name()

		isLink := s.isLink(childFs, entry.Type())
		// A share must not reach outside itself through a link
		if isLink && forShare {
			continue
		}
		info, err := entry.Info()
		if isLink {
			// Broken, or leads outside the root
			if info, err = s.root.Stat(childFs); err != nil {
				slog.Warn("zip: link skipped", "path", childFs, "error", err)
				continue
			}
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := s.zipDir(zw, childFs, childArchive, forShare, parents); err != nil {
				return err
			}
		} else if isSpecial(info.Mode()) {
			slog.Warn("zip: special file skipped", "path", childFs)
		} else {
			if err := s.zipFile(zw, childFs, childArchive, info); err != nil {
				return err
			}
		}
	}

	return nil
}

// isSpecial reports whether mode is a pipe, socket or device, which has no content to read
func isSpecial(mode fs.FileMode) bool {
	return mode&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice) != 0
}

// isLink reports whether p, with the given mode, is a symlink or a Windows junction
func (s *LocalStorage) isLink(p string, mode fs.FileMode) bool {
	if mode&fs.ModeIrregular != 0 {
		// Junctions read as irregular, but so do cloud placeholder files
		_, err := s.root.Readlink(p)
		return err == nil
	}
	return mode&fs.ModeSymlink != 0
}

// HasLink reports whether the way from base down to p passes through a link; base itself may be one
func (s *LocalStorage) HasLink(base, p string) (bool, error) {
	cur := cleanPath(base)
	for _, seg := range strings.Split(strings.TrimPrefix(cleanPath(p), cur+"/"), "/") {
		cur = path.Join(cur, seg)
		info, err := s.root.Lstat(cur)
		if err != nil {
			return false, err
		}
		if s.isLink(cur, info.Mode()) {
			return true, nil
		}
	}
	return false, nil
}

// FolderBehindLink returns the real path of a folder that p reaches through links. False if p has no link, or leads
// to a file or out of the root.
func (s *LocalStorage) FolderBehindLink(p string) (string, bool) {
	p = cleanPath(p)
	if linked, err := s.HasLink(".", p); err != nil || !linked {
		return "", false
	}
	real, err := ResolveInside(s.realPath, filepath.Join(s.realPath, filepath.FromSlash(p)))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(s.realPath, real)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if info, err := s.root.Stat(rel); err != nil || !info.IsDir() {
		return "", false
	}
	return path.Join("/", rel), true
}

// cleanPath normalizes a request path for use with os.Root.
func cleanPath(p string) string {
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return "."
	}
	return path.Clean(p)
}
