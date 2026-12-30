package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Elexation/onyx/internal/adapter/database"
	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
)

type SearchRepo interface {
	Upsert(name, path string, isDir bool, size, modTime int64) error
	UpsertBatch(items []database.FileEntry) error
	Delete(path string) error
	DeleteTree(path string) error
	Search(ctx context.Context, query string, limit int) ([]domain.SearchResult, int, error)
	DeleteStale(olderThan int64) (int64, error)
	KeepTree(path string) error
	UpdatePath(oldPath, newPath, newName string) error
	UpdatePathPrefix(oldPrefix, newPrefix string) error
}

type Indexer struct {
	repo    SearchRepo
	storage *storage.LocalStorage
	mu      sync.Mutex
	// Bumped under mu by every Notify* mutation. flushBatch stats its batch
	// outside the lock and uses this to detect a concurrent mutation that
	// could make those observations stale.
	gen     uint64
	events  EventRecorder
	started time.Time
	// Temp entries the last scan saw that no running operation made
	leftovers map[string]bool
}

func NewIndexer(repo SearchRepo, st *storage.LocalStorage) *Indexer {
	return &Indexer{repo: repo, storage: st, started: time.Now()}
}

func (idx *Indexer) SetEvents(r EventRecorder) {
	idx.events = r
}

func (idx *Indexer) Start(interval time.Duration) {
	go func() {
		slog.Info("search indexer: starting full scan")
		start := time.Now()
		count := idx.scan()
		slog.Info("search indexer: full scan complete", "files", count, "duration", time.Since(start).Round(time.Millisecond))

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			idx.scan()
		}
	}()
}

func (idx *Indexer) scan() int {
	scanStart := time.Now().Unix()
	leftovers := map[string]bool{}
	count, unread, ok := idx.walk(".", func(path string, modTime time.Time) {
		if !modTime.Before(idx.started.Add(-time.Second)) { // File times are coarser than the clock
			return
		}
		// Wait for a second sighting: an upload being placed has an old time too, but only for a moment
		if !idx.leftovers[path] {
			leftovers[path] = true
			return
		}
		if err := idx.storage.RemoveTemp(path); err != nil {
			slog.Warn("remove leftover temp entry", "path", path, "error", err)
		}
	})
	idx.leftovers = leftovers

	// Files that could not be checked are not known to be gone
	for _, p := range unread {
		if err := idx.repo.KeepTree(p); err != nil {
			slog.Warn("search indexer: keep unread entries error", "path", p, "error", err)
			ok = false
		}
	}
	if !ok {
		slog.Warn("search indexer: scan incomplete, stale entries kept")
		return count
	}

	// Remove entries for files that no longer exist
	idx.mu.Lock()
	removed, err := idx.repo.DeleteStale(scanStart)
	idx.mu.Unlock()
	if err != nil {
		slog.Warn("search indexer: stale cleanup error", "error", err)
	} else if removed > 0 {
		slog.Info("search indexer: removed stale entries", "count", removed)
	}

	if count > 0 || removed > 0 {
		recordIf(idx.events, "search.reindexed", SearchReindexedPayload{})
	}
	return count
}

// walk indexes everything under root, except temp entries, which go to onTemp if set. Returns the paths it could not read, and false if a save failed.
func (idx *Indexer) walk(root string, onTemp func(path string, modTime time.Time)) (count int, unread []string, ok bool) {
	ok = true
	var batch []database.FileEntry
	fsys := idx.storage.FS()
	flush := func() {
		n, err := idx.flushBatch(fsys, batch)
		if err != nil {
			slog.Warn("search indexer: batch upsert error", "error", err)
			ok = false
		}
		if (count+n)/10000 > count/10000 {
			slog.Info("search indexer: progress", "files", count+n)
		}
		count += n
		batch = batch[:0]
	}
	_ = fs.WalkDir(fsys, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) || path == "." {
				slog.Warn("search indexer: walk error", "path", path, "error", err)
				unread = append(unread, canonPath(path))
			}
			return nil
		}
		if path == "." {
			return nil
		}

		if storage.IsTempName(d.Name()) {
			if info, err := d.Info(); err == nil && onTemp != nil {
				onTemp(path, info.ModTime())
			}
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}

		// flushBatch fills in the rest. A backslash is part of the name on Linux.
		batch = append(batch, database.FileEntry{Name: d.Name(), Path: "/" + path})

		if len(batch) >= 500 {
			flush()
		}
		return nil
	})

	if len(batch) > 0 {
		flush()
	}
	return count, unread, ok
}

// flushBatch re-stats each queued entry and drops any that no longer exist
// on disk, so that a concurrent Notify* delete or rename cannot be undone by
// a stale observation buffered during the walk. The stats (up to 500 of
// them, the slow part) run OUTSIDE idx.mu so uploads' NotifyCreated is not
// blocked behind them; if gen shows a Notify* landed mid-stat, the
// verification is redone under the lock, restoring the fully linearized
// delete-wins behavior for that rare case.
func (idx *Indexer) flushBatch(fsys fs.FS, batch []database.FileEntry) (int, error) {
	idx.mu.Lock()
	startGen := idx.gen
	idx.mu.Unlock()

	verified := verifyBatch(fsys, batch)

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.gen != startGen {
		verified = verifyBatch(fsys, batch)
	}

	if len(verified) == 0 {
		return 0, nil
	}
	if err := idx.repo.UpsertBatch(verified); err != nil {
		return 0, err
	}
	return len(verified), nil
}

func verifyBatch(fsys fs.FS, batch []database.FileEntry) []database.FileEntry {
	verified := make([]database.FileEntry, 0, len(batch))
	for _, entry := range batch {
		rel := strings.TrimPrefix(entry.Path, "/")
		info, err := fs.Stat(fsys, rel)
		if err != nil {
			continue
		}
		verified = append(verified, database.FileEntry{
			Name:    entry.Name,
			Path:    entry.Path,
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		})
	}
	return verified
}

func (idx *Indexer) NotifyCreated(path string, isDir bool, size, modTime int64) {
	name := path[strings.LastIndex(path, "/")+1:]
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.gen++
	if err := idx.repo.Upsert(name, path, isDir, size, modTime); err != nil {
		slog.Warn("search indexer: notify created error", "path", path, "error", err)
	}
}

func (idx *Indexer) NotifyRenamed(oldPath, newPath string, isDir bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.gen++
	if isDir {
		if err := idx.repo.UpdatePathPrefix(oldPath, newPath); err != nil {
			slog.Warn("search indexer: notify renamed dir error", "old", oldPath, "new", newPath, "error", err)
		}
	} else {
		newName := newPath[strings.LastIndex(newPath, "/")+1:]
		if err := idx.repo.UpdatePath(oldPath, newPath, newName); err != nil {
			slog.Warn("search indexer: notify renamed error", "old", oldPath, "new", newPath, "error", err)
		}
	}
}

func (idx *Indexer) NotifyMoved(oldPath, newPath string, isDir bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.gen++
	if isDir {
		if err := idx.repo.UpdatePathPrefix(oldPath, newPath); err != nil {
			slog.Warn("search indexer: notify moved dir error", "old", oldPath, "new", newPath, "error", err)
		}
	} else {
		newName := newPath[strings.LastIndex(newPath, "/")+1:]
		if err := idx.repo.UpdatePath(oldPath, newPath, newName); err != nil {
			slog.Warn("search indexer: notify moved error", "old", oldPath, "new", newPath, "error", err)
		}
	}
}

func (idx *Indexer) NotifyDeleted(paths []string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.gen++
	for _, p := range paths {
		if err := idx.repo.DeleteTree(p); err != nil {
			slog.Warn("search indexer: notify deleted error", "path", p, "error", err)
		}
	}
}

// NotifyAdded indexes an entry that arrived whole, like a copy or a restore. A folder's contents follow in the
// background.
func (idx *Indexer) NotifyAdded(path string) {
	info, err := idx.storage.Stat(path)
	if err != nil {
		return
	}
	idx.NotifyCreated(path, info.IsDir, info.Size, info.ModTime)
	if info.IsDir {
		go idx.walk(strings.TrimPrefix(path, "/"), nil)
	}
}
