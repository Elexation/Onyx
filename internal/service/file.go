package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
)

// ConflictInfo describes an existing entry that collides with an incoming upload.
type ConflictInfo struct {
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
}

// ShareRewriter is the share-service surface FileService needs for cascade
// hooks on rename, move, and permanent delete. Wired post-construction via
// SetShares to break the circular init order with ShareService.
type ShareRewriter interface {
	DeleteForPath(p string, isDir bool) (int64, error)
	RewritePath(oldPath, newPath string, isDir bool) (int64, error)
}

type FileService struct {
	storage  *storage.LocalStorage
	trash    *TrashService
	versions *VersionService
	settings *SettingsService
	indexer  *Indexer
	shares   ShareRewriter
	events   EventRecorder
	// Per-destination finalize locks. Finalize runs concurrently (one tus
	// request goroutine per file) and the Exists→resolve-conflict→WriteFile
	// sequence is non-atomic, so two finalizes of the SAME destination could
	// both pass the exists check (or pick the same keepBoth name) and clobber
	// each other. Keying the lock by destination keeps distinct paths (the
	// common folder-upload case) fully parallel.
	finalizeMu    sync.Mutex
	finalizeLocks map[string]*finalizeLock
}

type finalizeLock struct {
	mu   sync.Mutex
	refs int
}

// ErrUploadConflict is returned by CompleteUpload when the destination already
// exists and the client supplied no conflict strategy. Exposed so the upload
// handler can map it to a sanitized client-facing error.
var ErrUploadConflict = errors.New("file already exists")

// ErrUploadIsDir: a "replace" upload targets an existing directory.
var ErrUploadIsDir = errors.New("destination is a directory")

// ErrUploadBlockedByFile: a parent segment of the destination is a file.
var ErrUploadBlockedByFile = errors.New("a file blocks the upload path")

// ErrUploadInUse: another program has the file being replaced open.
var ErrUploadInUse = errors.New("destination file is in use")

// ErrUploadInvalidTarget: traversal-shaped targetDir upload metadata.
var ErrUploadInvalidTarget = errors.New("invalid target directory")

// ErrUploadInvalidPath: empty or traversal-shaped upload path metadata.
var ErrUploadInvalidPath = errors.New("invalid upload path")

// ErrDirBlockedByFile: a MakeDir target name is taken by a file.
var ErrDirBlockedByFile = errors.New("a file occupies the folder name")

var ErrInvalidDirPath = errors.New("invalid folder name")

// InvalidRenameError is a rename the client asked for wrongly; its text is safe to show
type InvalidRenameError struct{ Reason string }

func (e *InvalidRenameError) Error() string { return e.Reason }

// lockFinalize acquires the finalize lock for dest, creating it on first use.
// Case is folded, since a case-insensitive disk treats A.txt and a.txt as one file.
func (s *FileService) lockFinalize(dest string) *finalizeLock {
	dest = strings.ToLower(dest)
	s.finalizeMu.Lock()
	l := s.finalizeLocks[dest]
	if l == nil {
		l = &finalizeLock{}
		s.finalizeLocks[dest] = l
	}
	l.refs++
	s.finalizeMu.Unlock()
	l.mu.Lock()
	return l
}

func (s *FileService) unlockFinalize(dest string, l *finalizeLock) {
	l.mu.Unlock()
	s.finalizeMu.Lock()
	l.refs--
	if l.refs == 0 {
		delete(s.finalizeLocks, strings.ToLower(dest))
	}
	s.finalizeMu.Unlock()
}

// LockPath takes the same finalize lock CompleteUpload holds for p. Returns the unlock.
func (s *FileService) LockPath(p string) func() {
	key := strings.TrimPrefix(canonPath(p), "/")
	l := s.lockFinalize(key)
	return func() { s.unlockFinalize(key, l) }
}

func NewFileService(storage *storage.LocalStorage) *FileService {
	s := &FileService{storage: storage, finalizeLocks: make(map[string]*finalizeLock)}
	storage.SetPathLocker(s.LockPath)
	return s
}

func (s *FileService) SetTrash(trash *TrashService, settings *SettingsService) {
	s.trash = trash
	s.settings = settings
}

// DiskUsage reports used and total bytes for the filesystem hosting the
// data directory.
func (s *FileService) DiskUsage() (used, total uint64, err error) {
	return s.storage.DiskUsage()
}

func (s *FileService) SetVersioning(versions *VersionService) {
	s.versions = versions
}

func (s *FileService) SetIndexer(indexer *Indexer) {
	s.indexer = indexer
}

func (s *FileService) SetEvents(r EventRecorder) {
	s.events = r
}

// SetShares wires the share rewriter in after construction so cascade
// cleanup/rewrite happens on rename, move, and permanent delete.
func (s *FileService) SetShares(c ShareRewriter) {
	s.shares = c
}

// cascadeShareDelete drops shares pointing at p. Best-effort: failures
// are logged but do not propagate (the underlying delete already succeeded).
func (s *FileService) cascadeShareDelete(p string, isDir bool) {
	if s.shares == nil {
		return
	}
	if _, err := s.shares.DeleteForPath(p, isDir); err != nil {
		slog.Warn("file: cascade share delete failed", "path", p, "isDir", isDir, "error", err)
	}
}

// cascadeVersionDelete drops a permanently deleted path's versions so a restore can't revive it. Best-effort.
func (s *FileService) cascadeVersionDelete(p string, isDir bool, cutoff int64) {
	if s.versions == nil {
		return
	}
	var err error
	if isDir {
		err = s.versions.DeleteDirVersionsBefore(p, cutoff)
	} else {
		err = s.versions.DeleteVersionsBefore(p, cutoff)
	}
	if err != nil {
		slog.Warn("file: cascade version delete failed", "path", p, "isDir", isDir, "error", err)
	}
}

// cascadeShareRewrite updates shares from oldPath to newPath on rename/move.
// Best-effort: failures are logged but do not propagate (the underlying
// rename already succeeded; a stale share row is preferable to a transaction
// rollback that would leave the FS state ahead of the DB).
func (s *FileService) cascadeShareRewrite(oldPath, newPath string, isDir bool) {
	if s.shares == nil {
		return
	}
	if _, err := s.shares.RewritePath(oldPath, newPath, isDir); err != nil {
		slog.Warn("file: cascade share rewrite failed", "old", oldPath, "new", newPath, "isDir", isDir, "error", err)
	}
}

// ListDirectory returns the contents of a directory, optionally filtering
// hidden files and sorting directories first then by name.
func (s *FileService) ListDirectory(dirPath string, showHidden bool) ([]domain.FileInfo, error) {
	items, err := s.storage.ListDir(dirPath)
	if err != nil {
		return nil, err
	}

	if !showHidden {
		filtered := items[:0]
		for _, item := range items {
			if !strings.HasPrefix(item.Name, ".") {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})

	return items, nil
}

// ListDirectoriesOnly returns only directories, skipping files and MIME detection.
func (s *FileService) ListDirectoriesOnly(dirPath string, showHidden bool) ([]domain.FileInfo, error) {
	items, err := s.storage.ListDirs(dirPath)
	if err != nil {
		return nil, err
	}

	if !showHidden {
		filtered := items[:0]
		for _, item := range items {
			if !strings.HasPrefix(item.Name, ".") {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	sort.Slice(items, func(i, j int) bool {
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})

	return items, nil
}

// GetFileInfo returns metadata for a single path.
func (s *FileService) GetFileInfo(filePath string) (*domain.FileInfo, error) {
	return s.storage.Stat(filePath)
}

// LongPath expands Windows 8.3 short names in filePath; unchanged elsewhere
func (s *FileService) LongPath(filePath string) (string, error) {
	return s.storage.LongPath(filePath)
}

// HasLink reports whether the way from base down to filePath passes through a link
func (s *FileService) HasLink(base, filePath string) (bool, error) {
	return s.storage.HasLink(base, filePath)
}

// FolderBehindLink returns the real path of a folder that p reaches through links. False if there is none.
func (s *FileService) FolderBehindLink(p string) (string, bool) {
	return s.storage.FolderBehindLink(p)
}

// realFolder swaps a linked folder for the real one, so versions and shares are kept under one path
func (s *FileService) realFolder(p string) string {
	if real, ok := s.storage.FolderBehindLink(p); ok {
		return real
	}
	return p
}

// realEntry resolves links in p's parent folder only, so an operation on a link still acts on the link
func (s *FileService) realEntry(p string) string {
	c := canonPath(p)
	for dir := path.Dir(c); dir != "/"; dir = path.Dir(dir) {
		if real, ok := s.storage.FolderBehindLink(dir); ok {
			return path.Join(real, strings.TrimPrefix(c, dir))
		}
		// Upload may still have to create folder. Its parents can be links.
		if exists, err := s.storage.Exists(dir); err != nil || exists {
			break
		}
	}
	return p
}

// RealPath resolves every link to a folder in p, so a link to a folder becomes that folder
func (s *FileService) RealPath(p string) string {
	if real, ok := s.storage.FolderBehindLink(p); ok {
		return real
	}
	return s.realEntry(p)
}

func (s *FileService) realEntries(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = s.realEntry(p)
	}
	return out
}

// realDestination is realFolder, unless destination is itself moved or copied: into itself must stay an error
func (s *FileService) realDestination(paths []string, destination string) string {
	for _, p := range paths {
		if canonPath(p) == canonPath(destination) {
			return destination
		}
	}
	return s.realFolder(destination)
}

// OpenFile returns a reader, mod time, and size for serving a file.
func (s *FileService) OpenFile(filePath string) (io.ReadSeekCloser, time.Time, int64, error) {
	return s.storage.Open(filePath)
}

// WriteZip streams a zip archive of the given paths to w.
// MaxZipBytes caps the total bytes streamed by any single WriteZip response.
// Without a cap, a single request like paths=["/large/dir"] streams the entire
// subtree, draining bandwidth and disk I/O indefinitely. Applied to both
// admin and public-share zip endpoints.
const MaxZipBytes int64 = 50 << 30 // 50 GB

// ErrZipSizeExceeded is returned by WriteZip when MaxZipBytes is reached
// mid-stream. The response is necessarily already partially written; handlers
// should suppress generic error logging for this case (the service warns).
var ErrZipSizeExceeded = errors.New("zip size cap exceeded")

type maxBytesWriter struct {
	w   io.Writer
	n   int64
	max int64
}

func (cw *maxBytesWriter) Write(p []byte) (int, error) {
	if cw.n+int64(len(p)) > cw.max {
		return 0, ErrZipSizeExceeded
	}
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

func (s *FileService) WriteZip(w io.Writer, paths []string, forShare bool) error {
	cw := &maxBytesWriter{w: w, max: MaxZipBytes}
	err := s.storage.WriteZip(cw, paths, forShare)
	if errors.Is(err, ErrZipSizeExceeded) {
		slog.Warn("zip aborted: size cap exceeded", "max_bytes", MaxZipBytes, "written", cw.n)
		return ErrZipSizeExceeded
	}
	return err
}

// MakeDir creates a directory. The parent must exist and the target must not.
func (s *FileService) MakeDir(dirPath string) error {
	if dirPath == "" || dirPath == "/" {
		return ErrInvalidDirPath
	}
	// Same name rules as Rename, so "../x" can't escape the intended parent
	for _, seg := range strings.Split(strings.Trim(dirPath, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, `\`) {
			return ErrInvalidDirPath
		}
	}
	if err := s.storage.MakeDir(dirPath); err != nil {
		if errors.Is(err, storage.ErrFileAtPath) {
			return ErrDirBlockedByFile
		}
		return err
	}
	full := canonPath(dirPath)
	if s.indexer != nil {
		s.indexer.NotifyCreated(full, true, 0, time.Now().Unix())
	}
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       full,
		ParentPath: parentOf(full),
		Kind:       "create",
	})
	return nil
}

// Rename changes the name of a file or directory.
// newName must be a bare name with no path separators.
func (s *FileService) Rename(filePath, newName string) error {
	if newName == "" {
		return &InvalidRenameError{"new name must not be empty"}
	}
	if strings.ContainsAny(newName, "/\\") {
		return &InvalidRenameError{"new name must not contain path separators"}
	}
	if newName == "." || newName == ".." {
		return &InvalidRenameError{"new name must not be . or .."}
	}

	// Bookkeeping must key on the path storage actually renames
	filePath = canonPath(s.realEntry(filePath))
	if filePath == "/" {
		return &InvalidRenameError{"cannot rename the root folder"}
	}

	// Check source exists. A link the root can't follow can still be renamed.
	info, err := s.storage.Stat(filePath)
	if err != nil {
		info, err = s.storage.Lstat(filePath)
	}
	if err != nil {
		return err
	}

	targetPath := path.Join(path.Dir(filePath), newName)
	// Hold the target's finalize lock from the check through the rename, so an upload can't land between
	if err := func() error {
		defer s.LockPath(targetPath)()
		// Lstat: a dangling symlink at the target still occupies the name
		if _, err := s.storage.Lstat(targetPath); err == nil {
			// Allow case-only renames (same file on case-insensitive FS)
			if !s.storage.SameEntry(filePath, targetPath) {
				return &ConflictError{Path: targetPath}
			}
		}
		if err := s.storage.Rename(filePath, newName); err != nil {
			return err
		}
		s.renameVersions(filePath, targetPath, info.IsDir)
		return nil
	}(); err != nil {
		return err
	}

	if s.indexer != nil {
		s.indexer.NotifyRenamed(ensureSlashPrefix(filePath), ensureSlashPrefix(targetPath), info.IsDir)
	}
	s.cascadeShareRewrite(ensureSlashPrefix(filePath), ensureSlashPrefix(targetPath), info.IsDir)
	newFull := ensureSlashPrefix(targetPath)
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       newFull,
		ParentPath: parentOf(newFull),
		OldPath:    ensureSlashPrefix(filePath),
		Kind:       "rename",
	})
	return nil
}

// Move relocates paths into a destination directory.
func (s *FileService) Move(paths []string, destination string) ([]storage.OpResult, error) {
	destination = s.realDestination(paths, destination)
	paths = s.realEntries(paths)
	// Validate destination is a directory
	info, err := s.storage.Stat(destination)
	if err != nil {
		return nil, err
	}
	if !info.IsDir {
		return nil, &os.PathError{Op: "open", Path: destination, Err: syscall.ENOTDIR}
	}

	// Pre-stat each path so we can update version/index/share records after
	// a successful rename (source is gone by then).
	isDir := make(map[string]bool, len(paths))
	if s.versions != nil || s.indexer != nil || s.shares != nil {
		for _, p := range paths {
			if pi, err := s.storage.Stat(p); err == nil {
				isDir[p] = pi.IsDir
			}
		}
	}

	results := make([]storage.OpResult, len(paths))
	for i := range paths {
		// One at a time, so a long copy doesn't leave earlier items' versions and shares on their old paths
		results[i] = s.storage.Move(paths[i:i+1], destination)[0]
		if !results[i].Success {
			continue
		}
		oldPath := canonPath(paths[i])
		newPath := path.Join(canonPath(destination), path.Base(oldPath))
		if s.indexer != nil {
			s.indexer.NotifyMoved(oldPath, newPath, isDir[paths[i]])
		}
		s.renameVersions(oldPath, newPath, isDir[paths[i]])
		s.cascadeShareRewrite(oldPath, newPath, isDir[paths[i]])
		recordIf(s.events, "file.changed", FileChangedPayload{
			Path:       newPath,
			ParentPath: parentOf(newPath),
			OldPath:    oldPath,
			Kind:       "move",
		})
	}

	return results, nil
}

// renameVersions keeps a renamed or moved item's versions with it
func (s *FileService) renameVersions(oldPath, newPath string, isDir bool) {
	if s.versions == nil {
		return
	}
	rename := s.versions.RenameFileVersions
	if isDir {
		rename = s.versions.RenameDirVersions
	}
	if err := rename(oldPath, newPath); err != nil {
		slog.Warn("keep versions with renamed item", "from", oldPath, "to", newPath, "error", err)
	}
}

func ensureSlashPrefix(p string) string {
	if strings.HasPrefix(p, "/") {
		return p
	}
	return "/" + p
}

// canonPath returns p the way storage resolves it, rooted at "/".
func canonPath(p string) string {
	c := path.Clean(strings.TrimLeft(p, "/"))
	if c == "." {
		return "/"
	}
	return "/" + c
}

// Copy duplicates paths into a destination directory.
func (s *FileService) Copy(ctx context.Context, paths []string, destination string) ([]storage.OpResult, error) {
	destination = s.realDestination(paths, destination)
	info, err := s.storage.Stat(destination)
	if err != nil {
		return nil, err
	}
	if !info.IsDir {
		return nil, &os.PathError{Op: "open", Path: destination, Err: syscall.ENOTDIR}
	}

	results := s.storage.Copy(ctx, paths, destination)
	for _, r := range results {
		if !r.Success {
			continue
		}
		// r.Path is the copy's actual (possibly uniquified) destination
		newPath := r.Path
		if s.indexer != nil {
			s.indexer.NotifyAdded(newPath)
		}
		recordIf(s.events, "file.changed", FileChangedPayload{
			Path:       newPath,
			ParentPath: parentOf(newPath),
			Kind:       "create",
		})
	}
	return results, nil
}

// TrashEnabled reports whether Delete would trash; a settings error counts as enabled, like Delete
func (s *FileService) TrashEnabled() bool {
	if s.trash == nil || s.settings == nil {
		return false
	}
	enabled, err := s.settings.Get(domain.SettingTrashEnabled)
	return err != nil || domain.GetBool(enabled)
}

// ErrTrashDisabled: DeleteToTrash was asked to delete while trash is off
var ErrTrashDisabled = errors.New("trash is disabled")

// Delete removes files and directories. When trash is enabled and permanent
// is false, files are moved to the trash directory instead of being deleted.
func (s *FileService) Delete(paths []string, permanent bool) []storage.OpResult {
	results, _ := s.delete(paths, permanent, false)
	return results
}

// DeleteToTrash moves paths to trash and never falls back to deleting them. ErrTrashDisabled if trash is off.
func (s *FileService) DeleteToTrash(paths []string) ([]storage.OpResult, error) {
	return s.delete(paths, false, true)
}

func (s *FileService) delete(paths []string, permanent, trashOnly bool) ([]storage.OpResult, error) {
	paths = s.realEntries(paths)
	var results []storage.OpResult
	wentToTrash := false
	if !permanent && s.trash != nil && s.settings != nil {
		enabled, err := s.settings.Get(domain.SettingTrashEnabled)
		if err != nil || domain.GetBool(enabled) {
			if err != nil {
				slog.Warn("trash setting read failed, defaulting to trash enabled", "error", err)
			}
			trashResults := s.trash.MoveToTrash(paths)
			results = make([]storage.OpResult, len(trashResults))
			for i, tr := range trashResults {
				results[i] = storage.OpResult{
					Path:    tr.Path,
					Success: tr.Success,
					Error:   tr.Error,
				}
			}
			wentToTrash = true
		}
	}
	if trashOnly && !wentToTrash {
		return nil, ErrTrashDisabled
	}
	// Pre-stat for the share and version cascades: only needed when bypassing trash, since
	// MoveToTrash already cascades. Source is gone by the time we cascade,
	// so isDir must be captured before the storage delete.
	var preStatIsDir map[string]bool
	if !wentToTrash && (s.shares != nil || s.versions != nil) {
		preStatIsDir = make(map[string]bool, len(paths))
		for _, p := range paths {
			if pi, err := s.storage.Stat(p); err == nil {
				preStatIsDir[p] = pi.IsDir
			}
		}
	}
	// Versions made after this belong to whatever is created at the path next
	cutoff := time.Now().Unix()
	if results == nil {
		results = s.storage.Delete(paths)
	}
	var deleted []string
	for i, r := range results {
		if !r.Success {
			continue
		}
		full := canonPath(paths[i])
		deleted = append(deleted, full)
		if !wentToTrash {
			s.cascadeShareDelete(full, preStatIsDir[paths[i]])
			s.cascadeVersionDelete(full, preStatIsDir[paths[i]], cutoff)
		}
	}
	if s.indexer != nil && len(deleted) > 0 {
		s.indexer.NotifyDeleted(deleted)
	}
	// MoveToTrash already emitted file.changed for trashed paths
	if !wentToTrash {
		for _, p := range deleted {
			recordIf(s.events, "file.changed", FileChangedPayload{
				Path:       p,
				ParentPath: parentOf(p),
				Kind:       "delete",
			})
		}
	}
	return results, nil
}

// CheckConflicts returns metadata for the subset of paths that already exist in targetDir.
func (s *FileService) CheckConflicts(targetDir string, relativePaths []string) ([]ConflictInfo, error) {
	conflicts := make([]ConflictInfo, 0)
	for _, rp := range relativePaths {
		fpClean := filepath.Clean(filepath.FromSlash(strings.TrimLeft(rp, "/")))
		sep := string(filepath.Separator)
		if fpClean == "" || fpClean == "." || fpClean == ".." || strings.HasPrefix(fpClean, ".."+sep) {
			return nil, ErrUploadInvalidPath
		}
		clean := filepath.ToSlash(fpClean)
		fullPath := path.Join(targetDir, clean)
		info, err := s.storage.Lstat(fullPath)
		if err != nil {
			// Nothing can exist beneath a file, so a blocked path is not a conflict.
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrNotADirectory) {
				continue
			}
			return nil, err
		}
		conflicts = append(conflicts, ConflictInfo{
			Path:    rp,
			IsDir:   info.IsDir,
			Size:    info.Size,
			ModTime: info.ModTime,
		})
	}
	return conflicts, nil
}

// CleanUploadPaths lexically validates and canonicalizes upload metadata.
// Traversal rejection here is defense-in-depth ahead of os.Root containment;
// shared with the tus create callback so traversal-shaped metadata is
// refused before any bytes transfer.
func CleanUploadPaths(targetDir, relativePath string) (cleanTarget, cleanRel string, err error) {
	// Trim both separators: on Windows a leading "\" would re-root filepath.Join
	leading := "/" + string(filepath.Separator)
	fpTarget := filepath.Clean(strings.TrimLeft(filepath.FromSlash(targetDir), leading))
	sep := string(filepath.Separator)
	if fpTarget == ".." || strings.HasPrefix(fpTarget, ".."+sep) {
		return "", "", ErrUploadInvalidTarget
	}
	cleanTarget = filepath.ToSlash(fpTarget)
	if uploadPathTooLarge(cleanTarget) {
		return "", "", ErrUploadInvalidTarget
	}
	fpRel := filepath.Clean(strings.TrimLeft(filepath.FromSlash(relativePath), leading))
	if fpRel == "" || fpRel == "." || fpRel == ".." || strings.HasPrefix(fpRel, ".."+sep) {
		return "", "", ErrUploadInvalidPath
	}
	cleanRel = filepath.ToSlash(fpRel)
	if uploadPathTooLarge(cleanRel) {
		return "", "", ErrUploadInvalidPath
	}
	return cleanTarget, cleanRel, nil
}

// Upload path bounds. mkdirAll issues one syscall per segment and os.Root
// resolves handle-relative, so no PATH_MAX stops a deep relativePath; without
// these, one create request mints hundreds of thousands of directories (the
// metadata header is bounded only by the 1 MiB default MaxHeaderBytes).
const (
	maxUploadPathLen    = 4096
	maxUploadPathDepth  = 64
	maxUploadSegmentLen = 255
)

func uploadPathTooLarge(p string) bool {
	if len(p) > maxUploadPathLen {
		return true
	}
	segments := strings.Split(p, "/")
	if len(segments) > maxUploadPathDepth {
		return true
	}
	for _, seg := range segments {
		if len(seg) > maxUploadSegmentLen {
			return true
		}
	}
	return false
}

// CompleteUpload moves an uploaded file into the data root. srcPath is the
// byte-complete upload outside the root (the tus store); it is adopted by
// hardlink+rename when the filesystems allow, streamed through an atomic
// copy otherwise. conflictStrategy: "replace" overwrites, "keepBoth" auto-renames.
// relativePath is the path relative to targetDir (supports nested dirs for folder uploads).
func (s *FileService) CompleteUpload(targetDir, relativePath, conflictStrategy, srcPath string) (string, error) {
	cleanTarget, cleanRel, err := CleanUploadPaths(targetDir, relativePath)
	if err != nil {
		return "", err
	}

	// Versions and shares are kept under the real path
	destPath := strings.TrimPrefix(s.realEntry("/"+path.Join(cleanTarget, cleanRel)), "/")

	// Serialize same-destination finalizes for the whole check→resolve→write
	// window. Lock key is the original destPath (evaluated now, before any
	// keepBoth rename), so the defer releases the right entry.
	l := s.lockFinalize(destPath)
	defer s.unlockFinalize(destPath, l)

	replaced := false
	var exists, destIsDir bool
	if info, err := s.storage.Lstat(destPath); err == nil {
		exists = true
		destIsDir = info.IsDir
	} else if errors.Is(err, storage.ErrNotADirectory) {
		// A file blocks a parent segment. Classify it here or the write below,
		// which raises the same sentinel, is never reached.
		return "", fmt.Errorf("%w (%v)", ErrUploadBlockedByFile, err)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check existing: %w", err)
	}

	if exists {
		switch conflictStrategy {
		case "replace":
			if destIsDir {
				return "", ErrUploadIsDir
			}
			// Version the current file before overwriting. A hard failure
			// here aborts the upload so we don't silently destroy the prior
			// content (e.g. disk full). CreateVersion returns nil for legit
			// skip cases (disabled, missing, oversized).
			if s.versions != nil {
				snapshot, err := s.versions.Snapshot("/" + destPath)
				if err != nil {
					return "", fmt.Errorf("create version before replace: %w", err)
				}
				defer func() { s.versions.SettleSnapshot(snapshot, 0, replaced) }()
			}
		case "keepBoth":
			// The resolved unique name is a different lock key than destPath,
			// so a concurrent upload targeting that exact name could clobber
			// it. Lock the resolved name too and re-check before claiming it.
			for {
				unique, err := s.storage.UniqueName(destPath)
				if err != nil {
					if errors.Is(err, storage.ErrNotADirectory) {
						return "", fmt.Errorf("%w (%v)", ErrUploadBlockedByFile, err)
					}
					return "", fmt.Errorf("unique name: %w", err)
				}
				// destPath freed up and is already locked; locking it again would deadlock
				if unique == destPath {
					break
				}
				lu := s.lockFinalize(unique)
				taken, err := s.storage.Exists(unique)
				if err != nil {
					s.unlockFinalize(unique, lu)
					if errors.Is(err, storage.ErrNotADirectory) {
						return "", fmt.Errorf("%w (%v)", ErrUploadBlockedByFile, err)
					}
					return "", fmt.Errorf("check existing: %w", err)
				}
				if taken {
					s.unlockFinalize(unique, lu)
					continue
				}
				defer s.unlockFinalize(unique, lu)
				destPath = unique
				break
			}
		default:
			return "", ErrUploadConflict
		}
	}

	if err := s.storage.AdoptFile(srcPath, destPath); err != nil {
		if errors.Is(err, storage.ErrNotADirectory) {
			return "", fmt.Errorf("%w (%v)", ErrUploadBlockedByFile, err)
		}
		if storage.IsInUse(err) {
			return "", fmt.Errorf("%w (%v)", ErrUploadInUse, err)
		}
		return "", fmt.Errorf("write upload: %w", err)
	}
	replaced = true

	finalPath := "/" + destPath
	if s.indexer != nil {
		if info, err := s.storage.Stat(finalPath); err == nil {
			s.indexer.NotifyCreated(finalPath, false, info.Size, info.ModTime)
		}
	}
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       finalPath,
		ParentPath: parentOf(finalPath),
		Kind:       "create",
	})
	return finalPath, nil
}

// ConflictError indicates a name collision.
type ConflictError struct {
	Path string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("a file or directory already exists at %s", e.Path)
}
