package service

import (
	"crypto/rand"
	"encoding/hex"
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
// path if it lies within the data directory root. Requires absPath to exist.
func (s *TrashService) verifyInsideDataDir(absPath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", err
	}
	root := s.realDataDir + string(filepath.Separator)
	if resolved != s.realDataDir && !strings.HasPrefix(resolved, root) {
		return "", fmt.Errorf("path escapes data directory")
	}
	return resolved, nil
}

func (s *TrashService) MoveToTrash(paths []string) []MoveToTrashResult {
	results := make([]MoveToTrashResult, len(paths))
	for i, p := range paths {
		results[i] = s.moveOne(p)
	}
	return results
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

func (s *TrashService) moveOne(filePath string) MoveToTrashResult {
	srcAbs, err := s.resolveDataSubpath(filePath)
	if err != nil {
		return MoveToTrashResult{Path: filePath, Error: err.Error()}
	}
	// Contain the parent, not the target: a symlink is trashed as the link itself
	resolvedParent, err := s.verifyInsideDataDir(filepath.Dir(srcAbs))
	if err != nil {
		return MoveToTrashResult{Path: filePath, Error: "invalid path"}
	}
	resolvedSrc := filepath.Join(resolvedParent, filepath.Base(srcAbs))
	info, err := os.Lstat(resolvedSrc)
	if err != nil {
		if os.IsNotExist(err) {
			return MoveToTrashResult{Path: filePath, Error: "not found"}
		}
		slog.Warn("trash: stat failed", "path", filePath, "error", err)
		return MoveToTrashResult{Path: filePath, Error: "cannot access file"}
	}

	var size int64
	if info.IsDir() {
		size, err = dirSize(resolvedSrc)
		if err != nil {
			slog.Warn("trash: calculate size failed", "path", filePath, "error", err)
			return MoveToTrashResult{Path: filePath, Error: "calculate size failed"}
		}
	} else {
		size = info.Size()
	}

	id, err := generateID()
	if err != nil {
		slog.Warn("trash: generate id failed", "error", err)
		return MoveToTrashResult{Path: filePath, Error: "move to trash failed"}
	}

	// Record the path that was actually moved, not the raw request string
	originalPath := canonPath(filePath)
	trashName := trashBlobName(id, path.Base(originalPath))
	dstAbs := filepath.Join(s.trashDir, trashName)

	if err := os.Rename(resolvedSrc, dstAbs); err != nil {
		if !storage.IsCrossDevice(err) {
			slog.Warn("trash: move failed", "path", filePath, "error", err)
			return MoveToTrashResult{Path: filePath, Error: "move to trash failed"}
		}
		// Cross-device: copy then delete original
		if err := copyItem(resolvedSrc, dstAbs); err != nil {
			os.RemoveAll(dstAbs)
			slog.Warn("trash: cross-device copy failed", "path", filePath, "error", err)
			return MoveToTrashResult{Path: filePath, Error: "copy to trash failed"}
		}
		if err := os.RemoveAll(resolvedSrc); err != nil {
			slog.Warn("trash: remove original failed", "path", filePath, "error", err)
			return MoveToTrashResult{Path: filePath, Error: "remove original after copy failed"}
		}
	}

	item := &domain.TrashItem{
		ID:           id,
		OriginalPath: originalPath,
		TrashPath:    trashName,
		DeletedAt:    time.Now().Unix(),
		Size:         size,
		IsDir:        info.IsDir(),
	}
	if err := s.repo.Insert(item); err != nil {
		// Move back on DB failure; after a cross-device copy this fails too, so log it
		if rerr := os.Rename(dstAbs, resolvedSrc); rerr != nil {
			slog.Error("trash: rollback failed, item left in trash dir without a record", "path", filePath, "blob", dstAbs, "error", rerr)
		}
		slog.Warn("trash: record insert failed", "path", filePath, "error", err)
		return MoveToTrashResult{Path: filePath, Error: "record trash item failed"}
	}

	// Cascade-clean any share pointing at the trashed path. Restore does NOT
	// re-create shares; the user must re-share at the new location.
	s.cascadeShareDelete(item.OriginalPath, info.IsDir())

	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "add", ID: id})
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       item.OriginalPath,
		ParentPath: parentOf(item.OriginalPath),
		Kind:       "delete",
	})
	return MoveToTrashResult{Path: filePath, Success: true}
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
			sz, err := dirSize(dstAbs)
			if err != nil {
				return nil, fmt.Errorf("walk existing dir: %w", err)
			}
			existingSize = sz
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
	if s.lockPath != nil {
		defer s.lockPath(item.OriginalPath)()
	}

	finalPath := item.OriginalPath

	// Lstat: a dangling symlink still occupies the name
	if _, err := os.Lstat(dstAbs); err == nil {
		switch strategy {
		case "skip":
			return "", nil
		case "replace":
			res := s.moveOne(item.OriginalPath)
			if !res.Success {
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
			// Lock the suffixed name too, then check it is still free
			if s.lockPath != nil {
				defer s.lockPath(finalPath)()
			}
			if _, err := os.Lstat(dstAbs); err == nil {
				return "", fmt.Errorf("cannot restore: %s was just taken, try again", finalPath)
			}
		default:
			return "", fmt.Errorf("cannot restore: a file or directory already exists at %s", item.OriginalPath)
		}
	}

	// Ensure parent directory exists. The lexical check above guarantees
	// parentDir is inside dataDir; the post-MkdirAll EvalSymlinks call is
	// defense-in-depth against a symlink-in-ancestor escape.
	parentDir := filepath.Dir(dstAbs)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return "", fmt.Errorf("create parent directory: %w", err)
	}
	if _, err := s.verifyInsideDataDir(parentDir); err != nil {
		return "", fmt.Errorf("restore destination escapes data directory")
	}

	if strings.ContainsAny(item.TrashPath, "/\\") || item.TrashPath == ".." || item.TrashPath == "." || item.TrashPath == "" {
		return "", fmt.Errorf("invalid trash path in record: %q", item.ID)
	}
	srcAbs := filepath.Join(s.trashDir, item.TrashPath)
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		if !storage.IsCrossDevice(err) {
			return "", fmt.Errorf("restore file: %w", err)
		}
		if err := copyIntoPlace(srcAbs, dstAbs); err != nil {
			return "", fmt.Errorf("restore copy: %w", err)
		}
		if err := os.RemoveAll(srcAbs); err != nil {
			return "", fmt.Errorf("restore cleanup trash: %w", err)
		}
	}

	if err := s.repo.Delete(id); err != nil {
		// Move back to trash on DB failure; after a cross-device copy this can fail too
		if rerr := os.Rename(dstAbs, srcAbs); rerr != nil {
			slog.Error("trash: restore rollback failed, record points at a missing blob", "id", id, "path", dstAbs, "error", rerr)
		}
		return "", fmt.Errorf("remove trash record: %w", err)
	}

	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "restore", ID: id})
	recordIf(s.events, "file.changed", FileChangedPayload{
		Path:       finalPath,
		ParentPath: parentOf(finalPath),
		Kind:       "create",
	})
	return finalPath, nil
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
	ext := filepath.Ext(base)
	name := base[:len(base)-len(ext)]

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
	item, err := s.repo.GetByID(id)
	if err != nil {
		return fmt.Errorf("get trash item: %w", err)
	}
	if item == nil {
		return fmt.Errorf("trash item %w", domain.ErrNotFound)
	}

	if strings.ContainsAny(item.TrashPath, "/\\") || item.TrashPath == ".." || item.TrashPath == "." || item.TrashPath == "" {
		return fmt.Errorf("invalid trash path in record: %q", item.ID)
	}
	trashAbs := filepath.Join(s.trashDir, item.TrashPath)
	if err := os.RemoveAll(trashAbs); err != nil {
		return fmt.Errorf("delete from trash: %w", err)
	}

	if err := s.repo.Delete(id); err != nil {
		return fmt.Errorf("remove trash record: %w", err)
	}

	// Drop versions from before the trashing (dir contents are left to retention); shares went at trash time
	if s.versions != nil && !item.IsDir {
		if err := s.versions.DeleteVersionsBefore(item.OriginalPath, item.DeletedAt); err != nil {
			slog.Warn("trash permanent delete: cleanup versions", "path", item.OriginalPath, "error", err)
		}
	}

	recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: kind, ID: id})
	return nil
}

func (s *TrashService) EmptyTrash() error {
	items, err := s.repo.List()
	if err != nil {
		return fmt.Errorf("list trash items: %w", err)
	}

	for _, item := range items {
		if strings.ContainsAny(item.TrashPath, "/\\") || item.TrashPath == ".." || item.TrashPath == "." || item.TrashPath == "" {
			slog.Warn("empty trash: invalid trash path in record", "id", item.ID)
			continue
		}
		trashAbs := filepath.Join(s.trashDir, item.TrashPath)
		if err := os.RemoveAll(trashAbs); err != nil {
			// Record stays so the blob remains visible and purgeable.
			slog.Warn("empty trash: delete blob failed", "path", item.TrashPath, "error", err)
			continue
		}
		if err := s.repo.Delete(item.ID); err != nil {
			slog.Warn("empty trash: remove record failed", "id", item.ID, "error", err)
		}
		// Version scope and no share cascade: see permanentDeleteWithKind.
		if s.versions != nil && !item.IsDir {
			if err := s.versions.DeleteVersionsBefore(item.OriginalPath, item.DeletedAt); err != nil {
				slog.Warn("empty trash: cleanup versions", "path", item.OriginalPath, "error", err)
			}
		}
	}

	if len(items) > 0 {
		recordIf(s.events, "trash.changed", TrashChangedPayload{Kind: "empty"})
	}
	return nil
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
	tmp := filepath.Join(filepath.Dir(dst), ".onyx-tmp-"+rand.Text())
	err := copyItem(src, tmp)
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.RemoveAll(tmp)
	}
	return err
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

func dirSize(path string) (int64, error) {
	var total int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
