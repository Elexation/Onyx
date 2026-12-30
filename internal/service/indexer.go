package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Elexation/onyx/internal/adapter/database"
	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
)

type SearchRepo interface {
	Upsert(name, path string, isDir bool, size, modTime int64) error
	SyncBatch(items []database.FileEntry) (unchanged []int64, err error)
	Delete(path string) error
	DeleteTree(path string) error
	Search(ctx context.Context, query string, limit int) ([]domain.SearchResult, int, error)
	StaleIDs(olderThan int64, seen func(id int64) bool) ([]int64, error)
	DeleteStale(ids []int64, olderThan int64) (int64, error)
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

const indexBatch = 500

// idSet is a set of row ids, one bit each. Nil ignores adds.
type idSet struct{ bits []uint64 }

func (s *idSet) add(ids []int64) {
	if s == nil {
		return
	}
	for _, id := range ids {
		for int(id/64) >= len(s.bits) {
			s.bits = append(s.bits, 0)
		}
		s.bits[id/64] |= 1 << (id % 64)
	}
}

func (s *idSet) has(id int64) bool {
	return int(id/64) < len(s.bits) && s.bits[id/64]&(1<<(id%64)) != 0
}

func (idx *Indexer) scan() int {
	scanStart := time.Now().Unix()
	leftovers := map[string]bool{}
	// Unchanged rows are not rewritten, so their age alone can't show they still exist
	seen := &idSet{}
	count, unread, ok := idx.walk(".", seen, func(path string, modTime time.Time) {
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
	removed, err := idx.deleteStale(scanStart, seen)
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

// deleteStale removes the rows a scan started at scanStart did not see
func (idx *Indexer) deleteStale(scanStart int64, seen *idSet) (removed int64, err error) {
	ids, err := idx.repo.StaleIDs(scanStart, seen.has)
	if err != nil {
		return 0, err
	}
	for chunk := range slices.Chunk(ids, indexBatch) {
		idx.mu.Lock()
		n, err := idx.repo.DeleteStale(chunk, scanStart)
		idx.mu.Unlock()
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// walk indexes everything under root, except temp entries, which go to onTemp if set. Rows already right go to seen. Returns the paths it could not read, and false if a save failed.
func (idx *Indexer) walk(root string, seen *idSet, onTemp func(path string, modTime time.Time)) (count int, unread []string, ok bool) {
	ok = true
	var batch []database.FileEntry
	fsys := idx.storage.FS()
	flush := func() {
		n, err := idx.flushBatch(fsys, batch, seen)
		if err != nil {
			slog.Warn("search indexer: batch save error", "error", err)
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

		if len(batch) >= indexBatch {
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
func (idx *Indexer) flushBatch(fsys fs.FS, batch []database.FileEntry, seen *idSet) (int, error) {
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
	unchanged, err := idx.repo.SyncBatch(verified)
	if err != nil {
		return 0, err
	}
	seen.add(unchanged)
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
	// A scan in progress may have missed the folder; its old rows must not count as gone
	if info.IsDir {
		idx.mu.Lock()
		if err := idx.repo.KeepTree(path); err != nil {
			slog.Warn("search indexer: keep added folder error", "path", path, "error", err)
		}
		idx.mu.Unlock()
	}
	// Not through a link: its contents are indexed at their own path
	if own, err := idx.storage.Lstat(path); err == nil && own.IsDir {
		go idx.walk(strings.TrimPrefix(path, "/"), nil, nil)
	}
}
