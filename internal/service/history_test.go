package service

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Elexation/onyx/internal/adapter/database"
	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
)

// history wires files, trash, versions and search the way the server does
type history struct {
	t        *testing.T
	dir      string
	files    *FileService
	trash    *TrashService
	versions *VersionService
	search   *database.SearchRepo
	repo     *failingTrashRepo
	db       *sql.DB
}

type failingTrashRepo struct {
	TrashRepo
	failDelete bool
}

func (r *failingTrashRepo) Delete(id string) error {
	if r.failDelete {
		return errors.New("disk full")
	}
	return r.TrashRepo.Delete(id)
}

func (r *failingTrashRepo) DeleteRestored(item *domain.TrashItem, newPath string) error {
	if r.failDelete {
		return errors.New("disk full")
	}
	return r.TrashRepo.DeleteRestored(item, newPath)
}

func newHistory(t *testing.T) *history {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(filepath.Join(dir, "onyx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ls, err := storage.NewLocalStorage(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })
	store, err := storage.NewVersionStore(dataDir, filepath.Join(dir, ".versions"))
	if err != nil {
		t.Fatal(err)
	}
	settings := NewSettingsService(&stubSettingsRepo{})
	repo := &failingTrashRepo{TrashRepo: database.NewTrashRepo(db)}
	trash, err := NewTrashService(repo, settings, dataDir, filepath.Join(dir, ".trash"))
	if err != nil {
		t.Fatal(err)
	}
	files := NewFileService(ls)
	versions := NewVersionService(database.NewVersionRepo(db), store, settings, dataDir)
	search := database.NewSearchRepo(db)
	indexer := NewIndexer(search, ls)
	versions.SetPathLocker(files.LockPath)
	trash.SetPathLocker(files.LockPath)
	trash.SetVersioning(versions)
	trash.SetIndexer(indexer)
	files.SetTrash(trash, settings)
	files.SetVersioning(versions)
	files.SetIndexer(indexer)
	return &history{t, dir, files, trash, versions, search, repo, db}
}

func (h *history) path(p string) string { return filepath.Join(h.dir, "data", filepath.FromSlash(p)) }

func (h *history) write(p, body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(p), []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// versioned writes p with one old version saved
func (h *history) versioned(p, old string) {
	h.t.Helper()
	h.write(p, old)
	if err := h.versions.CreateVersion(p); err != nil {
		h.t.Fatal(err)
	}
	h.write(p, "live "+old)
}

func (h *history) toTrash(p string) string {
	h.t.Helper()
	before, _ := h.trash.List()
	if r := h.trash.MoveToTrash([]string{p})[0]; !r.Success {
		h.t.Fatalf("trash %s: %s", p, r.Error)
	}
	after, _ := h.trash.List()
	known := map[string]bool{}
	for _, it := range before {
		known[it.ID] = true
	}
	for _, it := range after {
		if !known[it.ID] {
			return it.ID
		}
	}
	h.t.Fatal("no new trash item")
	return ""
}

// wantVersions checks p's history by restoring nothing, only reading the stored copies
func (h *history) wantVersions(p string, want ...string) {
	h.t.Helper()
	list, err := h.versions.ListVersions(p)
	if err != nil {
		h.t.Fatal(err)
	}
	var got []string
	for _, v := range list {
		body, err := os.ReadFile(filepath.Join(h.dir, ".versions", filepath.FromSlash(v.VersionPath)))
		if err != nil {
			h.t.Errorf("version of %s has no content: %v", p, err)
		}
		got = append(got, string(body))
	}
	if len(got) != len(want) {
		h.t.Fatalf("versions of %s: %q, want %q", p, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			h.t.Fatalf("versions of %s: %q, want %q", p, got, want)
		}
	}
}

func (h *history) wantFile(p, want string) {
	h.t.Helper()
	if got, err := os.ReadFile(h.path(p)); err != nil || string(got) != want {
		h.t.Fatalf("%s holds %q (%v), want %q", p, got, err, want)
	}
}

func TestPurgeKeepsHistoryOfFileRenamedToSamePath(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "a1")
	h.versioned("/b.txt", "b1")
	id := h.toTrash("/a.txt")
	if err := h.files.Rename("/b.txt", "a.txt"); err != nil {
		t.Fatal(err)
	}
	h.wantVersions("/a.txt", "b1")
	if err := h.trash.PermanentDelete(id); err != nil {
		t.Fatal(err)
	}
	h.wantVersions("/a.txt", "b1")
	if n, _ := h.versions.Count(); n != 1 {
		t.Errorf("%d versions left, want only b1", n)
	}
}

func TestReplaceRestoreThenPurgeKeepsRestoredHistory(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "first")
	id := h.toTrash("/a.txt")
	h.versioned("/a.txt", "second")
	if _, err := h.trash.Restore(id, "replace"); err != nil {
		t.Fatal(err)
	}
	h.wantFile("/a.txt", "live first")
	h.wantVersions("/a.txt", "first")
	if failed, err := h.trash.EmptyTrash(); err != nil || failed != 0 {
		t.Fatalf("empty trash: %d failed, %v", failed, err)
	}
	h.wantVersions("/a.txt", "first")
}

// A restore killed after moving the content leaves the record behind. Purging it must not touch the live file.
func TestPurgeAfterInterruptedRestoreKeepsHistory(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "one")
	id := h.toTrash("/a.txt")
	item, err := h.repo.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(h.dir, ".trash", item.TrashPath), h.path("/a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := h.trash.PermanentDelete(id); err != nil {
		t.Fatal(err)
	}
	h.wantFile("/a.txt", "live one")
	h.wantVersions("/a.txt", "one")
	if n, _ := h.trash.Count(); n != 0 {
		t.Fatalf("%d trash records left, want 0", n)
	}
}

// An item trashed before versions were tied to trash items must get its history back
func TestLegacyTrashItemKeepsHistory(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "one")
	id := h.toTrash("/a.txt")
	for _, q := range []string{"UPDATE file_versions SET trash_id = ''", "UPDATE trash_items SET legacy = 1"} {
		if _, err := h.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	h.write("/a.txt", "new")
	if _, err := h.trash.Restore(id, "replace"); err != nil {
		t.Fatal(err)
	}
	if failed, err := h.trash.EmptyTrash(); err != nil || failed != 0 {
		t.Fatalf("failed %d, err %v", failed, err)
	}
	h.wantFile("/a.txt", "live one")
	h.wantVersions("/a.txt", "one")
}

func TestFailedTrashMoveLeavesNoRecord(t *testing.T) {
	h := newHistory(t)
	h.write("/a.txt", "one")
	if err := os.RemoveAll(filepath.Join(h.dir, ".trash")); err != nil {
		t.Fatal(err)
	}
	if r := h.trash.MoveToTrash([]string{"/a.txt"})[0]; r.Success {
		t.Fatal("trashed without a trash folder")
	}
	h.wantFile("/a.txt", "one")
	if n, _ := h.trash.Count(); n != 0 {
		t.Fatalf("%d trash records left, want 0", n)
	}
}

func TestFolderHistoryFollowsRenameOntoTrashedName(t *testing.T) {
	h := newHistory(t)
	h.versioned("/A/f.txt", "old A")
	h.versioned("/B/sub/g.txt", "old B")
	h.versioned("/B/f.txt", "B f")
	id := h.toTrash("/A")
	if err := h.files.Rename("/B", "A"); err != nil {
		t.Fatal(err)
	}
	h.wantVersions("/A/f.txt", "B f")
	h.wantVersions("/A/sub/g.txt", "old B")
	h.wantVersions("/B/f.txt")

	// Keep both puts the folder and its history under the new name
	got, err := h.trash.Restore(id, "keepBoth")
	if err != nil || got != "/A (1)" {
		t.Fatalf("restored to %q, %v", got, err)
	}
	h.wantVersions("/A (1)/f.txt", "old A")
	h.wantVersions("/A/f.txt", "B f")
}

func TestReplaceRestorePutsLiveFileBackOnFailure(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "trashed")
	id := h.toTrash("/a.txt")
	h.versioned("/a.txt", "current")
	cleaner := &fakeShareCleaner{}
	h.trash.SetShares(cleaner)

	blobs, _ := filepath.Glob(filepath.Join(h.dir, ".trash", "*"))
	if err := os.Rename(blobs[0], blobs[0]+".gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.trash.Restore(id, "replace"); err == nil {
		t.Fatal("restore without content succeeded")
	}
	h.wantFile("/a.txt", "live current")
	h.wantVersions("/a.txt", "current")
	if calls := cleaner.snapshot(); len(calls) != 0 {
		t.Errorf("shares of the live file dropped: %+v", calls)
	}
}

// A failure after the live file moved aside must bring it back too
func TestRestoreToUndoesDisplacement(t *testing.T) {
	h := newHistory(t)
	h.write("/a.txt", "live")
	item, res := h.trash.moveOne("/a.txt")
	if !res.Success {
		t.Fatal(res.Error)
	}
	h.trash.undoMove(item, h.path("/a.txt"))
	h.wantFile("/a.txt", "live")
	if n, _ := h.trash.Count(); n != 0 {
		t.Errorf("%d items left in trash", n)
	}
}

func TestParallelReplaceRestoresKeepFile(t *testing.T) {
	h := newHistory(t)
	h.write("/a.txt", "trashed")
	id := h.toTrash("/a.txt")
	h.write("/a.txt", "current")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() { _, errs[i] = h.trash.Restore(id, "replace") })
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, domain.ErrNotFound) {
			t.Error(err)
		}
	}
	if ok != 1 {
		t.Errorf("%d restores succeeded, want 1", ok)
	}
	h.wantFile("/a.txt", "trashed")
}

func TestEmptyTrashReportsFailures(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "a1")
	h.toTrash("/a.txt")
	h.repo.failDelete = true
	if failed, err := h.trash.EmptyTrash(); err != nil || failed != 1 {
		t.Fatalf("failed %d, err %v, want 1 failure", failed, err)
	}
	// The item stayed listed, so a second try must clear all of it
	h.repo.failDelete = false
	if failed, err := h.trash.EmptyTrash(); err != nil || failed != 0 {
		t.Fatalf("second try: failed %d, err %v", failed, err)
	}
	if n, _ := h.trash.Count(); n != 0 {
		t.Errorf("%d trash records left, want 0", n)
	}
	if n, _ := h.versions.Count(); n != 0 {
		t.Errorf("%d versions of a purged file left, want 0", n)
	}
}

func TestFailedVersionRestoreKeepsHistory(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "v1")
	list, _ := h.versions.ListVersions("/a.txt")
	blob := filepath.Join(h.dir, ".versions", list[0].VersionPath)
	if err := os.Rename(blob, blob+".gone"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := h.versions.RestoreVersion(list[0].ID); err == nil {
			t.Fatal("restore without content succeeded")
		}
	}
	if after, _ := h.versions.ListVersions("/a.txt"); len(after) != 1 {
		t.Errorf("%d versions after failed restores, want 1", len(after))
	}
	h.wantFile("/a.txt", "live v1")
}

func TestVersionOfTrashedFileCannotBeRestored(t *testing.T) {
	h := newHistory(t)
	h.versioned("/a.txt", "v1")
	list, _ := h.versions.ListVersions("/a.txt")
	h.toTrash("/a.txt")
	if err := h.versions.RestoreVersion(list[0].ID); err == nil {
		t.Fatal("restored a version of a trashed file")
	}
	if _, err := os.Lstat(h.path("/a.txt")); !os.IsNotExist(err) {
		t.Errorf("trashed path was written: %v", err)
	}
}

func TestKeepBothRestoreKeepsDotfileHidden(t *testing.T) {
	h := newHistory(t)
	h.write("/.env", "old")
	id := h.toTrash("/.env")
	h.write("/.env", "new")
	if got, err := h.trash.Restore(id, "keepBoth"); err != nil || got != "/.env (1)" {
		t.Fatalf("restored to %q, %v", got, err)
	}
}

func TestVersioningSkipsLinks(t *testing.T) {
	h := newHistory(t)
	outside := filepath.Join(h.dir, "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, h.path("/l.txt")); err != nil {
		t.Skipf("symlinks not available here: %v", err)
	}
	if err := h.versions.CreateVersion("/l.txt"); err != nil {
		t.Fatal(err)
	}
	h.wantVersions("/l.txt")
}

func TestSearchFindsRestoredAndCopiedFolders(t *testing.T) {
	h := newHistory(t)
	h.write("/dir/deep/needle.txt", "x")
	id := h.toTrash("/dir")
	if _, err := h.trash.Restore(id, ""); err != nil {
		t.Fatal(err)
	}
	h.write("/dest/x", "x")
	if res, err := h.files.Copy(t.Context(), []string{"/dir"}, "/dest"); err != nil || !res[0].Success {
		t.Fatalf("copy: %+v, %v", res, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, total, err := h.search.Search(t.Context(), "needle", 10)
		if err != nil {
			t.Fatal(err)
		}
		if total == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("search found %d, want the restored and the copied file", total)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestScanRemovesOldTempsOnly(t *testing.T) {
	h := newHistory(t)
	idx := h.trash.indexer
	old, fresh, users := "/.onyx-tmp-0123456789abcdef", "/"+storage.TempName(), "/.onyx-tmp-notes"
	for _, p := range []string{old, fresh, users} {
		h.write(p, "x")
	}
	past := time.Now().Add(-time.Hour)
	for _, p := range []string{old, users} {
		if err := os.Chtimes(h.path(p), past, past); err != nil {
			t.Fatal(err)
		}
	}
	idx.scan()
	if _, err := os.Lstat(h.path(old)); err != nil {
		t.Error("removed on first sight")
	}
	idx.scan()
	if _, err := os.Lstat(h.path(old)); !os.IsNotExist(err) {
		t.Errorf("leftover stayed: %v", err)
	}
	for _, p := range []string{fresh, users} {
		if _, err := os.Lstat(h.path(p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

type failingSearchRepo struct{ SearchRepo }

func (failingSearchRepo) SyncBatch([]database.FileEntry) ([]int64, error) {
	return nil, errors.New("busy")
}

func TestFailedScanKeepsIndex(t *testing.T) {
	h := newHistory(t)
	h.write("/needle.txt", "x")
	idx := h.trash.indexer
	idx.scan()
	time.Sleep(1100 * time.Millisecond) // indexed_at has one-second steps
	idx.repo = failingSearchRepo{idx.repo}
	idx.scan()
	if _, total, _ := h.search.Search(t.Context(), "needle", 10); total != 1 {
		t.Errorf("index has %d entries after a failed scan, want 1", total)
	}
}

// writesRepo counts the rows a scan rewrites
type writesRepo struct {
	SearchRepo
	written int
	during  func()
	synced  chan struct{} // gets one per batch, if set
}

func (r *writesRepo) SyncBatch(items []database.FileEntry) ([]int64, error) {
	unchanged, err := r.SearchRepo.SyncBatch(items)
	r.written += len(items) - len(unchanged)
	if r.synced != nil {
		r.synced <- struct{}{}
	}
	return unchanged, err
}

func (r *writesRepo) StaleIDs(olderThan int64, seen func(int64) bool) ([]int64, error) {
	ids, err := r.SearchRepo.StaleIDs(olderThan, seen)
	r.during()
	return ids, err
}

func TestRescanWritesOnlyChanges(t *testing.T) {
	h := newHistory(t)
	for _, p := range []string{"/d/same.txt", "/d/grows.txt", "/d/gone.txt", "/d/back.txt"} {
		h.write(p, "x")
	}
	idx := h.trash.indexer
	idx.scan()
	time.Sleep(1100 * time.Millisecond) // indexed_at has one-second steps

	repo := &writesRepo{SearchRepo: idx.repo, during: func() {}}
	idx.repo = repo
	idx.scan()
	if repo.written != 0 {
		t.Errorf("a scan with nothing new wrote %d rows", repo.written)
	}

	h.write("/d/grows.txt", "longer")
	for _, name := range []string{"gone", "back"} {
		if err := os.Remove(h.path("/d/" + name + ".txt")); err != nil {
			t.Fatal(err)
		}
	}
	// Comes back after the scan listed it as gone
	repo.during = func() { idx.NotifyCreated("/d/back.txt", false, 1, 1) }
	idx.scan()
	for name, want := range map[string]int{"same": 1, "grows": 1, "gone": 0, "back": 1} {
		if _, total, err := h.search.Search(t.Context(), name, 10); err != nil || total != want {
			t.Errorf("search for %s found %d, %v, want %d", name, total, err, want)
		}
	}
	if repo.written == 0 {
		t.Error("the changed file was not written")
	}
}

func TestFolderBackDuringScanStaysIndexed(t *testing.T) {
	h := newHistory(t)
	h.write("/d/kid.txt", "x")
	idx := h.trash.indexer
	idx.scan()
	time.Sleep(1100 * time.Millisecond) // indexed_at has one-second steps
	away := filepath.Join(h.dir, "away")
	if err := os.Rename(h.path("/d"), away); err != nil {
		t.Fatal(err)
	}
	synced := make(chan struct{}, 10)
	idx.repo = &writesRepo{SearchRepo: idx.repo, synced: synced, during: func() {
		if err := os.Rename(away, h.path("/d")); err != nil {
			t.Fatal(err)
		}
		idx.NotifyAdded("/d")
	}}
	idx.scan()
	<-synced // The folder's background walk must end before the database closes
	if _, total, err := h.search.Search(t.Context(), "kid", 10); err != nil || total != 1 {
		t.Errorf("found %d, %v, want the file that came back", total, err)
	}
}

func TestLinkedFolderBookkeepingUsesRealPath(t *testing.T) {
	h := newHistory(t)
	h.write("/real/x", "x")
	h.versioned("/a.txt", "old")
	if err := os.Symlink("real", h.path("/link")); err != nil {
		t.Skipf("symlinks not available here: %v", err)
	}
	if res, err := h.files.Move([]string{"/link"}, "/link"); err != nil || res[0].Success {
		t.Errorf("link moved into its own target: %+v, %v", res, err)
	}
	if res, err := h.files.Move([]string{"/a.txt"}, "/link"); err != nil || !res[0].Success {
		t.Fatalf("move: %+v, %v", res, err)
	}
	h.wantVersions("/real/a.txt", "old")

	settings := NewSettingsService(&stubSettingsRepo{})
	if err := settings.Set(domain.SettingSharesEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	shares := NewShareService(database.NewShareRepo(h.db), settings, h.files)
	link, _, err := shares.Create("/link", true, nil, "")
	if err != nil || link.FilePath != "/real" {
		t.Fatalf("share: %+v, %v, want path /real", link, err)
	}
	if got, err := shares.GetByPath("/link"); err != nil || got == nil {
		t.Errorf("share not found through the link: %v", err)
	}

	if link, _, err := shares.Create("/link/a.txt", false, nil, ""); err != nil || link.FilePath != "/real/a.txt" {
		t.Errorf("share of a file through the link: %+v, %v, want path /real/a.txt", link, err)
	}
	h.write("/real/b.txt", "before")
	if got, err := h.files.CompleteUpload("/link", "b.txt", "replace", uploadSrc(t, "after")); err != nil || got != "/real/b.txt" {
		t.Errorf("replace through the link: %q, %v", got, err)
	}
	h.wantVersions("/real/b.txt", "before")
	if got, err := h.files.CompleteUpload("/link", "new/deep/c.txt", "", uploadSrc(t, "c")); err != nil || got != "/real/new/deep/c.txt" {
		t.Errorf("upload into new folders through the link: %q, %v", got, err)
	}
	if got := h.files.RealPath("/link/b.txt"); got != "/real/b.txt" {
		t.Errorf("RealPath = %q, want /real/b.txt", got)
	}
}

// A share kept under the real path must end or follow when the file is changed through a link
func TestChangesThroughLinkReachShares(t *testing.T) {
	h := newHistory(t)
	for _, n := range []string{"trash", "gone", "name", "move"} {
		h.write("/real/"+n+".txt", n)
	}
	if err := os.Symlink("real", h.path("/link")); err != nil {
		t.Skipf("symlinks not available here: %v", err)
	}
	settings := NewSettingsService(&stubSettingsRepo{})
	if err := settings.Set(domain.SettingSharesEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	repo := database.NewShareRepo(h.db)
	shares := NewShareService(repo, settings, h.files)
	h.files.SetShares(shares)
	h.trash.SetShares(shares)
	for _, n := range []string{"trash", "gone", "name", "move"} {
		if _, err := repo.Create(n, n, "/real/"+n+".txt", false, 1, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := h.files.DeleteToTrash([]string{"/link/trash.txt"}); err != nil || !res[0].Success {
		t.Fatalf("trash: %+v, %v", res, err)
	}
	if res := h.files.Delete([]string{"/link/gone.txt"}, true); !res[0].Success {
		t.Fatalf("delete: %+v", res)
	}
	if err := h.files.Rename("/link/name.txt", "renamed.txt"); err != nil {
		t.Fatal(err)
	}
	if res, err := h.files.Move([]string{"/link/move.txt"}, "/"); err != nil || !res[0].Success {
		t.Fatalf("move: %+v, %v", res, err)
	}
	for p, want := range map[string]bool{
		"/real/trash.txt": false, "/real/gone.txt": false, "/real/name.txt": false, "/real/move.txt": false,
		"/real/renamed.txt": true, "/move.txt": true,
	} {
		if got, err := repo.GetByPath(p); err != nil || (got != nil) != want {
			t.Errorf("share on %s: exists=%v, %v, want %v", p, got != nil, err, want)
		}
	}
	// The link itself, not its target
	if res := h.files.Delete([]string{"/link"}, true); !res[0].Success {
		t.Fatalf("delete link: %+v", res)
	}
	if _, err := os.Stat(h.path("/real/renamed.txt")); err != nil {
		t.Errorf("real folder touched: %v", err)
	}
}
