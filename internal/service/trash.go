package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
)

type TrashRepo interface {
	Insert(item *domain.TrashItem) error
	GetByID(id string) (*domain.TrashItem, error)
	List() ([]domain.TrashItem, error)
	Delete(id string) error
	DeleteRestored(item *domain.TrashItem, newPath string) error
	DeleteAll() ([]domain.TrashItem, error)
	Count() (int, error)
	TotalSize() (int64, error)
	ListExpiredBefore(unixTime int64) ([]domain.TrashItem, error)
	ListOldestFirst() ([]domain.TrashItem, error)
}

// ShareCleaner is the minimal share-service surface trash/file cascade
// hooks need. Wired post-construction via SetShares to avoid a circular
// init dependency (ShareService is built after TrashService and FileService).
type ShareCleaner interface {
	DeleteForPath(p string, isDir bool) (int64, error)
}

type TrashService struct {
	repo        TrashRepo
	settings    *SettingsService
	dataDir     string
	realDataDir string
	trashDir    string
	versions    *VersionService
	indexer     *Indexer
	shares      ShareCleaner
	events      EventRecorder
	lockPath    func(p string) (unlock func())
}

// SetPathLocker shares FileService's finalize lock so restores and uploads to one path serialize
func (s *TrashService) SetPathLocker(lock func(p string) (unlock func())) {
	s.lockPath = lock
}

func NewTrashService(repo TrashRepo, settings *SettingsService, dataDir, trashDir string) (*TrashService, error) {
	if err := os.MkdirAll(trashDir, 0755); err != nil {
		return nil, fmt.Errorf("create trash directory: %w", err)
	}
	realDataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	return &TrashService{
		repo:        repo,
		settings:    settings,
		dataDir:     dataDir,
		realDataDir: realDataDir,
		trashDir:    trashDir,
	}, nil
}

// SetVersioning wires the version service in after construction to avoid a
// circular init dependency with VersionService (constructed after trash).
func (s *TrashService) SetVersioning(v *VersionService) {
	s.versions = v
}

func (s *TrashService) SetIndexer(idx *Indexer) {
	s.indexer = idx
}

func (s *TrashService) SetEvents(r EventRecorder) {
	s.events = r
}

// SetShares wires the share cleaner in after construction. Used so that
// trashing a file cascades to remove any share pointing at it.
func (s *TrashService) SetShares(c ShareCleaner) {
	s.shares = c
}

// cascadeShareDelete drops shares for the given path. Logs failures but
// never propagates: share cascade is best-effort cleanup, not a barrier
// to the underlying trash/delete operation. Nil-safe when shares unwired.
func (s *TrashService) cascadeShareDelete(p string, isDir bool) {
	if s.shares == nil {
		return
	}
	if _, err := s.shares.DeleteForPath(p, isDir); err != nil {
		slog.Warn("trash: cascade share delete failed", "path", p, "isDir", isDir, "error", err)
	}
}

// trashBlobName swaps out "\" and fits NAME_MAX with the id prefix; OriginalPath keeps the name
func trashBlobName(id, base string) string {
	base = strings.ReplaceAll(base, `\`, "_")
	maxBase := 255 - len(id) - 1
	for len(base) > maxBase {
		_, size := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-size]
	}
	return id + "-" + base
}

// resolveDataSubpath performs a lexical safety check on a data-relative path
// and returns the absolute filesystem path. Rejects empty/root and any path
// that resolves to "." or contains ".." components.
func (s *TrashService) resolveDataSubpath(relPath string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimLeft(relPath, "/")))
	sep := string(filepath.Separator)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+sep) {
		return "", fmt.Errorf("invalid path")
	}
	return filepath.Join(s.dataDir, clean), nil
}

// verifyInsideDataDir resolves symlinks on absPath and returns the resolved
// path if it lies within the data directory root and crosses no junction.
// Requires absPath to exist.
func (s *TrashService) verifyInsideDataDir(absPath string) (string, error) {
	return storage.ResolveInside(s.realDataDir, absPath)
}

// lock takes the finalize lock for p. No-op if no locker is set.
func (s *TrashService) lock(p string) (unlock func()) {
	if s.lockPath == nil {
		return func() {}
	}
	return s.lockPath(p)
}

func (s *TrashService) MoveToTrash(paths []string) []MoveToTrashResult {
	results := make([]MoveToTrashResult, len(paths))
	for i, p := range paths {
		results[i] = s.trashLocked(p)
	}
	return results
}

func (s *TrashService) trashLocked(p string) MoveToTrashResult {
	defer s.lock(canonPath(p))()
	item, res := s.moveOne(p)
	if res.Success {
		s.announceTrashed(item)
	}
	return res
}

type MoveToTrashResult struct {
	Path    string `json:"path"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// RestoreConflict describes a trashed item whose original path is currently
// occupied. Returned by CheckRestoreConflicts to drive the UI prompt.
// IsDir describes the restoring item; ExistingIsDir the occupant it collides
// with. They differ when a file and a folder share a name.
type RestoreConflict struct {
	ID            string              `json:"id"`
	Path          string              `json:"path"`
	IsDir         bool                `json:"isDir"`
	ExistingIsDir bool                `json:"existingIsDir"`
	Existing      RestoreConflictMeta `json:"existing"`
	Restoring     RestoreConflictMeta `json:"restoring"`
}

type RestoreConflictMeta struct {
	Size    int64 `json:"size"`
	ModTime int64 `json:"modTime"`
}

// moveOne moves filePath to trash and records it, leaving shares and events to announceTrashed. The caller holds
// filePath's lock.
func (s *TrashService) moveOne(filePath string) (*domain.TrashItem, MoveToTrashResult) {
	fail := func(msg string) (*domain.TrashItem, MoveToTrashResult) {
		return nil, MoveToTrashResult{Path: filePath, Error: msg}
	}
	srcAbs, err := s.resolveDataSubpath(filePath)
	if err != nil {
		return fail(err.Error())
	}
	// Contain the parent, not the target: a symlink is trashed as the link itself
	resolvedParent, err := s.verifyInsideDataDir(filepath.Dir(srcAbs))
	if err != nil {
		return fail("invalid path")
	}
	resolvedSrc := filepath.Join(resolvedParent, filepath.Base(srcAbs))
	info, err := os.Lstat(resolvedSrc)
	if err != nil {
		if os.IsNotExist(err) {
			return fail("not found")
		}
		slog.Warn("trash: stat failed", "path", filePath, "error", err)
		return fail("cannot access file")
	}

	var size int64
	if info.IsDir() {
		size = dirSize(resolvedSrc)
	} else {
		size = info.Size()
	}

	id, err := generateID()
	if err != nil {
		slog.Warn("trash: generate id failed", "error", err)
		return fail("move to trash failed")
	}

	// Record the path that was actually moved, not the raw request string
	originalPath := canonPath(filePath)
	trashName := trashBlobName(id, path.Base(originalPath))
	dstAbs := filepath.Join(s.trashDir, trashName)

	item := &domain.TrashItem{
		ID:           id,
		OriginalPath: originalPath,
		TrashPath:    trashName,
		DeletedAt:    time.Now().Unix(),
		Size:         size,
		IsDir:        info.IsDir(),
	}
	// Recorded before the move, or a crash in between hides the item from both places
	if err := s.repo.Insert(item); err != nil {
		slog.Warn("trash: record insert failed", "path", filePath, "error", err)
		return fail("record trash item failed")
	}
	dropRecord := func() {
		if err := s.repo.Delete(id); err != nil {
			slog.Warn("trash: record of an item that never moved stayed", "id", id, "error", err)
		}
	}

	copied := false
	if err := os.Rename(resolvedSrc, dstAbs); err != nil {
		// A copy is recorded once whole, since the original stays until then
		dropRecord()
		if !storage.IsCrossDevice(err) {
			slog.Warn("trash: move failed", "path", filePath, "error", err)
			if storage.IsInUse(err) {
				return fail("file is in use, try again")
			}
			return fail("move to trash failed")
		}
		// Cross-device: copy, record, then delete original
		if err := copyItem(resolvedSrc, dstAbs); err != nil {
			os.RemoveAll(dstAbs)
			slog.Warn("trash: cross-device copy failed", "path", filePath, "error", err)
			return fail("copy to trash failed")
		}
		storage.SyncDir(s.trashDir)
		if err := s.repo.Insert(item); err != nil {
			os.RemoveAll(dstAbs)
			slog.Warn("trash: record insert failed", "path", filePath, "error", err)
			return fail("record trash item failed")
		}
		copied = true
	}

	if copied {
		if err := os.RemoveAll(resolvedSrc); err != nil {
			slog.Warn("trash: remove original failed", "path", filePath, "blob", trashName, "error", err)
			return nil, s.keepPartialTrash(item)
		}
	}
	if s.versions != nil {
		if err := s.versions.MarkTrashed(item.OriginalPath, item.IsDir, item.ID); err != nil {
			slog.Warn("trash: mark versions failed", "path", filePath, "error", err)
		}
	}
	return item, MoveToTrashResult{Path: filePath, Success: true}
}

// keepPartialTrash handles an original that could not be fully removed after its copy to trash. A folder may have
// lost files by now, so its trash record stays; a file is still whole, so its copy goes.
func (s *TrashService) keepPartialTrash(item *domain.TrashItem) MoveToTrashResult {
	res := MoveToTrashResult{Path: item.OriginalPath, Error: "remove original after copy failed"}
	if !item.IsDir {
		if err := s.repo.Delete(item.ID); err == nil {
			os.RemoveAll(filepath.Join(s.trashDir, item.TrashPath))
			return res
		}
	}
	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "add", ID: item.ID})
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       item.OriginalPath,
		ParentPath: parentOf(item.OriginalPath),
		Kind:       "update",
	})
	res.Error = "copied to trash, but some of the original could not be removed"
	return res
}

// announceTrashed drops the shares of a trashed item and tells open pages. Restore does NOT re-create shares; the
// user must re-share at the new location.
func (s *TrashService) announceTrashed(item *domain.TrashItem) {
	s.cascadeShareDelete(item.OriginalPath, item.IsDir)

	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "add", ID: item.ID})
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       item.OriginalPath,
		ParentPath: parentOf(item.OriginalPath),
		Kind:       "delete",
	})
}

// undoMove puts an item just moved by moveOne back at dstAbs. If that fails it stays a normal trash item.
func (s *TrashService) undoMove(item *domain.TrashItem, dstAbs string) {
	err := s.placeBlob(item, dstAbs)
	if err == nil {
		return
	}
	slog.Error("trash: could not put the replaced item back, it stays in trash", "path", item.OriginalPath, "id", item.ID, "error", err)
	s.announceTrashed(item)
}

// placeBlob moves a trash item's content to dstAbs and drops its record. dstAbs must be free.
func (s *TrashService) placeBlob(item *domain.TrashItem, dstAbs string) error {
	rel, err := filepath.Rel(s.dataDir, dstAbs)
	if err != nil {
		return fmt.Errorf("compute relative path: %w", err)
	}
	srcAbs := filepath.Join(s.trashDir, item.TrashPath)
	copied := false
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		if !storage.IsCrossDevice(err) {
			return fmt.Errorf("restore file: %w", err)
		}
		if err := copyIntoPlace(srcAbs, dstAbs); err != nil {
			return fmt.Errorf("restore copy: %w", err)
		}
		copied = true
	}

	if err := s.repo.DeleteRestored(item, "/"+filepath.ToSlash(rel)); err != nil {
		if copied {
			if rerr := os.RemoveAll(dstAbs); rerr != nil {
				slog.Error("trash: restore rollback failed, a copy stayed", "id", item.ID, "path", dstAbs, "error", rerr)
			}
		} else if rerr := os.Rename(dstAbs, srcAbs); rerr != nil {
			slog.Error("trash: restore rollback failed, record points at a missing blob", "id", item.ID, "path", dstAbs, "error", rerr)
		}
		return fmt.Errorf("remove trash record: %w", err)
	}

	if copied {
		if err := os.RemoveAll(srcAbs); err != nil {
			slog.Warn("trash: restored, but the trash copy could not be removed", "blob", srcAbs, "error", err)
		}
	}
	return nil
}

func validTrashPath(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.ContainsAny(p, "/\\")
}

// CheckRestoreConflicts returns the subset of trash items whose original
// paths are currently occupied. Items already restored, purged, or with
// non-conflicting paths are omitted from the result. Existing folder size is
// computed via dirSize walk; restoring-side mtime is read from the trash
// blob (os.Rename preserves mtime, so it equals the original mtime).
func (s *TrashService) CheckRestoreConflicts(ids []string) ([]RestoreConflict, error) {
	var conflicts []RestoreConflict
	for _, id := range ids {
		item, err := s.repo.GetByID(id)
		if err != nil || item == nil {
			continue
		}
		dstAbs, err := s.resolveDataSubpath(item.OriginalPath)
		if err != nil {
			continue
		}
		// Lstat, matching Restore: a dangling symlink is still a conflict
		info, err := os.Lstat(dstAbs)
		if err != nil {
			continue
		}

		var existingSize int64
		if info.IsDir() {
			existingSize = dirSize(dstAbs)
		} else {
			existingSize = info.Size()
		}

		var restoringMTime int64
		trashAbs := filepath.Join(s.trashDir, item.TrashPath)
		if tInfo, err := os.Lstat(trashAbs); err == nil {
			restoringMTime = tInfo.ModTime().Unix()
		}

		conflicts = append(conflicts, RestoreConflict{
			ID:            item.ID,
			Path:          item.OriginalPath,
			IsDir:         item.IsDir,
			ExistingIsDir: info.IsDir(),
			Existing: RestoreConflictMeta{
				Size:    existingSize,
				ModTime: info.ModTime().Unix(),
			},
			Restoring: RestoreConflictMeta{
				Size:    item.Size,
				ModTime: restoringMTime,
			},
		})
	}
	return conflicts, nil
}

// Restore moves a trashed item back to its original path. The strategy
// parameter resolves conflicts:
//
//   - "replace":    displace the existing item to trash, then restore.
//     Reversible: the displaced item lives in trash with the same OriginalPath.
//   - "keepBoth":   auto-suffix (e.g. "Foo (1)") until a free name is found.
//   - "skip":       if the path is occupied, no filesystem action and ("", nil);
//     the trash record stays. A free path restores normally.
//   - "":           back-compat: error if the path is occupied.
//
// Returns the final restored path, or "" when the item was skipped.
func (s *TrashService) Restore(id, strategy string) (string, error) {
	item, err := s.repo.GetByID(id)
	if err != nil {
		return "", fmt.Errorf("get trash item: %w", err)
	}
	if item == nil {
		return "", fmt.Errorf("trash item %w", domain.ErrNotFound)
	}

	// Lexical check on the stored original path before any filesystem
	// side-effects. Rejects tampered or malformed trash records.
	dstAbs, err := s.resolveDataSubpath(item.OriginalPath)
	if err != nil {
		return "", fmt.Errorf("invalid original path in trash record")
	}

	// Hold the finalize lock so an upload can't land between the check and the rename
	defer s.lock(item.OriginalPath)()
	// Another restore or a purge may have taken the item while waiting for the lock
	if item, err = s.repo.GetByID(id); err != nil {
		return "", fmt.Errorf("get trash item: %w", err)
	}
	if item == nil {
		return "", fmt.Errorf("trash item %w", domain.ErrNotFound)
	}
	if !validTrashPath(item.TrashPath) {
		return "", fmt.Errorf("invalid trash path in record: %q", item.ID)
	}
	if _, err := os.Lstat(filepath.Join(s.trashDir, item.TrashPath)); err != nil {
		return "", fmt.Errorf("trashed content: %w", err)
	}

	finalPath := item.OriginalPath
	var displaced *domain.TrashItem

	// Lstat: a dangling symlink still occupies the name
	if _, err := os.Lstat(dstAbs); err == nil {
		switch strategy {
		case "skip":
			return "", nil
		case "replace":
			var res MoveToTrashResult
			if displaced, res = s.moveOne(item.OriginalPath); !res.Success {
				return "", fmt.Errorf("displace existing for replace: %s", res.Error)
			}
		case "keepBoth":
			unique, err := s.uniqueAbsPath(dstAbs)
			if err != nil {
				return "", err
			}
			dstAbs = unique
			rel, err := filepath.Rel(s.dataDir, dstAbs)
			if err != nil {
				return "", fmt.Errorf("compute relative path: %w", err)
			}
			finalPath = "/" + filepath.ToSlash(rel)
			// Lock the suffixed name too, then check it is still free. The plain name may have just become free.
			if finalPath != item.OriginalPath {
				defer s.lock(finalPath)()
				if _, err := os.Lstat(dstAbs); err == nil {
					return "", fmt.Errorf("cannot restore: %s was just taken, try again", finalPath)
				}
			}
		default:
			return "", fmt.Errorf("cannot restore: a file or directory already exists at %s", item.OriginalPath)
		}
	}

	if err := s.restoreTo(item, dstAbs); err != nil {
		if displaced != nil {
			s.undoMove(displaced, dstAbs)
		}
		return "", err
	}
	if displaced != nil {
		s.announceTrashed(displaced)
	}
	if s.indexer != nil {
		if displaced != nil {
			s.indexer.NotifyDeleted([]string{displaced.OriginalPath})
		}
		s.indexer.NotifyAdded(finalPath)
	}

	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "restore", ID: id})
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       finalPath,
		ParentPath: parentOf(finalPath),
		Kind:       "create",
	})
	return finalPath, nil
}

// restoreTo creates dstAbs's parent folder, checks it stays inside the data dir, and places the item there
func (s *TrashService) restoreTo(item *domain.TrashItem, dstAbs string) error {
	parentDir := filepath.Dir(dstAbs)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	if _, err := s.verifyInsideDataDir(parentDir); err != nil {
		return fmt.Errorf("restore destination escapes data directory")
	}
	return s.placeBlob(item, dstAbs)
}

// uniqueAbsPath returns absPath unchanged if it doesn't exist, otherwise
// appends " (1)", " (2)", … until a free name is found. Mirrors
// storage.LocalStorage.UniqueName but works on absolute paths since the
// trash dir lives outside the storage os.Root.
func (s *TrashService) uniqueAbsPath(absPath string) (string, error) {
	if _, err := os.Lstat(absPath); err != nil {
		return absPath, nil
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	name, ext := storage.SplitName(base)

	for i := 1; i <= 999; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", name, i, ext))
		if _, err := os.Lstat(candidate); err != nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("too many copies of %s", base)
}

func (s *TrashService) PermanentDelete(id string) error {
	return s.permanentDeleteWithKind(id, "purge")
}

func (s *TrashService) permanentDeleteWithKind(id, kind string) error {
	if err := s.purge(id); err != nil {
		return err
	}
	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: kind, ID: id})
	return nil
}

// purge deletes an item's content, record and versions for good. ErrNotFound if a restore or another purge took it.
func (s *TrashService) purge(id string) error {
	item, err := s.repo.GetByID(id)
	if err != nil {
		return fmt.Errorf("get trash item: %w", err)
	}
	if item == nil {
		return fmt.Errorf("trash item %w", domain.ErrNotFound)
	}
	// The lock Restore holds, so an item can't be restored halfway through its deletion
	defer s.lock(item.OriginalPath)()
	if item, err = s.repo.GetByID(id); err != nil {
		return fmt.Errorf("get trash item: %w", err)
	}
	if item == nil {
		return fmt.Errorf("trash item %w", domain.ErrNotFound)
	}

	if !validTrashPath(item.TrashPath) {
		return fmt.Errorf("invalid trash path in record: %q", item.ID)
	}
	blob := filepath.Join(s.trashDir, item.TrashPath)
	if _, err := os.Lstat(blob); os.IsNotExist(err) {
		// A crash cut a restore short and the content is live, so its versions must not go
		if err := s.repo.DeleteRestored(item, item.OriginalPath); err != nil {
			return fmt.Errorf("remove trash record: %w", err)
		}
		return nil
	}
	// On failure the record stays, so the item remains visible and purgeable
	if err := os.RemoveAll(blob); err != nil {
		return fmt.Errorf("delete from trash: %w", err)
	}
	// By trash id, never by path: a live file may own the path by now. Shares went at trash time.
	if s.versions != nil {
		if err := s.versions.DeleteTrashed(id); err != nil {
			return fmt.Errorf("delete versions: %w", err)
		}
	}
	if err := s.repo.Delete(id); err != nil {
		return fmt.Errorf("remove trash record: %w", err)
	}
	return nil
}

// EmptyTrash purges every item. Returns how many could not be deleted.
func (s *TrashService) EmptyTrash() (failed int, err error) {
	items, err := s.repo.List()
	if err != nil {
		return 0, fmt.Errorf("list trash items: %w", err)
	}

	for _, item := range items {
		if err := s.purge(item.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			slog.Warn("empty trash: delete failed", "id", item.ID, "path", item.OriginalPath, "error", err)
			failed++
		}
	}

	if len(items) > 0 {
		recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "empty"})
	}
	return failed, nil
}

func (s *TrashService) List() ([]domain.TrashItem, error) {
	return s.repo.List()
}

func (s *TrashService) Count() (int, error) {
	return s.repo.Count()
}

func (s *TrashService) AutoPurge() {
	// Age-based purge
	purgeAgeStr, err := s.settings.Get(domain.SettingTrashPurgeAge)
	if err != nil {
		slog.Warn("trash auto-purge: failed to get purge age", "error", err)
		return
	}
	purgeAge := domain.GetDuration(purgeAgeStr)
	if purgeAge > 0 {
		cutoff := time.Now().Add(-purgeAge).Unix()
		expired, err := s.repo.ListExpiredBefore(cutoff)
		if err != nil {
			slog.Warn("trash auto-purge: failed to list expired", "error", err)
		} else {
			for _, item := range expired {
				if err := s.permanentDeleteWithKind(item.ID, "auto-purge"); err != nil {
					slog.Warn("trash auto-purge: failed to delete", "id", item.ID, "error", err)
				}
			}
			if len(expired) > 0 {
				slog.Info("trash auto-purge: deleted expired items", "count", len(expired))
			}
		}
	}

	// Size-based purge
	maxSizeStr, err := s.settings.Get(domain.SettingTrashMaxSize)
	if err != nil {
		slog.Warn("trash auto-purge: failed to get max size", "error", err)
		return
	}
	maxSize := domain.GetInt64(maxSizeStr)
	if maxSize <= 0 {
		return
	}

	totalSize, err := s.repo.TotalSize()
	if err != nil {
		slog.Warn("trash auto-purge: failed to get total size", "error", err)
		return
	}
	if totalSize <= maxSize {
		return
	}

	oldest, err := s.repo.ListOldestFirst()
	if err != nil {
		slog.Warn("trash auto-purge: failed to list oldest", "error", err)
		return
	}

	deleted := 0
	for _, item := range oldest {
		if totalSize <= maxSize {
			break
		}
		if err := s.permanentDeleteWithKind(item.ID, "auto-purge"); err != nil {
			slog.Warn("trash auto-purge: failed to delete for size", "id", item.ID, "error", err)
			continue
		}
		totalSize -= item.Size
		deleted++
	}
	if deleted > 0 {
		slog.Info("trash auto-purge: deleted items for size limit", "count", deleted)
	}
}

func (s *TrashService) StartAutoPurge(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			s.AutoPurge()
		}
	}()
}

func generateID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// copyIntoPlace copies src to a temp name then renames to dst, so a failure never touches dst
func copyIntoPlace(src, dst string) error {
	tmp := filepath.Join(filepath.Dir(dst), storage.TempName())
	err := copyItem(src, tmp)
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return err
	}
	storage.SyncDir(filepath.Dir(dst))
	return nil
}

// copyItem copies src to dst. Links are recreated, never followed, so no outside file is copied in.
func copyItem(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	case info.IsDir():
		return copyDir(src, dst)
	case info.Mode()&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice) != 0:
		// Opening a pipe waits for a writer forever
		return fmt.Errorf("cannot copy %s: not a regular file", src)
	case info.Mode()&os.ModeIrregular != 0:
		// Junctions read as irregular, but so do cloud placeholder files
		if _, err := os.Readlink(src); err == nil {
			return storage.CopyJunction(src, dst)
		}
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	// The original is deleted next, so the copy must be on disk
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyItem(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// dirSize adds up the files under path. Skips what it can't read.
func dirSize(path string) int64 {
	var total int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}
