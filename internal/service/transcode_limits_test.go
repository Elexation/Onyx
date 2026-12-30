package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Elexation/onyx/internal/adapter/media"
)

func newLimitTestService(t *testing.T, slots int) *TranscodeService {
	t.Helper()
	return &TranscodeService{
		cacheRoot:  t.TempDir(),
		sessions:   make(map[string]*TranscodeSession),
		busyDirs:   make(map[string]chan struct{}),
		sema:       make(chan struct{}, slots),
		publicSema: make(chan struct{}, max(slots-1, 1)),
		clientRuns: make(map[string]int),
		stopCh:     make(chan struct{}),
	}
}

// Share visitors filling every public slot must still leave one ffmpeg slot for the admin
func TestPublicTranscodesLeaveAdminSlot(t *testing.T) {
	ts := newLimitTestService(t, 2)
	if err := ts.acquirePublic(context.Background(), "visitor-a"); err != nil {
		t.Fatal(err)
	}
	ts.sema <- struct{}{} // visitor-a's run holds a real slot too

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := ts.acquirePublic(ctx, "visitor-b"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second visitor got a public slot with the public pool full: %v", err)
	}
	if n := ts.clientRuns["visitor-b"]; n != 0 {
		t.Fatalf("a visitor that gave up still counts %d runs", n)
	}
	select {
	case ts.sema <- struct{}{}:
	default:
		t.Fatal("no slot left for the admin while share visitors are transcoding")
	}
}

// A segment left by an older run must not change under a reader when the current run rewrites it
func TestStaleSegmentIsServedFromCopy(t *testing.T) {
	ts := newLimitTestService(t, 2)
	s := &TranscodeSession{hash: "h", dir: t.TempDir(), duration: 600, renditions: make([]media.Rendition, 1), startedAt: time.Now(), runDone: make(chan struct{})}
	ts.sessions["h"] = s
	seg := filepath.Join(s.dir, media.HLSSegmentName(0, 5))
	if err := os.MkdirAll(filepath.Dir(seg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seg, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(seg, old, old); err != nil {
		t.Fatal(err)
	}
	f, err := ts.GetSegment(context.Background(), "h", 0, 5, TranscodeClient{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seg, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(body) != "old" {
		t.Fatalf("read %q, %v, want the old bytes", body, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(seg), "*.tmp")); len(left) != 0 {
		t.Fatalf("copies left behind: %v", left)
	}
}

// A second visitor must not line up behind one already waiting for a slot
func TestVisitorRefusedWhileRunWaitsForSlot(t *testing.T) {
	ts := newLimitTestService(t, 2)
	s := &TranscodeSession{hash: "h", dir: t.TempDir(), duration: 600, renditions: make([]media.Rendition, 1)}
	ts.sessions["h"] = s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slotWait.Store(true)
	if _, err := ts.GetSegment(context.Background(), "h", 0, 5, TranscodeClient{Public: true, Key: "b"}); !errors.Is(err, ErrTranscodeBusy) {
		t.Fatalf("got %v, want ErrTranscodeBusy", err)
	}
}

// The admin opening a video must end a visitor's wait for a slot on it, and not be debounced by that wait
func TestAdminEndsVisitorSlotWait(t *testing.T) {
	ts := newLimitTestService(t, 2)
	ts.publicSema <- struct{}{}
	s := segmentSession(t, ts, 0, 0)
	close(s.runDone)
	visitor := make(chan error, 1)
	go func() {
		_, err := ts.GetSegment(context.Background(), "h", 0, 5, TranscodeClient{Public: true, Key: "visitor"})
		visitor <- err
	}()
	waitUntil(t, s.slotWait.Load)

	// Both real slots taken, so the admin's start stops at its own wait and never runs ffmpeg
	ts.sema <- struct{}{}
	ts.sema <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := ts.GetSegment(ctx, "h", 0, 5, TranscodeClient{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admin got %v, want to reach its own slot wait", err)
	}
	select {
	case err := <-visitor:
		if !errors.Is(err, ErrTranscodeBusy) {
			t.Fatalf("visitor got %v, want ErrTranscodeBusy", err)
		}
	default:
		t.Fatal("visitor is still waiting")
	}
	if n := ts.clientRuns["visitor"]; n != 0 {
		t.Fatalf("visitor still counts %d runs", n)
	}
}

// The init file is asked for first, so that request must revive a dead run and also end a visitor's wait
func TestInitRequestRevivesDeadRun(t *testing.T) {
	ts := newLimitTestService(t, 2)
	ts.publicSema <- struct{}{}
	ts.sema <- struct{}{}
	ts.sema <- struct{}{}
	s := segmentSession(t, ts, 0, 0)
	if err := ts.ResumeWithoutInit(t.Context(), s, 0, TranscodeClient{}); err != nil {
		t.Fatalf("active run: %v", err)
	}
	close(s.runDone)
	visitor := make(chan error, 1)
	go func() {
		visitor <- ts.ResumeWithoutInit(context.Background(), s, 0, TranscodeClient{Public: true, Key: "visitor"})
	}()
	waitUntil(t, s.slotWait.Load)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	// No slot is free, so reaching the admin's own wait shows it tried to start
	if err := ts.ResumeWithoutInit(ctx, s, 0, TranscodeClient{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admin got %v, want to reach its own slot wait", err)
	}
	if err := <-visitor; !errors.Is(err, ErrTranscodeBusy) {
		t.Fatalf("visitor got %v, want ErrTranscodeBusy", err)
	}
}

func TestPublicTranscodesCappedPerClient(t *testing.T) {
	ts := newLimitTestService(t, 8)
	for i := 0; i < maxClientTranscodes; i++ {
		if err := ts.acquirePublic(context.Background(), "visitor-a"); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	if err := ts.acquirePublic(context.Background(), "visitor-a"); !errors.Is(err, ErrTranscodeBusy) {
		t.Fatalf("run past the per-client limit: got %v, want ErrTranscodeBusy", err)
	}
	if err := ts.acquirePublic(context.Background(), "visitor-b"); err != nil {
		t.Fatalf("another client was refused: %v", err)
	}
	ts.releasePublic("visitor-a")
	if err := ts.acquirePublic(context.Background(), "visitor-a"); err != nil {
		t.Fatalf("after one run ended: %v", err)
	}
}

// Only segment requests keep a session alive, and the admin using one takes it off the public list
func TestGetSegmentRefreshesAndClaims(t *testing.T) {
	ts := newLimitTestService(t, 2)
	old := time.Now().Add(-time.Hour)
	s := &TranscodeSession{hash: "h", lastUsed: old, public: true}
	ts.sessions["h"] = s

	ts.GetSegment(context.Background(), "h", 99, 0, TranscodeClient{Public: true, Key: "visitor"})
	if !s.lastUsed.After(old) || !s.public {
		t.Fatalf("visitor segment request: lastUsed refreshed=%v public=%v, want true, true", s.lastUsed.After(old), s.public)
	}
	ts.GetSegment(context.Background(), "h", 99, 0, TranscodeClient{})
	if s.public {
		t.Fatal("admin segment request left the session marked public")
	}
}

func makeCacheDir(t *testing.T, root, hash string, size int, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data000000.m4s"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	master := filepath.Join(dir, "master.m3u8")
	if err := os.WriteFile(master, []byte("#EXTM3U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(master, at, at); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDropIdleSessions(t *testing.T) {
	ts := newLimitTestService(t, 2)
	idleDir := makeCacheDir(t, ts.cacheRoot, "idle", 1, 0)
	activeDir := makeCacheDir(t, ts.cacheRoot, "active", 1, 0)
	ts.sessions["idle"] = &TranscodeSession{hash: "idle", dir: idleDir, lastUsed: time.Now().Add(-idleDropAfter - time.Minute)}
	ts.sessions["active"] = &TranscodeSession{hash: "active", dir: activeDir, lastUsed: time.Now()}

	ts.dropIdleSessions()
	if _, ok := ts.sessions["idle"]; ok {
		t.Fatal("idle session still registered")
	}
	if _, err := os.Stat(idleDir); !os.IsNotExist(err) {
		t.Fatalf("idle session's cache dir left behind: %v", err)
	}
	if _, ok := ts.sessions["active"]; !ok {
		t.Fatal("active session dropped")
	}
}

// Over the limit, unowned dirs go first, then visitor sessions, then admin idle ones; admin active ones stay
func TestEnforceCacheLimitOrder(t *testing.T) {
	ts := newLimitTestService(t, 2)
	const mb = 1 << 20
	now := time.Now()
	makeCacheDir(t, ts.cacheRoot, "orphan-old", 3*mb, time.Hour)
	makeCacheDir(t, ts.cacheRoot, "orphan-young", 2*mb, 0)
	for hash, s := range map[string]*TranscodeSession{
		"public":       {lastUsed: now, public: true},
		"admin-active": {lastUsed: now},
		"admin-idle":   {lastUsed: now.Add(-idleStopAfter - time.Minute)},
	} {
		s.hash, s.dir = hash, makeCacheDir(t, ts.cacheRoot, hash, 3*mb, 0)
		ts.sessions[hash] = s
	}
	ts.SetCacheLimit(7 * mb)

	ts.enforceCacheLimit()
	for hash, wantKept := range map[string]bool{
		"orphan-old":   false,
		"public":       false,
		"admin-idle":   false,
		"orphan-young": true,
		"admin-active": true,
	} {
		_, err := os.Stat(filepath.Join(ts.cacheRoot, hash))
		if kept := err == nil; kept != wantKept {
			t.Errorf("%s kept=%v, want %v", hash, kept, wantKept)
		}
	}
	if _, total := ts.cacheDirSizes(); total > 7*mb {
		t.Fatalf("cache still %d bytes over a %d limit", total, 7*mb)
	}
}

func TestEnforceCacheLimitOff(t *testing.T) {
	ts := newLimitTestService(t, 2)
	makeCacheDir(t, ts.cacheRoot, "orphan-old", 1<<20, time.Hour)
	ts.SetCacheLimit(0)
	ts.enforceCacheLimit()
	if _, err := os.Stat(filepath.Join(ts.cacheRoot, "orphan-old")); err != nil {
		t.Fatalf("limit 0 still deleted cache: %v", err)
	}
}

// A visitor refused a slot must not have stopped the encode it wanted to replace
func TestRefusedVisitorSeekKeepsRunningEncode(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(ts *TranscodeService)
		owner TranscodeClient
	}{
		{"public slots full, admin's encode", func(ts *TranscodeService) { ts.publicSema <- struct{}{} }, TranscodeClient{}},
		{"visitor at its limit, another visitor's encode", func(ts *TranscodeService) { ts.clientRuns["visitor"] = maxClientTranscodes }, TranscodeClient{Public: true, Key: "other"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts := newLimitTestService(t, 2)
			c.setup(ts)
			stopped := false
			done := make(chan struct{})
			s := &TranscodeSession{hash: "h", runDone: done, runClient: c.owner, cancel: func() { stopped = true; close(done) }}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			s.mu.Lock()
			err := ts.startFFmpegLocked(ctx, s, 5, TranscodeClient{Public: true, Key: "visitor"})
			s.mu.Unlock()
			if !errors.Is(err, ErrTranscodeBusy) || stopped {
				t.Fatalf("got %v, encode stopped=%v; want ErrTranscodeBusy with the encode left running", err, stopped)
			}
		})
	}
}

// Replacing its own encode gives the visitor its slot back, so that seek goes ahead
func TestVisitorSeekReplacingOwnEncodeAllowed(t *testing.T) {
	ts := newLimitTestService(t, 2)
	ts.clientRuns["visitor"] = maxClientTranscodes
	ts.publicSema <- struct{}{}
	s := &TranscodeSession{runDone: make(chan struct{}), runClient: TranscodeClient{Public: true, Key: "visitor"}}
	if ts.publicStartRefusedLocked(s, "visitor") {
		t.Fatal("seek replacing the visitor's own encode was refused")
	}
}

// Over the limit, the visitor holding the most cache loses sessions before a quieter one
func TestEnforceCacheLimitTakesFromBiggestVisitor(t *testing.T) {
	ts := newLimitTestService(t, 2)
	const mb = 1 << 20
	now := time.Now()
	for hash, s := range map[string]*TranscodeSession{
		"hog-1": {lastUsed: now.Add(-3 * time.Second)},
		"hog-2": {lastUsed: now.Add(-2 * time.Second)},
		"hog-3": {lastUsed: now.Add(-time.Second)},
		"quiet": {lastUsed: now.Add(-time.Minute)},
	} {
		s.hash, s.public, s.owner = hash, true, "hog"
		if hash == "quiet" {
			s.owner = "quiet"
		}
		s.dir = makeCacheDir(t, ts.cacheRoot, hash, 2*mb, 0)
		ts.sessions[hash] = s
	}
	ts.SetCacheLimit(5 * mb)

	ts.enforceCacheLimit()
	if _, ok := ts.sessions["quiet"]; !ok {
		t.Fatal("evicted the quiet visitor's only session while another visitor held three")
	}
	hogs := 0
	for _, h := range []string{"hog-1", "hog-2", "hog-3"} {
		if _, ok := ts.sessions[h]; ok {
			hogs++
		}
	}
	if hogs != 1 {
		t.Fatalf("%d of the big visitor's sessions kept, want 1", hogs)
	}
}

func segmentSession(t *testing.T, ts *TranscodeService, start, written int) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, media.VariantDir(0)), 0o755); err != nil {
		t.Fatal(err)
	}
	for n := start; n < written; n++ {
		if err := os.WriteFile(filepath.Join(dir, media.HLSSegmentName(0, n)), []byte("seg"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &TranscodeSession{
		hash: "h", dir: dir, duration: 6000, renditions: make([]media.Rendition, 1),
		startSegment: start, written: start, startedAt: time.Now().Add(-restartDebounce - time.Second),
		runDone: make(chan struct{}), cancel: func() {},
	}
	ts.sessions["h"] = s
	return s
}

// The next segment due must wait for the encoder, however far the run has come
func TestGetSegmentDoesNotRestartHealthyRun(t *testing.T) {
	ts := newLimitTestService(t, 2)
	s := segmentSession(t, ts, 0, 40)
	s.startedAt = time.Now().Add(-restartDebounce)
	for n := range 40 {
		// Real segments are written after the run starts
		if err := os.Chtimes(filepath.Join(s.dir, media.HLSSegmentName(0, n)), time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	stopped := false
	s.cancel = func() { stopped = true }
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := ts.GetSegment(ctx, "h", 0, 41, TranscodeClient{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want to be still waiting", err)
	}
	if stopped {
		t.Fatal("healthy encode was stopped")
	}
	started := time.Now()
	f, err := ts.GetSegment(context.Background(), "h", 0, 5, TranscodeClient{})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if d := time.Since(started); d > 80*time.Millisecond {
		t.Errorf("a finished segment took %v", d)
	}
}

func TestVisitorSeekCannotCutOffAdmin(t *testing.T) {
	ts := newLimitTestService(t, 2)
	s := segmentSession(t, ts, 0, 0)
	s.cancel = func() { t.Error("the admin's encode was stopped") }
	s.viewers = map[string]time.Time{"": time.Now()}
	visitor := TranscodeClient{Public: true, Key: "visitor"}
	if _, err := ts.GetSegment(context.Background(), "h", 0, 500, visitor); !errors.Is(err, ErrTranscodeBusy) {
		t.Fatalf("got %v, want ErrTranscodeBusy", err)
	}
}

func TestVisitorSeeksBackOffWhileOthersWatch(t *testing.T) {
	ts := newLimitTestService(t, 2)
	visitor := TranscodeClient{Public: true, Key: "visitor"}
	s := &TranscodeSession{startedAt: time.Now().Add(-restartDebounce), viewers: map[string]time.Time{"visitor": time.Now()}}
	for range 5 {
		if ts.disruptiveSeek(s, visitor) {
			t.Fatal("a lone viewer's seek was refused")
		}
	}
	s.viewers["other"] = time.Now()
	if ts.disruptiveSeek(s, visitor) {
		t.Fatal("first seek refused")
	}
	if !ts.disruptiveSeek(s, visitor) {
		t.Fatal("second seek right after was allowed")
	}
}

// Reopening a video while its old session is being deleted must not lose the new session's files
func TestNewSessionWaitsForOldDirDeletion(t *testing.T) {
	ts := newLimitTestService(t, 2)
	ts.sessions["h"] = &TranscodeSession{hash: "h"}
	ts.mu.Lock()
	ts.unregisterLocked("h")
	ts.mu.Unlock()
	if ts.claimOrphanDir("h") {
		t.Fatal("sweep claimed a dir that is being deleted")
	}
	claimed := make(chan error, 1)
	go func() { claimed <- ts.claimDir(context.Background(), "h") }()
	select {
	case <-claimed:
		t.Fatal("new session did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	ts.releaseDir("h")
	if err := <-claimed; err != nil {
		t.Fatal(err)
	}
}
