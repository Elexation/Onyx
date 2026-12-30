package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Elexation/onyx/internal/adapter/media"
	"github.com/Elexation/onyx/internal/adapter/storage"
)

// Block-and-wait tuning for segment readiness and cache expiry.
const (
	segmentWaitTimeout   = 30 * time.Second
	segmentPollInterval  = 100 * time.Millisecond
	forwardSeekTolerance = 10 // restart if N is this far past what the run has written
	restartDebounce      = 2 * time.Second
	fastFailThreshold    = 3 * time.Second
	slotWaitTimeout      = 10 * time.Second // bounds every wait for a slot, since it holds session.mu
	cacheExpiry          = 24 * time.Hour
	cleanupInterval      = 1 * time.Hour

	// idleStopAfter stops a session's ffmpeg after this long with no
	// segment requests. Hardware encodes finish well inside the window,
	// so in practice only software runs nobody is watching get reaped;
	// the session stays registered and resumes on the next request.
	idleStopAfter     = 5 * time.Minute
	idleCheckInterval = 1 * time.Minute

	// idleDropAfter drops a session nobody has fetched a segment from for this long, cache included
	idleDropAfter = 30 * time.Minute

	// maxClientTranscodes caps ffmpeg runs per public visitor, so one can't take every public slot
	maxClientTranscodes = 2

	// sharedViewWindow is how recently another viewer must have fetched for a visitor's seek to count as disruptive
	sharedViewWindow = 30 * time.Second
	// maxSeekBackoff caps the growing wait between a visitor's disruptive seeks, as doublings of restartDebounce
	maxSeekBackoff = 4

	// youngCacheDir shields new unregistered dirs from the size limit: initSession builds before registering
	youngCacheDir = 10 * time.Minute

	// maxSessions caps the in-memory session map. Without this, a public-share
	// holder iterating an IsDir share over many distinct videos can register
	// one session per file forever (sweepCache only removes inactive on-disk
	// dirs). At the cap, registration evicts the LRU session: cancels its
	// ffmpeg, drains, and removes its cache dir. Active streams update lastUsed
	// on every GetSegment so eviction targets idle sessions first.
	maxSessions = 64

	// maxSourceDuration bounds source duration before transcode. ffprobe trusts
	// the container's declared duration; a malformed source claiming 10^8 s
	// would make writeVariantPlaylist emit ~16M segment lines per variant.
	// 24h covers all realistic legitimate content.
	maxSourceDuration = 24 * time.Hour
)

// ErrSessionNotFound is returned when GetSegment is called with an
// unknown hash (session never started or was evicted).
var ErrSessionNotFound = errors.New("transcode session not found")

// ErrSegmentTimeout is returned when a segment does not appear within
// segmentWaitTimeout. Maps to HTTP 504.
var ErrSegmentTimeout = errors.New("segment not ready")

// ErrTranscodeBusy means no transcode slot is free for this client right now. Maps to HTTP 503.
var ErrTranscodeBusy = errors.New("no transcode slot free for this client")

// errClientAtLimit is ErrTranscodeBusy for a visitor at its own limit, which says nothing about other callers
var errClientAtLimit = fmt.Errorf("%w: too many at once", ErrTranscodeBusy)

// DefaultTranscodeCacheLimit bounds the transcode cache unless ONYX_TRANSCODE_CACHE_MAX says otherwise
const DefaultTranscodeCacheLimit int64 = 20 << 30

// TranscodeClient says who asked: the admin (zero value) or a public share visitor
type TranscodeClient struct {
	Public bool
	Key    string // the visitor's limit key, IPv6 masked to /64
}

// ErrSegmentOutOfRange is returned when a segment number exceeds the
// maximum derived from the source duration. Maps to HTTP 400.
var ErrSegmentOutOfRange = errors.New("segment out of range")

// TranscodeSession holds the state of one active multi-variant
// transcode. Each session produces one set of fMP4 variants ordered
// high-to-low (renditions[0] is the highest rung). Seek restart rewinds
// every variant together: hls.js switches variants independently but
// our ffmpeg always has every rung at the same input timestamp.
type TranscodeSession struct {
	hash       string
	srcKey     string // path+mtime+size+cap, no encoder; one live session per source across encoder flips
	dir        string // absolute path to .cache/transcode/{hash}
	srcPath    string // absolute resolved source path
	duration   float64
	framerate  float64
	renditions []media.Rendition
	hasAudio   bool

	highestRequested atomic.Int64

	slotWait atomic.Bool // a run is waiting for a slot, holding mu
	admin    adminCall

	mu           sync.Mutex
	startSegment int
	cancel       context.CancelFunc
	runDone      chan struct{} // closed when the current ffmpeg goroutine exits
	startedAt    time.Time
	evicted      bool            // set by dropSession; blocks software-fallback respawn
	runClient    TranscodeClient // who started the current run
	software     bool            // the hardware encoder failed on this source
	written      int             // first segment the current run has not written yet
	seekStreak   int             // visitor seeks in a row that cut off someone else's viewing

	// lastUsed is updated under TranscodeService.mu on every GetSegment call,
	// never on a playlist fetch: polling master.m3u8 must not keep a session
	// alive. Eviction, idle drop and the cache limit all go by it.
	lastUsed time.Time
	// public is true while only share visitors have used the session, under TranscodeService.mu
	public bool
	// viewers maps each client's limit key ("" is the admin) to its last segment fetch, under TranscodeService.mu
	viewers map[string]time.Time
	owner   string // limit key of the visitor who started it, for the cache limit's fair share
}

// Hash returns the content hash used as the session's cache key.
func (s *TranscodeSession) Hash() string { return s.hash }

// Dir returns the absolute path to the session's cache directory.
// Contains master.m3u8 and one stream_{N}/ subdirectory per variant
// (init segment per media.HLSInitName, data{NNNNNN}.m4s, playlist.m3u8).
func (s *TranscodeSession) Dir() string { return s.dir }

// VariantCount returns the number of ABR variants in this session.
func (s *TranscodeSession) VariantCount() int { return len(s.renditions) }

// TranscodeService serves HLS fMP4 transcodes; an encoder flip reuses the live session on purpose
type TranscodeService struct {
	storage   *storage.LocalStorage
	probe     *ProbeService
	ffmpeg    *media.FFmpeg
	dataDir   string
	realRoot  string
	cacheRoot string

	encoderMu   sync.RWMutex
	encoder     media.Encoder
	hwaccelPref string
	maxHeight   int

	mu       sync.Mutex
	sessions map[string]*TranscodeSession
	// busyDirs holds the cache dirs being built or deleted; a new session waits for its dir
	busyDirs map[string]chan struct{}
	sema     chan struct{}
	// publicSema holds one slot fewer than sema, so share visitors never take the admin's last one
	publicSema chan struct{}
	clientRuns map[string]int // public ffmpeg runs per visitor key, under mu
	cacheLimit atomic.Int64   // bytes; 0 is unlimited

	initFlight sync.Map // hash → *transcodeInflight

	reprobing atomic.Bool
	verifying atomic.Bool
	// probeHW lists the working hardware encoders
	probeHW func(context.Context) media.Probe

	stopCh chan struct{}
	wg     sync.WaitGroup
}

type transcodeInflight struct {
	done     chan struct{}
	building *TranscodeSession // set from the start; session only once it is ready
	session  *TranscodeSession
	err      error
}

// adminCall lets the admin end a visitor's slot wait on the same video
type adminCall struct {
	mu      sync.Mutex
	waiting int
	arrived chan struct{} // closed while the admin waits
}

// enter marks the admin as waiting until the returned func runs
func (a *adminCall) enter() (leave func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.arrived == nil {
		a.arrived = make(chan struct{})
	}
	if a.waiting++; a.waiting == 1 {
		close(a.arrived)
	}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.waiting--; a.waiting == 0 {
			a.arrived = make(chan struct{})
		}
	}
}

// arrival returns a channel closed once the admin is waiting
func (a *adminCall) arrival() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.arrived == nil {
		a.arrived = make(chan struct{})
	}
	return a.arrived
}

// NewTranscodeService resolves dataDir to an absolute, symlink-free
// path, creates the cache root, selects the encoder from the startup
// hwaccel probe, and launches the periodic cache cleanup goroutine.
func NewTranscodeService(s *storage.LocalStorage, probe *ProbeService, dataDir, cacheDir string, hwProbe media.Probe, hwaccelPref string, maxHeight int) (*TranscodeService, error) {
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("abs data dir: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absDataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	cacheRoot := filepath.Join(cacheDir, "transcode")
	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create transcode cache: %w", err)
	}
	// At least one slot for visitors and one only the admin can take
	limit := max(runtime.NumCPU()/2, 2)
	absCacheRoot, err := filepath.Abs(cacheRoot)
	if err != nil {
		return nil, fmt.Errorf("abs cache root: %w", err)
	}
	encoder := hwProbe.Select(hwaccelPref)
	slog.Info("transcode service: encoder selected",
		"encoder", encoder,
		"max_height", maxHeight,
	)
	ts := &TranscodeService{
		storage:     s,
		probe:       probe,
		ffmpeg:      media.Detect(),
		dataDir:     absDataDir,
		realRoot:    realRoot,
		cacheRoot:   absCacheRoot,
		encoder:     encoder,
		hwaccelPref: hwaccelPref,
		maxHeight:   maxHeight,
		sessions:    make(map[string]*TranscodeSession),
		busyDirs:    make(map[string]chan struct{}),
		sema:        make(chan struct{}, limit),
		publicSema:  make(chan struct{}, limit-1),
		clientRuns:  make(map[string]int),
		stopCh:      make(chan struct{}),
	}
	ts.probeHW = func(ctx context.Context) media.Probe { return media.RunProbe(ctx, ts.ffmpeg, true) }
	ts.cacheLimit.Store(DefaultTranscodeCacheLimit)
	ts.wg.Add(1)
	go ts.cleanupLoop()

	if ts.shouldReprobe() {
		ts.reprobing.Store(true)
		ts.wg.Add(1)
		go ts.reprobeLoop()
	}

	return ts, nil
}

// HasFFmpeg reports whether the ffmpeg binary is available.
func (ts *TranscodeService) HasFFmpeg() bool { return ts.ffmpeg.Available() }

// Encoder returns the encoder currently selected for transcoding.
// Thread-safe; may change during the re-probe window.
func (ts *TranscodeService) Encoder() media.Encoder {
	ts.encoderMu.RLock()
	defer ts.encoderMu.RUnlock()
	return ts.encoder
}

// Ensure resolves relPath, starts a session if one does not exist yet,
// and returns it after master and per-variant playlists are written.
// Concurrent callers for the same file coalesce via single-flight.
func (ts *TranscodeService) Ensure(ctx context.Context, relPath string, client TranscodeClient) (*TranscodeSession, error) {
	if !ts.ffmpeg.Available() {
		return nil, fmt.Errorf("ffmpeg not available")
	}

	stat, err := ts.storage.Stat(relPath)
	if err != nil {
		return nil, err
	}
	if stat.IsDir {
		return nil, fmt.Errorf("not a file")
	}

	absPath, err := ts.resolveSafePath(relPath)
	if err != nil {
		return nil, err
	}

	info, err := ts.probe.Probe(ctx, relPath)
	if err != nil {
		return nil, fmt.Errorf("probe: %w", err)
	}
	if info.Duration <= 0 || math.IsNaN(info.Duration) || math.IsInf(info.Duration, 0) {
		return nil, fmt.Errorf("unknown duration")
	}
	if info.Duration > maxSourceDuration.Seconds() {
		return nil, fmt.Errorf("source duration exceeds limit")
	}
	if info.Height <= 0 {
		return nil, fmt.Errorf("unknown height")
	}
	if info.Width <= 0 {
		return nil, fmt.Errorf("unknown width")
	}

	encoder := ts.Encoder()
	rungs := media.SelectRungs(info.Height, ts.maxHeight)
	hash := sessionKey(absPath, relPath, stat.ModTime, stat.Size, ts.maxHeight, encoder)
	srcKey := sessionKey(absPath, relPath, stat.ModTime, stat.Size, ts.maxHeight, "")

	ts.mu.Lock()
	if existing := ts.findSessionLocked(hash, srcKey); existing != nil {
		claimLocked(existing, client)
		ts.mu.Unlock()
		return existing, nil
	}
	ts.mu.Unlock()

	// single-flight on source identity, not hash: an encoder flip between
	// two concurrent Ensures must not race two sessions for one file
	entry := &transcodeInflight{done: make(chan struct{}), building: &TranscodeSession{
		hash:       hash,
		srcKey:     srcKey,
		dir:        filepath.Join(ts.cacheRoot, hash),
		srcPath:    absPath,
		duration:   info.Duration,
		framerate:  info.Framerate,
		renditions: rungs,
		hasAudio:   info.HasAudio,
		public:     client.Public,
		owner:      client.Key,
	}}
	if existing, loaded := ts.initFlight.LoadOrStore(srcKey, entry); loaded {
		e := existing.(*transcodeInflight)
		if !client.Public {
			defer e.building.admin.enter()()
		}
		select {
		case <-e.done:
			// Leader refused for its own limit or left? That says nothing about this caller. Nor does a full public
			// pool about the admin; visitors would only wait in line behind each other.
			busyRetry := errors.Is(e.err, errClientAtLimit) || (!client.Public && errors.Is(e.err, ErrTranscodeBusy))
			if busyRetry || errors.Is(e.err, context.Canceled) || errors.Is(e.err, context.DeadlineExceeded) {
				if ctx.Err() == nil {
					return ts.Ensure(ctx, relPath, client)
				}
			}
			if e.session != nil {
				ts.mu.Lock()
				claimLocked(e.session, client)
				ts.mu.Unlock()
			}
			return e.session, e.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	defer func() {
		ts.initFlight.CompareAndDelete(srcKey, entry)
		close(entry.done)
	}()

	ts.mu.Lock()
	if existing := ts.findSessionLocked(hash, srcKey); existing != nil {
		claimLocked(existing, client)
		ts.mu.Unlock()
		entry.session = existing
		return existing, nil
	}
	ts.mu.Unlock()

	session, err := ts.initSession(ctx, entry.building, relPath, info, client)
	entry.session = session
	entry.err = err
	if err != nil {
		return nil, err
	}

	slog.Info("transcode session started",
		"hash", hash,
		"path", relPath,
		"duration", info.Duration,
		"source_height", info.Height,
		"rungs", len(rungs),
		"encoder", encoder,
	)
	return session, nil
}

// findSessionLocked returns the session for hash, or a live session for the
// same source registered under a different encoder key; a mid-play encoder
// flip must reuse the running session, not start a duplicate transcode.
// Caller holds ts.mu.
func (ts *TranscodeService) findSessionLocked(hash, srcKey string) *TranscodeSession {
	if s, ok := ts.sessions[hash]; ok {
		return s
	}
	for _, s := range ts.sessions {
		if s.srcKey == srcKey {
			return s
		}
	}
	return nil
}

// claimLocked hands a session to the admin once the admin uses it. Caller holds ts.mu.
func claimLocked(s *TranscodeSession, client TranscodeClient) {
	if !client.Public {
		s.public = false
	}
}

// initSession creates directories, writes playlists, starts ffmpeg, and
// registers the session. Called only by the single-flight winner.
func (ts *TranscodeService) initSession(ctx context.Context, session *TranscodeSession, relPath string, info *media.ProbeInfo, client TranscodeClient) (*TranscodeSession, error) {
	// Refuse before building anything, so refused requests leave no cache dirs
	if client.Public && ts.clientAtLimit(client.Key) {
		return nil, errClientAtLimit
	}
	hash, sessionDir, rungs := session.hash, session.dir, session.renditions
	if err := ts.claimDir(ctx, hash); err != nil {
		return nil, err
	}
	defer ts.releaseDir(hash)
	// stale segments from a killed prior run don't match a fresh run's timeline
	if err := os.RemoveAll(sessionDir); err != nil {
		return nil, fmt.Errorf("clear session dir: %w", err)
	}
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, fmt.Errorf("create session dir: %w", err)
	}
	for v := range rungs {
		if err := os.MkdirAll(filepath.Join(sessionDir, media.VariantDir(v)), 0o755); err != nil {
			return nil, fmt.Errorf("create variant dir: %w", err)
		}
	}

	if err := writeMasterPlaylist(sessionDir, info, relPath, rungs); err != nil {
		return nil, fmt.Errorf("write master: %w", err)
	}
	for v, r := range rungs {
		if err := writeVariantPlaylist(sessionDir, info.Duration, relPath, v, r); err != nil {
			return nil, fmt.Errorf("write variant playlist: %w", err)
		}
	}

	session.mu.Lock()
	if err := ts.startFFmpegLocked(ctx, session, 0, client); err != nil {
		session.mu.Unlock()
		os.RemoveAll(sessionDir)
		return nil, err
	}
	session.mu.Unlock()

	ts.evictIfOverCap()

	ts.mu.Lock()
	session.lastUsed = time.Now()
	ts.sessions[hash] = session
	ts.mu.Unlock()

	return session, nil
}

// evictIfOverCap removes the LRU session when the in-memory map is at or
// over maxSessions. The evicted session's ffmpeg is cancelled and drained,
// then its on-disk cache directory is removed. Active streams update
// lastUsed on every GetSegment, so eviction targets idle sessions first.
//
// Mutex order: ts.mu acquired and released first to pick + remove the
// candidate, then the evicted session.mu is taken to drain ffmpeg outside
// ts.mu. Holding ts.mu across <-runDone would block all other session
// creation/access.
func (ts *TranscodeService) evictIfOverCap() {
	ts.mu.Lock()
	if len(ts.sessions) < maxSessions {
		ts.mu.Unlock()
		return
	}
	var (
		oldestHash string
		oldest     *TranscodeSession
	)
	for h, s := range ts.sessions {
		if oldest == nil || s.lastUsed.Before(oldest.lastUsed) {
			oldestHash = h
			oldest = s
		}
	}
	if oldest == nil {
		ts.mu.Unlock()
		return
	}
	ts.unregisterLocked(oldestHash)
	ts.mu.Unlock()

	ts.dropSession(oldest, "LRU session evicted")
}

// claimDir waits until no one is building or deleting hash's cache dir, then marks it busy
func (ts *TranscodeService) claimDir(ctx context.Context, hash string) error {
	for {
		ts.mu.Lock()
		busy, ok := ts.busyDirs[hash]
		if !ok {
			ts.busyDirs[hash] = make(chan struct{})
			ts.mu.Unlock()
			return nil
		}
		ts.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (ts *TranscodeService) releaseDir(hash string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if busy, ok := ts.busyDirs[hash]; ok {
		close(busy)
		delete(ts.busyDirs, hash)
	}
}

// claimOrphanDir marks hash's dir busy if no session owns it. False otherwise.
func (ts *TranscodeService) claimOrphanDir(hash string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if _, ok := ts.sessions[hash]; ok {
		return false
	}
	if _, ok := ts.busyDirs[hash]; ok {
		return false
	}
	ts.busyDirs[hash] = make(chan struct{})
	return true
}

// unregisterLocked takes a session off the map and keeps its dir busy until dropSession is done. Caller holds ts.mu.
func (ts *TranscodeService) unregisterLocked(hash string) {
	delete(ts.sessions, hash)
	if _, ok := ts.busyDirs[hash]; !ok {
		ts.busyDirs[hash] = make(chan struct{})
	}
}

// dropSession stops an already-unregistered session's ffmpeg, waits for it, then deletes its cache dir
func (ts *TranscodeService) dropSession(s *TranscodeSession, reason string) {
	defer ts.releaseDir(s.hash)
	s.mu.Lock()
	s.evicted = true
	cancel := s.cancel
	done := s.runDone
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if err := os.RemoveAll(s.dir); err != nil {
		slog.Warn("transcode evict: remove failed", "hash", s.hash, "error", err)
	} else {
		slog.Info("transcode evict: "+reason, "hash", s.hash)
	}
}

// clientAtLimit reports whether a public visitor already holds maxClientTranscodes runs
func (ts *TranscodeService) clientAtLimit(key string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.clientRuns[key] >= maxClientTranscodes
}

// acquirePublic takes a public slot for key. ErrTranscodeBusy if key is at its limit.
func (ts *TranscodeService) acquirePublic(ctx context.Context, key string) error {
	ts.mu.Lock()
	if ts.clientRuns[key] >= maxClientTranscodes {
		ts.mu.Unlock()
		return errClientAtLimit
	}
	// Counted while waiting too, so queued requests can't pile up past the limit
	ts.clientRuns[key]++
	ts.mu.Unlock()
	select {
	case ts.publicSema <- struct{}{}:
		return nil
	case <-ctx.Done():
		ts.releaseClient(key)
		return ctx.Err()
	}
}

func (ts *TranscodeService) releasePublic(key string) {
	<-ts.publicSema
	ts.releaseClient(key)
}

func (ts *TranscodeService) releaseClient(key string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.clientRuns[key]--; ts.clientRuns[key] <= 0 {
		delete(ts.clientRuns, key)
	}
}

// SessionDir returns the absolute cache directory for the given hash,
// or empty string if no session exists.
func (ts *TranscodeService) SessionDir(hash string) string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if s, ok := ts.sessions[hash]; ok {
		return s.dir
	}
	return ""
}

// lockFor takes s.mu. The admin ends a visitor's slot wait instead of sitting it out.
func (s *TranscodeSession) lockFor(client TranscodeClient) {
	if !client.Public {
		defer s.admin.enter()()
	}
	s.mu.Lock()
}

// ResumeWithoutInit restarts a session whose run ended before writing variant's init file. Players ask for that
// file first, so nothing else would. No-op while a run is active.
func (ts *TranscodeService) ResumeWithoutInit(ctx context.Context, session *TranscodeSession, variant int, client TranscodeClient) error {
	missing := func() bool {
		_, err := os.Stat(filepath.Join(session.dir, media.HLSInitName(variant, len(session.renditions))))
		return err != nil
	}
	if !missing() {
		return nil
	}
	if client.Public && session.slotWait.Load() {
		return ErrTranscodeBusy
	}
	session.lockFor(client)
	defer session.mu.Unlock()
	if session.evicted {
		return ErrTranscodeBusy
	}
	select {
	case <-session.runDone:
	default:
		return nil
	}
	if !missing() {
		return nil
	}
	if time.Since(session.startedAt) < restartDebounce {
		return ErrTranscodeBusy
	}
	return ts.startFFmpegLocked(ctx, session, session.startSegment, client)
}

// GetSegment opens segment N of variant V for the given hash; the caller
// closes it. Blocks up to segmentWaitTimeout waiting for the file to
// appear, triggering a seek restart first if N falls outside the
// transcode window currently in progress. Seek restart rewinds every
// variant together.
func (ts *TranscodeService) GetSegment(ctx context.Context, hash string, variant, segNum int, client TranscodeClient) (io.ReadSeekCloser, error) {
	ts.mu.Lock()
	session, ok := ts.sessions[hash]
	if ok {
		session.lastUsed = time.Now()
		claimLocked(session, client)
		if session.viewers == nil {
			session.viewers = make(map[string]time.Time)
		}
		session.viewers[client.Key] = session.lastUsed
	}
	ts.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	if variant < 0 || variant >= len(session.renditions) {
		return nil, fmt.Errorf("variant %d out of range", variant)
	}
	maxSeg := int(math.Ceil(session.duration / float64(media.HLSSegmentSeconds)))
	if segNum >= maxSeg {
		return nil, ErrSegmentOutOfRange
	}

	if int64(segNum) > session.highestRequested.Load() {
		session.highestRequested.Store(int64(segNum))
	}

	segPath := filepath.Join(session.dir, media.HLSSegmentName(variant, segNum))
	// Visitors queued on mu would each wait out the slot timeout in turn
	if client.Public && session.slotWait.Load() {
		return nil, ErrTranscodeBusy
	}
	session.lockFor(client)
	if session.evicted {
		session.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	// a segment missing on disk while no ffmpeg is running (idle stop,
	// crashed run) never appears without a restart, even inside the window
	runExited := false
	if session.runDone != nil {
		select {
		case <-session.runDone:
			runExited = true
		default:
		}
	}
	session.advanceWritten(variant)
	// Only the segment being written right now can be incomplete; watch its size below
	if runExited || segNum < session.written-1 {
		if f, err := openSegment(segPath); err == nil {
			session.mu.Unlock()
			return f, nil
		}
	} else if !session.fresh(segPath) {
		// The current run will overwrite an older run's file, maybe while it is being sent
		if f, err := copySegment(segPath); err == nil {
			if !session.fresh(segPath) {
				session.mu.Unlock()
				return f, nil
			}
			f.Close()
		}
	}
	needRestart := segNum < session.startSegment || segNum > session.written+forwardSeekTolerance || runExited
	if needRestart {
		if client.Public && !runExited && ts.disruptiveSeek(session, client) {
			session.mu.Unlock()
			slog.Info("security_event", "event", "transcode_seek_refused", "hash", hash, "seg", segNum)
			return nil, ErrTranscodeBusy
		}
		// Debounce: if the current ffmpeg just started, refuse the restart
		// rather than killing and respawning it. Prevents out-of-window
		// segment requests from churning ffmpeg at an attacker's request rate
		// and gives the current run a chance to produce output. Returns the
		// transient 504 error so hls.js retries with backoff and legitimate
		// seeks converge once the debounce window expires.
		if !session.startedAt.IsZero() && time.Since(session.startedAt) < restartDebounce {
			session.mu.Unlock()
			slog.Info("security_event", "event", "transcode_restart_debounced", "hash", hash, "seg", segNum)
			return nil, ErrSegmentTimeout
		}
		if err := ts.startFFmpegLocked(ctx, session, segNum, client); err != nil {
			session.mu.Unlock()
			return nil, fmt.Errorf("seek restart: %w", err)
		}
	}
	session.mu.Unlock()

	deadline := time.Now().Add(segmentWaitTimeout)
	ticker := time.NewTicker(segmentPollInterval)
	defer ticker.Stop()
	var lastSize int64 = -1
	for {
		if info, err := os.Stat(segPath); err == nil && info.Size() > 0 {
			if info.Size() == lastSize {
				if f, err := openSegment(segPath); err == nil {
					return f, nil
				}
			}
			lastSize = info.Size()
		}
		if time.Now().After(deadline) {
			return nil, ErrSegmentTimeout
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// openSegment opens a segment file. Error if missing or empty.
func openSegment(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || info.Size() == 0 {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}

// segmentCopy is a private copy of a segment, deleted on Close
type segmentCopy struct{ *os.File }

func (c segmentCopy) Close() error {
	err := c.File.Close()
	os.Remove(c.Name())
	return err
}

// copySegment copies a segment to a temp file beside it, rewound for reading. Error if missing or empty.
func copySegment(path string) (io.ReadSeekCloser, error) {
	src, err := openSegment(path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), "serve-*.tmp")
	if err != nil {
		return nil, err
	}
	c := segmentCopy{tmp}
	if _, err = io.Copy(tmp, src); err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// advanceWritten moves written past the segments the current run has produced. Older runs' leftovers don't count.
// Caller holds s.mu.
func (s *TranscodeSession) advanceWritten(variant int) {
	for s.fresh(filepath.Join(s.dir, media.HLSSegmentName(variant, s.written))) {
		s.written++
	}
}

// fresh reports whether the current run wrote the file at path. False if missing.
func (s *TranscodeSession) fresh(path string) bool {
	info, err := os.Stat(path)
	// File times are coarser than the clock
	return err == nil && !info.ModTime().Before(s.startedAt.Add(-time.Second))
}

// disruptiveSeek reports whether to refuse a visitor's seek because it would cut off what others are watching. The
// admin's viewing always wins; between visitors, repeated seeks wait longer each time. Caller holds s.mu.
func (ts *TranscodeService) disruptiveSeek(s *TranscodeSession, client TranscodeClient) bool {
	now := time.Now()
	adminWatching, othersWatching := false, false
	ts.mu.Lock()
	for key, at := range s.viewers {
		if now.Sub(at) > sharedViewWindow {
			delete(s.viewers, key)
		} else if key == "" {
			adminWatching = true
		} else if key != client.Key {
			othersWatching = true
		}
	}
	ts.mu.Unlock()
	if adminWatching {
		return true
	}
	if !othersWatching {
		s.seekStreak = 0
		return false
	}
	if now.Sub(s.startedAt) < restartDebounce<<min(s.seekStreak, maxSeekBackoff) {
		return true
	}
	s.seekStreak++
	return false
}

// Shutdown cancels the cleanup loop and every active session's ffmpeg,
// blocking until each has fully exited.
func (ts *TranscodeService) Shutdown() {
	close(ts.stopCh)
	ts.mu.Lock()
	sessions := make([]*TranscodeSession, 0, len(ts.sessions))
	for _, s := range ts.sessions {
		sessions = append(sessions, s)
	}
	ts.mu.Unlock()

	for _, s := range sessions {
		s.mu.Lock()
		cancel := s.cancel
		done := s.runDone
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	}
	ts.wg.Wait()
}

// startFFmpegLocked kills the current ffmpeg if any, then starts a new
// one from fromSegment. Caller must hold session.mu. ctx bounds only the
// concurrency-slot wait; the spawned ffmpeg runs under its own context
// since it must outlive the caller's request.
func (ts *TranscodeService) startFFmpegLocked(ctx context.Context, s *TranscodeSession, fromSegment int, client TranscodeClient) error {
	// Refuse a visitor before stopping the current run, so a refused seek can't leave the session with no encode
	if client.Public && ts.publicStartRefusedLocked(s, client.Key) {
		return ErrTranscodeBusy
	}
	parent := ctx
	ctx, cancelWait := context.WithTimeout(ctx, slotWaitTimeout)
	defer cancelWait()
	// Giving up on a slot is "busy, try again", unless the caller itself left
	waitErr := func(err error) error {
		if parent.Err() != nil {
			return err
		}
		// Gave way to the admin? The admin's own start must not be debounced.
		if errors.Is(err, context.Canceled) {
			s.startedAt = time.Time{}
		}
		return ErrTranscodeBusy
	}
	s.startedAt = time.Now()
	if s.cancel != nil {
		s.cancel()
	}
	if s.runDone != nil {
		<-s.runDone
		ts.trimPartialTail(s)
	}

	s.slotWait.Store(true)
	defer s.slotWait.Store(false)
	// Public runs take a public slot first, so one sema slot always stays free for the admin
	if client.Public {
		arrived := s.admin.arrival()
		go func() {
			select {
			case <-arrived:
				cancelWait()
			case <-ctx.Done():
			}
		}()
		if err := ts.acquirePublic(ctx, client.Key); err != nil {
			if errors.Is(err, ErrTranscodeBusy) {
				return err
			}
			return waitErr(err)
		}
	}
	release := func() {
		<-ts.sema
		if client.Public {
			ts.releasePublic(client.Key)
		}
	}

	select {
	case ts.sema <- struct{}{}:
	default:
		slog.Info("transcode: waiting for concurrency slot", "hash", s.hash)
		select {
		case ts.sema <- struct{}{}:
		case <-ctx.Done():
			if client.Public {
				ts.releasePublic(client.Key)
			}
			return waitErr(ctx.Err())
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	enc := ts.Encoder()
	if s.software {
		enc = media.EncoderSoftware
	}
	cmd, err := ts.ffmpeg.BuildHLSCommand(runCtx, media.HLSOptions{
		SrcPath:      s.srcPath,
		OutDir:       s.dir,
		StartSegment: fromSegment,
		Encoder:      enc,
		Renditions:   s.renditions,
		HasAudio:     s.hasAudio,
		Framerate:    s.framerate,
	})
	if err != nil {
		cancel()
		release()
		return err
	}

	stderrBuf := &boundedBuffer{max: 8192}
	cmd.Stderr = stderrBuf
	if err := cmd.Start(); err != nil {
		cancel()
		release()
		return err
	}

	done := make(chan struct{})
	s.cancel = cancel
	s.runDone = done
	s.startSegment = fromSegment
	s.written = fromSegment
	s.runClient = client

	go ts.waitFFmpeg(runCtx, cmd, s, done, fromSegment, stderrBuf, enc, client)

	return nil
}

// waitFFmpeg reaps the process, releases the semaphore slot, and (when
// the process failed under a hardware encoder) retries this session in
// software and checks in the background whether the encoder still works.
func (ts *TranscodeService) waitFFmpeg(runCtx context.Context, cmd *exec.Cmd, s *TranscodeSession, done chan struct{}, fromSegment int, stderrBuf *boundedBuffer, encoder media.Encoder, client TranscodeClient) {
	startTime := s.startedAt
	err := cmd.Wait()
	// Release before close(done): a restart waiting on done must see this run's slots free
	<-ts.sema
	if client.Public {
		ts.releasePublic(client.Key)
	}

	// a CommandContext kill surfaces as *ExitError ("signal: killed"), never
	// context.Canceled; runCtx is the only reliable intentional-kill signal.
	// Misreading a seek-restart kill as a failure would flip the encoder to
	// software on every restart under a hardware encoder.
	if err != nil && runCtx.Err() == nil {
		stderr := ts.redactPaths(stderrBuf.String())
		elapsed := time.Since(startTime)

		if encoder != media.EncoderSoftware {
			if elapsed < fastFailThreshold {
				slog.Warn("ffmpeg GPU encoder fast failure, falling back to software",
					"hash", s.hash,
					"from_segment", fromSegment,
					"elapsed", elapsed,
					"encoder", encoder,
					"stderr", stderr,
				)
			} else {
				slog.Warn("ffmpeg GPU encoder failed mid-transcode, falling back to software",
					"hash", s.hash,
					"from_segment", fromSegment,
					"elapsed", elapsed,
					"encoder", encoder,
					"stderr", stderr,
				)
			}
			// Order is load-bearing. verifyEncoder's wg.Add must precede
			// close(done): Shutdown unblocks from <-done and reaches wg.Wait,
			// so an Add after the close races a returned Wait (panic).
			// close(done) must precede retryWithSoftware: a concurrent
			// seek-restart holds s.mu inside startFFmpegLocked waiting on
			// <-s.runDone (this done): taking s.mu before closing deadlocks.
			ts.verifyEncoder(encoder)
			close(done)
			ts.retryWithSoftware(s, done, fromSegment, client)
			return
		}

		if exitErr, ok := err.(*exec.ExitError); ok {
			slog.Warn("ffmpeg exited with error",
				"hash", s.hash,
				"from_segment", fromSegment,
				"exit_code", exitErr.ExitCode(),
				"stderr", stderr,
			)
		} else {
			slog.Warn("ffmpeg wait error", "hash", s.hash, "error", err, "stderr", stderr)
		}
		close(done)
		return
	}

	if runCtx.Err() != nil {
		slog.Debug("ffmpeg canceled", "hash", s.hash, "from_segment", fromSegment)
	} else {
		slog.Debug("ffmpeg finished", "hash", s.hash, "from_segment", fromSegment)
	}
	close(done)
}

// retryWithSoftware attempts to restart ffmpeg with the software encoder
// for a session whose hardware-encoder run failed. oldDone is the
// already-closed done channel from the failed run, used to detect whether
// a concurrent restart already happened.
func (ts *TranscodeService) retryWithSoftware(s *TranscodeSession, oldDone chan struct{}, fromSegment int, client TranscodeClient) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Bail once shutdown has begun: Shutdown may have already snapshotted
	// this session's cancel/runDone, so a process spawned now would never
	// be cancelled or waited on. stopCh closes before Shutdown takes s.mu,
	// so this check under s.mu cannot miss it.
	select {
	case <-ts.stopCh:
		return
	default:
	}

	// Bail if the session was evicted: a process spawned now would write
	// into a cache dir eviction is concurrently removing, with no owner
	// left to cancel it.
	if s.evicted {
		return
	}

	if s.runDone != oldDone {
		return
	}

	s.software = true
	if err := ts.startFFmpegLocked(context.Background(), s, fromSegment, client); err != nil {
		slog.Error("ffmpeg software fallback retry failed",
			"hash", s.hash,
			"from_segment", fromSegment,
			"error", err,
		)
	} else {
		slog.Info("ffmpeg software fallback retry started",
			"hash", s.hash,
			"from_segment", fromSegment,
		)
	}
}

// verifyEncoder tests a hardware encoder that failed on one source, and moves everyone to software only if it is
// really broken. One bad video must not slow down every other one.
func (ts *TranscodeService) verifyEncoder(enc media.Encoder) {
	if !ts.verifying.CompareAndSwap(false, true) {
		return
	}
	ts.wg.Add(1)
	go func() {
		defer ts.wg.Done()
		defer ts.verifying.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		go func() {
			select {
			case <-ts.stopCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		probe := ts.probeHW(ctx)
		if ctx.Err() != nil || slices.Contains(probe.Available, enc) || ts.Encoder() != enc {
			return
		}
		slog.Warn("hardware encoder no longer works, using software", "encoder", enc)
		ts.setEncoder(media.EncoderSoftware)
		ts.triggerReprobe()
	}()
}

// triggerReprobe starts a new reprobeLoop goroutine if one is not
// already running and the current configuration warrants re-probing.
func (ts *TranscodeService) triggerReprobe() {
	if !ts.shouldReprobe() {
		return
	}
	select {
	case <-ts.stopCh:
		return
	default:
	}
	if !ts.reprobing.CompareAndSwap(false, true) {
		return
	}
	ts.wg.Add(1)
	go ts.reprobeLoop()
}

// redactPaths replaces the data-dir absolute prefix with a placeholder so
// ffmpeg stderr strings can be logged without leaking deployment layout to
// log readers (SIEM forwarders, host-mounted Docker log volumes, etc.).
func (ts *TranscodeService) redactPaths(s string) string {
	if s == "" {
		return s
	}
	if ts.realRoot != "" {
		s = strings.ReplaceAll(s, ts.realRoot, "<dataDir>")
	}
	if ts.dataDir != "" && ts.dataDir != ts.realRoot {
		s = strings.ReplaceAll(s, ts.dataDir, "<dataDir>")
	}
	return s
}

// boundedBuffer captures at most max bytes of ffmpeg stderr for
// diagnostic logging; further writes are silently dropped.
type boundedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.max - len(b.buf)
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf = append(b.buf, p[:remaining]...)
	} else {
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimRight(string(b.buf), "\r\n")
}

// resolveSafePath mirrors ProbeService.resolveSafePath: validates
// relPath via storage.Stat, cleans it, and returns the symlink-resolved
// absolute path confined to the data directory.
func (ts *TranscodeService) resolveSafePath(relPath string) (string, error) {
	if _, err := ts.storage.Stat(relPath); err != nil {
		return "", err
	}
	clean := strings.TrimLeft(relPath, "/")
	clean = filepath.Clean(filepath.FromSlash(clean))
	if clean == ".." || strings.HasPrefix(clean, string(filepath.Separator)+"..") || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == "." {
		return "", errors.New("invalid path")
	}
	osPath := filepath.Join(ts.dataDir, filepath.FromSlash(clean))
	resolved, err := filepath.EvalSymlinks(osPath)
	if err != nil {
		return "", err
	}
	root := ts.realRoot + string(filepath.Separator)
	if resolved != ts.realRoot && !strings.HasPrefix(resolved, root) {
		return "", errors.New("path escapes data directory")
	}
	return resolved, nil
}

// sessionKey includes relPath: playlists embed it, so two aliases of one file can't share
func sessionKey(absPath, relPath string, mtime, size int64, cap int, encoder media.Encoder) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%d\n%d\n%d\n%s", absPath, relPath, mtime, size, cap, encoder)
	return hex.EncodeToString(h.Sum(nil))
}

// buildStreamURL joins an API prefix with relPath, URL-escaping each
// path segment so spaces and non-ASCII characters survive the round
// trip from m3u8 body back to the chi wildcard route.
func buildStreamURL(prefix, relPath string) string {
	segments := strings.Split(strings.TrimPrefix(relPath, "/"), "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return prefix + "/" + strings.Join(segments, "/")
}

// writeMasterPlaylist writes a multi-variant master.m3u8 listing every
// rung. Each variant URI is an absolute server path to
// /api/stream/playlist/{v}/... so hls.js resolves it against the API
// host regardless of which master URL it was fetched from.
func writeMasterPlaylist(dir string, info *media.ProbeInfo, relPath string, rungs []media.Rendition) error {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	codecs := "avc1.640028"
	if info.HasAudio {
		codecs = "avc1.640028,mp4a.40.2"
	}
	for i, r := range rungs {
		width := widthFor(info, r.Height)
		bandwidth := bitrateKbps(r.VBitrate) * 1000
		fmt.Fprintf(&b,
			"#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=\"%s\"\n",
			bandwidth, width, r.Height, codecs,
		)
		b.WriteString(buildStreamURL(fmt.Sprintf("/api/stream/playlist/%d", i), relPath))
		b.WriteString("\n")
	}
	return os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte(b.String()), 0o644)
}

// writeVariantPlaylist writes stream_{v}/playlist.m3u8, a full VOD
// playlist for variant v listing every segment up to the probed
// duration. Init and segment URIs are absolute server paths.
func writeVariantPlaylist(dir string, duration float64, relPath string, variant int, _ media.Rendition) error {
	variantDir := filepath.Join(dir, media.VariantDir(variant))
	if err := os.MkdirAll(variantDir, 0o755); err != nil {
		return err
	}

	// Fixed 6s everywhere; an fps-derived length (6.006s on NTSC) drifts and drops the ending
	actualSegDur := float64(media.HLSSegmentSeconds)
	segCount := int(math.Ceil(duration / actualSegDur))
	initURL := buildStreamURL(fmt.Sprintf("/api/stream/init/%d", variant), relPath)
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(actualSegDur))))
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"%s\"\n", initURL))
	for i := 0; i < segCount; i++ {
		segDuration := actualSegDur
		if i == segCount-1 {
			remain := duration - float64(i)*actualSegDur
			if remain > 0 && remain < segDuration {
				segDuration = remain
			}
		}
		b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", segDuration))
		b.WriteString(buildStreamURL(fmt.Sprintf("/api/stream/segment/%d/%d", variant, i), relPath))
		b.WriteString("\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return os.WriteFile(filepath.Join(variantDir, "playlist.m3u8"), []byte(b.String()), 0o644)
}

// widthFor returns an approximate target width for a scaled rendition,
// preserving the source's aspect ratio. Used for the master.m3u8
// RESOLUTION metadata; the actual encoded width is whatever ffmpeg's
// scale=-2:H produces at encode time, which may differ by a pixel on
// odd-pixel sources.
func widthFor(info *media.ProbeInfo, targetHeight int) int {
	if info.Height <= 0 || info.Width <= 0 {
		return 0
	}
	w := int(float64(info.Width) * float64(targetHeight) / float64(info.Height))
	if w%2 != 0 {
		w--
	}
	// Degenerate aspect ratios (e.g. Width=1, Height=10000) round to 0 or
	// negative after the parity adjust. Clamp to 2 so master.m3u8 never
	// emits RESOLUTION=0xH or RESOLUTION=-1xH.
	if w < 2 {
		w = 2
	}
	return w
}

// bitrateKbps parses strings like "5000k" or "18000k" into an integer
// kbps value. Returns 0 on malformed input.
func bitrateKbps(v string) int {
	v = strings.TrimSuffix(strings.TrimSpace(v), "k")
	if v == "" {
		return 0
	}
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// cleanupLoop periodically sweeps the transcode cache, removing
// entries whose master.m3u8 mtime is older than cacheExpiry and that
// are not currently in use by an active session. Runs a sweep on
// startup to clear out abandoned cache dirs from crashed prior runs.
func (ts *TranscodeService) cleanupLoop() {
	defer ts.wg.Done()
	ts.sweepCache()
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	idleTicker := time.NewTicker(idleCheckInterval)
	defer idleTicker.Stop()
	for {
		select {
		case <-ts.stopCh:
			return
		case <-ticker.C:
			ts.sweepCache()
		case <-idleTicker.C:
			ts.stopIdleSessions()
			ts.dropIdleSessions()
			ts.enforceCacheLimit()
		}
	}
}

// stopIdleSessions cancels the ffmpeg run of every session idle for longer
// than idleStopAfter. The session and its on-disk segments are kept; the
// next request resumes encoding where needed via GetSegment's dead-run
// restart, and segments already produced keep serving from disk.
func (ts *TranscodeService) stopIdleSessions() {
	cutoff := time.Now().Add(-idleStopAfter)
	ts.mu.Lock()
	var idle []*TranscodeSession
	for _, s := range ts.sessions {
		if s.lastUsed.Before(cutoff) {
			idle = append(idle, s)
		}
	}
	ts.mu.Unlock()

	for _, s := range idle {
		ts.mu.Lock()
		stillIdle := s.lastUsed.Before(cutoff)
		ts.mu.Unlock()
		if !stillIdle {
			continue
		}
		s.mu.Lock()
		cancel, done := s.cancel, s.runDone
		s.mu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
			continue
		default:
		}
		if cancel != nil {
			cancel()
		}
		<-done
		s.mu.Lock()
		// a concurrent seek restart may have swapped in a new run; only
		// trim when this session is still on the run we just stopped
		if s.runDone == done {
			ts.trimPartialTail(s)
			slog.Info("transcode idle: ffmpeg stopped", "hash", s.hash)
		}
		s.mu.Unlock()
	}
}

// trimPartialTail deletes the highest-numbered segment in each variant dir.
// A killed ffmpeg can leave its in-progress segment truncated but
// size-stable, which readIfStable would serve as valid media. Caller holds
// s.mu with no run in flight.
func (ts *TranscodeService) trimPartialTail(s *TranscodeSession) {
	for v := range s.renditions {
		dir := filepath.Join(s.dir, media.VariantDir(v))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		// data%06d.m4s zero-padding makes lexicographic order numeric
		var maxName string
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, "data") && strings.HasSuffix(name, ".m4s") && name > maxName {
				maxName = name
			}
		}
		if maxName != "" {
			os.Remove(filepath.Join(dir, maxName))
		}
	}
}

// sweepCache snapshots active session hashes under the mutex, then
// walks the cache root and deletes every {hash} directory whose
// master.m3u8 is older than cacheExpiry and is not in the active set.
// Dirs without a master.m3u8 (a session that was mid-initialization)
// are skipped.
func (ts *TranscodeService) sweepCache() {
	ts.mu.Lock()
	active := make(map[string]struct{}, len(ts.sessions))
	for h := range ts.sessions {
		active[h] = struct{}{}
	}
	ts.mu.Unlock()

	entries, err := os.ReadDir(ts.cacheRoot)
	if err != nil {
		slog.Warn("transcode cleanup: read cache root failed", "error", err)
		return
	}
	threshold := time.Now().Add(-cacheExpiry)
	var removed int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		hash := e.Name()
		if _, ok := active[hash]; ok {
			continue
		}
		dirPath := filepath.Join(ts.cacheRoot, hash)
		masterPath := filepath.Join(dirPath, "master.m3u8")
		info, err := os.Stat(masterPath)
		if err != nil {
			continue
		}
		if info.ModTime().After(threshold) {
			continue
		}
		// The snapshot above may be old by now
		if !ts.claimOrphanDir(hash) {
			continue
		}
		err = os.RemoveAll(dirPath)
		ts.releaseDir(hash)
		if err != nil {
			slog.Warn("transcode cleanup: remove failed", "dir", dirPath, "error", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.Info("transcode cleanup: swept stale cache entries", "count", removed)
	}
}

const (
	reprobeInterval = 30 * time.Second
	reprobeWindow   = 5 * time.Minute
)

// shouldReprobe returns true if the background re-probe goroutine
// should be started based on the current encoder and preference.
func (ts *TranscodeService) shouldReprobe() bool {
	pref := strings.ToLower(strings.TrimSpace(ts.hwaccelPref))
	switch pref {
	case "none", "software", "libx264":
		return false
	case "", "auto":
		return media.EncoderPriority(ts.Encoder()) > 0
	default:
		return ts.Encoder() == media.EncoderSoftware
	}
}

// reprobeLoop periodically re-probes for hardware encoders that
// weren't available at startup (e.g. GPU driver still initializing).
// Stops when a satisfactory encoder is found or the window expires.
func (ts *TranscodeService) reprobeLoop() {
	defer ts.reprobing.Store(false)
	defer ts.wg.Done()

	slog.Info("hwaccel re-probe: started", "current", ts.Encoder(),
		"preference", ts.hwaccelPref, "window", reprobeWindow)

	ticker := time.NewTicker(reprobeInterval)
	defer ticker.Stop()

	deadline := time.NewTimer(reprobeWindow)
	defer deadline.Stop()

	for {
		select {
		case <-ts.stopCh:
			return
		case <-deadline.C:
			slog.Info("hwaccel re-probe: window expired", "encoder", ts.Encoder())
			return
		case <-ticker.C:
			if ts.reprobe() {
				return
			}
		}
	}
}

// reprobe runs a single probe cycle and upgrades the encoder if a
// better one is now available. Returns true if re-probing should stop.
func (ts *TranscodeService) reprobe() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	probe := ts.probeHW(ctx)
	current := ts.Encoder()
	pref := strings.ToLower(strings.TrimSpace(ts.hwaccelPref))

	switch pref {
	case "", "auto":
		if len(probe.Available) == 0 {
			return false
		}
		best := probe.Available[0]
		if media.EncoderPriority(best) >= media.EncoderPriority(current) {
			return false
		}
		slog.Info("hwaccel re-probe: upgrading encoder", "from", current, "to", best)
		ts.setEncoder(best)
		return media.EncoderPriority(best) == 0

	default:
		wanted, ok := media.EncoderFromPref(pref)
		if !ok {
			return true
		}
		for _, enc := range probe.Available {
			if enc == wanted {
				slog.Info("hwaccel re-probe: forced encoder now available",
					"from", current, "to", wanted)
				ts.setEncoder(wanted)
				return true
			}
		}
		return false
	}
}

func (ts *TranscodeService) setEncoder(e media.Encoder) {
	ts.encoderMu.Lock()
	defer ts.encoderMu.Unlock()
	ts.encoder = e
}
