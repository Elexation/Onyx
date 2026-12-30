package handler

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Elexation/onyx/internal/adapter/media"
	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
)

type shareSession struct {
	token     string
	expiresAt time.Time
}

type PublicHandler struct {
	shares       *service.ShareService
	files        *service.FileService
	probe        *service.ProbeService
	transcode    *service.TranscodeService
	rl           *middleware.RateLimiter
	trustedProxy bool
	requireHTTPS bool

	mu       sync.RWMutex
	sessions map[string]shareSession // cookie value → session
}

func NewPublicHandler(shares *service.ShareService, files *service.FileService, probe *service.ProbeService, transcode *service.TranscodeService, rl *middleware.RateLimiter, trustedProxy, requireHTTPS bool) *PublicHandler {
	h := &PublicHandler{
		shares:       shares,
		files:        files,
		probe:        probe,
		transcode:    transcode,
		rl:           rl,
		trustedProxy: trustedProxy,
		requireHTTPS: requireHTTPS,
		sessions:     make(map[string]shareSession),
	}
	go h.cleanSessions()
	return h
}

// Info handles GET /s/{token}: returns share metadata (or "password required").
func (h *PublicHandler) Info(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	link, _, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "Info", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if link == nil || (link.HasPassword && !h.hasValidSession(r, token)) {
		writeJSON(w, http.StatusOK, map[string]any{"passwordRequired": true})
		return
	}

	h.writeShareInfo(w, link)
}

// Verify handles POST /s/{token}/verify: checks password and sets session cookie.
func (h *PublicHandler) Verify(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	link, pwHash, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "Verify", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if len(req.Password) > 1024 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password too long"})
		return
	}

	// Collapse non-existent token and wrong password into a single 403 to
	// avoid an existence oracle that lets brute force enumerate valid tokens.
	// VerifyPassword burns argon2 work either way to keep timing uniform.
	var recipient string
	if c, err := r.Cookie(shareRecipientCookie); err == nil {
		recipient = c.Value
	}
	ok, recipient, err := h.shares.VerifyPassword(r.Context(), token, recipient, link, pwHash, req.Password)
	if err != nil {
		var throttled *service.ShareThrottledError
		if errors.As(err, &throttled) {
			slog.Info("security_event", "event", "share_verify_throttled", "ip", middleware.ClientIP(r, h.trustedProxy), "retry_after", throttled.RetryAfter.Round(time.Second))
			w.Header().Set("Retry-After", strconv.Itoa(int(throttled.RetryAfter.Seconds())+1))
			http.Error(w, `{"error":"too many attempts, try again later"}`, http.StatusTooManyRequests)
			return
		}
		slog.Warn("share verify failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "incorrect password"})
		return
	}

	h.rl.UndoAttempt(r)
	sessionID, err := h.createSession(token)
	if err != nil {
		slog.Warn("share session create failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "share_session",
		Value:    sessionID,
		Path:     "/api/public/s/" + token,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   h.requireHTTPS || middleware.IsHTTPS(r, h.trustedProxy),
		MaxAge:   3600,
	})
	// Lets this browser past the share-wide wrong-password limit next time
	if recipient != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     shareRecipientCookie,
			Value:    recipient,
			Path:     "/api/public/s/" + token,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
			Secure:   h.requireHTTPS || middleware.IsHTTPS(r, h.trustedProxy),
			MaxAge:   int(service.DeviceCookieMaxAge.Seconds()),
		})
	}

	h.writeShareInfo(w, link)
}

// Download handles GET /s/{token}/dl or GET /s/{token}/dl/*: serves a file from the share.
func (h *PublicHandler) Download(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	link, _, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "Download", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if link == nil || (link.HasPassword && !h.hasValidSession(r, token)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "password required"})
		return
	}

	filePath := link.FilePath
	if link.IsDir {
		subPath := extractSubPath(r, token)
		resolved, ok := h.shareTarget(link, subPath)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
			return
		}
		filePath = resolved
	}

	file, modTime, _, err := h.files.OpenFile(filePath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	defer file.Close()

	// A resumed or split download sends many ranges; count the one that starts it
	if rng := r.Header.Get("Range"); rng == "" || strings.HasPrefix(rng, "bytes=0-") {
		h.shares.RecordAccess(link.ID)
	}

	name := path.Base(filePath)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", name))
	http.ServeContent(w, r, name, modTime, file)
}

// DownloadZip handles GET /s/{token}/zip: streams the entire shared directory as a zip archive.
func (h *PublicHandler) DownloadZip(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	link, _, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "DownloadZip", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if link == nil || (link.HasPassword && !h.hasValidSession(r, token)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "password required"})
		return
	}

	if !link.IsDir {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a directory share"})
		return
	}

	h.shares.RecordAccess(link.ID)

	zipName := path.Base(link.FilePath) + ".zip"
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", zipName))

	if err := h.files.WriteZip(w, []string{link.FilePath}, true); err != nil {
		if !errors.Is(err, service.ErrZipSizeExceeded) {
			slog.Error("share zip stream error", "error", err)
		}
		// Part of the archive is already sent; cut the connection so the client sees a failed download
		panic(http.ErrAbortHandler)
	}
}

// Raw handles GET /s/{token}/raw or GET /s/{token}/raw/*: serves a file inline for preview.
func (h *PublicHandler) Raw(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	link, _, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "Raw", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if link == nil || (link.HasPassword && !h.hasValidSession(r, token)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "password required"})
		return
	}

	filePath := link.FilePath
	if link.IsDir {
		subPath := extractSubPath2(r, token, "raw")
		resolved, ok := h.shareTarget(link, subPath)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
			return
		}
		filePath = resolved
	}

	file, modTime, _, err := h.files.OpenFile(filePath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	defer file.Close()

	name := path.Base(filePath)

	ctype := resolvePreviewContentType(file, name)
	if !isSafeInline(ctype) {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", contentDisposition("inline", name))
	http.ServeContent(w, r, name, modTime, file)
}

// validateShareAccess handles token validate + password session check for
// share-scoped stream endpoints. Returns the link on success, or writes an
// error response and returns false.
func (h *PublicHandler) validateShareAccess(w http.ResponseWriter, r *http.Request) (*domain.ShareLink, bool) {
	token := chi.URLParam(r, "token")
	link, _, err := h.shares.Validate(token)
	if err != nil {
		slog.Warn("share validate failed", "handler", "validateShareAccess", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return nil, false
	}
	// Collapse not-found + password-required into a uniform 403 so stream
	// endpoints do not become a token-existence oracle. Matches Verify.
	if link == nil || (link.HasPassword && !h.hasValidSession(r, token)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "password required"})
		return nil, false
	}
	return link, true
}

// redirectDirectNavigate bounces a direct browser navigation (user pasted
// a stream URL into the address bar) to the share landing page. Two signals
// identify a top-level document navigation: Sec-Fetch-Mode=navigate (the
// primary modern signal) and an Accept header asking for text/html (the
// fallback when privacy extensions strip Sec-Fetch-*). hls.js XHR and
// <video> element fetches send Accept: */* and Sec-Fetch-Mode=cors|no-cors,
// so MSE playback is unaffected.
func (h *PublicHandler) redirectDirectNavigate(w http.ResponseWriter, r *http.Request) bool {
	mode := r.Header.Get("Sec-Fetch-Mode")
	accept := r.Header.Get("Accept")
	if mode != "navigate" && !strings.Contains(accept, "text/html") {
		return false
	}
	token := chi.URLParam(r, "token")
	http.Redirect(w, r, "/s/"+token, http.StatusFound)
	return true
}

// extractShareStreamPath pulls the file sub-path out of a stream URL and
// validates it is within the share scope. urlSegment is the part of the
// URL between /s/{token}/ and the file wildcard (e.g. "stream/info",
// "stream/playlist/0").
func (h *PublicHandler) extractShareStreamPath(w http.ResponseWriter, r *http.Request, link *domain.ShareLink, urlSegment string) (string, bool) {
	token := chi.URLParam(r, "token")
	subPath := extractSubPath2(r, token, urlSegment)
	filePath, ok := h.shareTarget(link, subPath)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
		return "", false
	}
	return filePath, true
}

// servePublicCachedFile sends a small cached artifact (playlist, init
// segment) with HLS-appropriate headers. Duplicated from stream.go's
// private helper to keep share-handler changes self-contained.
func servePublicCachedFile(w http.ResponseWriter, path, contentType string) {
	data, err := os.ReadFile(path)
	if err != nil {
		writeFileError(w, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write(data)
}

// StreamInfo handles GET /s/{token}/stream/info/*: probes video metadata.
func (h *PublicHandler) StreamInfo(w http.ResponseWriter, r *http.Request) {
	if h.redirectDirectNavigate(w, r) {
		return
	}
	link, ok := h.validateShareAccess(w, r)
	if !ok {
		return
	}
	if h.probe == nil || !h.probe.HasFFprobe() {
		http.Error(w, `{"error":"ffmpeg or ffprobe not available"}`, http.StatusNotImplemented)
		return
	}
	filePath, ok := h.extractShareStreamPath(w, r, link, "stream/info")
	if !ok {
		return
	}
	info, err := h.probe.Probe(r.Context(), filePath)
	if err != nil {
		if errors.Is(err, service.ErrNoVideoStream) {
			http.Error(w, `{"error":"no video stream"}`, http.StatusUnsupportedMediaType)
			return
		}
		writeFileError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, infoResponse{
		Codec:          info.Codec,
		AudioCodec:     info.AudioCodec,
		Width:          info.Width,
		Height:         info.Height,
		Duration:       info.Duration,
		Bitrate:        info.Bitrate,
		Framerate:      info.Framerate,
		NeedsTranscode: needsTranscode(info.Codec, info.AudioCodec),
	})
}

// StreamMaster handles GET /s/{token}/stream/master/*: master HLS playlist.
func (h *PublicHandler) StreamMaster(w http.ResponseWriter, r *http.Request) {
	if h.redirectDirectNavigate(w, r) {
		return
	}
	link, ok := h.validateShareAccess(w, r)
	if !ok {
		return
	}
	if h.transcode == nil || !h.transcode.HasFFmpeg() {
		http.Error(w, `{"error":"transcoding not available"}`, http.StatusNotImplemented)
		return
	}
	filePath, ok := h.extractShareStreamPath(w, r, link, "stream/master")
	if !ok {
		return
	}
	session, err := h.transcode.Ensure(r.Context(), filePath, h.transcodeClient(r))
	if err != nil {
		writeTranscodeError(w, err)
		return
	}
	servePublicHLSPlaylist(w, filepath.Join(session.Dir(), "master.m3u8"), "application/vnd.apple.mpegurl", chi.URLParam(r, "token"), filePath)
}

// StreamPlaylist handles GET /s/{token}/stream/playlist/{v}/*: variant playlist.
func (h *PublicHandler) StreamPlaylist(w http.ResponseWriter, r *http.Request) {
	if h.redirectDirectNavigate(w, r) {
		return
	}
	link, ok := h.validateShareAccess(w, r)
	if !ok {
		return
	}
	if h.transcode == nil || !h.transcode.HasFFmpeg() {
		http.Error(w, `{"error":"transcoding not available"}`, http.StatusNotImplemented)
		return
	}
	variant, ok := parseVariant(w, r)
	if !ok {
		return
	}
	filePath, ok := h.extractShareStreamPath(w, r, link, "stream/playlist/"+chi.URLParam(r, "v"))
	if !ok {
		return
	}
	session, err := h.transcode.Ensure(r.Context(), filePath, h.transcodeClient(r))
	if err != nil {
		writeTranscodeError(w, err)
		return
	}
	if variant >= session.VariantCount() {
		http.Error(w, `{"error":"variant out of range"}`, http.StatusBadRequest)
		return
	}
	servePublicHLSPlaylist(w, filepath.Join(session.Dir(), media.VariantDir(variant), "playlist.m3u8"), "application/vnd.apple.mpegurl", chi.URLParam(r, "token"), filePath)
}

// StreamInit handles GET /s/{token}/stream/init/{v}/*: fMP4 init segment.
func (h *PublicHandler) StreamInit(w http.ResponseWriter, r *http.Request) {
	if h.redirectDirectNavigate(w, r) {
		return
	}
	link, ok := h.validateShareAccess(w, r)
	if !ok {
		return
	}
	if h.transcode == nil || !h.transcode.HasFFmpeg() {
		http.Error(w, `{"error":"transcoding not available"}`, http.StatusNotImplemented)
		return
	}
	variant, ok := parseVariant(w, r)
	if !ok {
		return
	}
	filePath, ok := h.extractShareStreamPath(w, r, link, "stream/init/"+chi.URLParam(r, "v"))
	if !ok {
		return
	}
	session, err := h.transcode.Ensure(r.Context(), filePath, h.transcodeClient(r))
	if err != nil {
		writeTranscodeError(w, err)
		return
	}
	if variant >= session.VariantCount() {
		http.Error(w, `{"error":"variant out of range"}`, http.StatusBadRequest)
		return
	}
	if err := h.transcode.ResumeWithoutInit(r.Context(), session, variant, h.transcodeClient(r)); err != nil {
		writeTranscodeError(w, err)
		return
	}
	initPath := filepath.Join(session.Dir(), media.HLSInitName(variant, session.VariantCount()))
	if err := waitForStableFile(r.Context(), initPath); err != nil {
		http.Error(w, `{"error":"init segment not ready"}`, http.StatusGatewayTimeout)
		return
	}
	servePublicCachedFile(w, initPath, "video/mp4")
}

// StreamSegment handles GET /s/{token}/stream/segment/{v}/{n}/*: media segment.
func (h *PublicHandler) StreamSegment(w http.ResponseWriter, r *http.Request) {
	if h.redirectDirectNavigate(w, r) {
		return
	}
	link, ok := h.validateShareAccess(w, r)
	if !ok {
		return
	}
	if h.transcode == nil || !h.transcode.HasFFmpeg() {
		http.Error(w, `{"error":"transcoding not available"}`, http.StatusNotImplemented)
		return
	}
	variant, ok := parseVariant(w, r)
	if !ok {
		return
	}
	segNum, err := strconv.Atoi(chi.URLParam(r, "n"))
	if err != nil || segNum < 0 {
		http.Error(w, `{"error":"invalid segment number"}`, http.StatusBadRequest)
		return
	}
	filePath, ok := h.extractShareStreamPath(w, r, link, "stream/segment/"+chi.URLParam(r, "v")+"/"+chi.URLParam(r, "n"))
	if !ok {
		return
	}
	session, err := h.transcode.Ensure(r.Context(), filePath, h.transcodeClient(r))
	if err != nil {
		writeTranscodeError(w, err)
		return
	}
	if variant >= session.VariantCount() {
		http.Error(w, `{"error":"variant out of range"}`, http.StatusBadRequest)
		return
	}
	seg, err := h.transcode.GetSegment(r.Context(), session.Hash(), variant, segNum, h.transcodeClient(r))
	if err != nil {
		if errors.Is(err, service.ErrSegmentTimeout) {
			http.Error(w, `{"error":"segment not ready"}`, http.StatusGatewayTimeout)
			return
		}
		if errors.Is(err, service.ErrSessionNotFound) {
			http.Error(w, `{"error":"session not found"}`, http.StatusNotFound)
			return
		}
		if errors.Is(err, service.ErrSegmentOutOfRange) {
			http.Error(w, `{"error":"segment out of range"}`, http.StatusBadRequest)
			return
		}
		writeTranscodeError(w, err)
		return
	}
	defer seg.Close()
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, no-store")
	// From disk, not memory: slow readers can hold many of these open
	http.ServeContent(w, r, "", time.Time{}, seg)
}

func (h *PublicHandler) writeShareInfo(w http.ResponseWriter, link *domain.ShareLink) {
	resp := map[string]any{
		"isDir":    link.IsDir,
		"fileName": path.Base(link.FilePath),
	}
	if link.ExpiresAt > 0 {
		resp["expiresAt"] = link.ExpiresAt
	}

	if link.IsDir {
		items, err := h.files.ListDirectory(link.FilePath, false)
		if err != nil {
			slog.Warn("share list failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list directory"})
			return
		}
		shareBase := strings.TrimSuffix(link.FilePath, "/") + "/"
		visible := items[:0]
		for _, item := range items {
			item.Path = "/" + strings.TrimPrefix(item.Path, shareBase)
			// These count hidden files and links the share leaves out
			item.ItemCount, item.HasSubDirs = 0, false
			if _, ok := h.shareTarget(link, item.Path); ok {
				visible = append(visible, item)
			}
		}
		resp["items"] = visible
	} else {
		info, err := h.files.GetFileInfo(link.FilePath)
		if err == nil {
			resp["mimeType"] = info.MIMEType
			resp["size"] = info.Size
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

const maxShareSessions = 10000

// shareRecipientCookie marks a browser that entered a share's password before, for the share guard
const shareRecipientCookie = "share_recipient"

func (h *PublicHandler) createSession(token string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) >= maxShareSessions {
		h.evictOldestLocked()
	}
	h.sessions[id] = shareSession{token: token, expiresAt: time.Now().Add(1 * time.Hour)}
	return id, nil
}

// evictOldestLocked removes the session with the earliest expiry. Caller must
// hold h.mu.
func (h *PublicHandler) evictOldestLocked() {
	var oldestID string
	var oldestExp time.Time
	first := true
	for id, sess := range h.sessions {
		if first || sess.expiresAt.Before(oldestExp) {
			oldestID = id
			oldestExp = sess.expiresAt
			first = false
		}
	}
	if oldestID != "" {
		delete(h.sessions, oldestID)
	}
}

func (h *PublicHandler) hasValidSession(r *http.Request, token string) bool {
	cookie, err := r.Cookie("share_session")
	if err != nil {
		return false
	}

	h.mu.RLock()
	sess, ok := h.sessions[cookie.Value]
	h.mu.RUnlock()

	return ok && sess.token == token && time.Now().Before(sess.expiresAt)
}

func (h *PublicHandler) cleanSessions() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		h.mu.Lock()
		for id, sess := range h.sessions {
			if now.After(sess.expiresAt) {
				delete(h.sessions, id)
			}
		}
		h.mu.Unlock()
	}
}

func extractSubPath(r *http.Request, token string) string {
	prefix := "/api/public/s/" + token + "/dl"
	p := strings.TrimPrefix(r.URL.Path, prefix)
	if p == "" {
		return "/"
	}
	return p
}

func extractSubPath2(r *http.Request, token string, segment string) string {
	prefix := "/api/public/s/" + token + "/" + segment
	p := strings.TrimPrefix(r.URL.Path, prefix)
	if p == "" {
		return "/"
	}
	return p
}

// resolveSharePath maps a share sub-path to a data path. False if it escapes or names a dotfile
func resolveSharePath(link *domain.ShareLink, subPath string) (string, bool) {
	if !link.IsDir {
		return link.FilePath, true
	}
	if subPath == "" || subPath == "/" {
		return "", false
	}
	// path.Clean does not treat \ as a separator on any OS, so `..\..\x`
	// survives normalization. Reject it at the app layer; os.Root is the
	// storage-layer bedrock, this is defense-in-depth.
	if strings.Contains(subPath, "\\") {
		return "", false
	}
	subPath = path.Clean(subPath)
	for _, seg := range strings.Split(subPath, "/") {
		if strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	sharePrefix := strings.TrimSuffix(link.FilePath, "/") + "/"
	filePath := path.Join(link.FilePath, subPath)
	if !strings.HasPrefix(filePath, sharePrefix) {
		return "", false
	}
	return filePath, true
}

// Like resolveSharePath, but also checks the disk: no dotfiles via 8.3 aliases, nothing through links
func (h *PublicHandler) shareTarget(link *domain.ShareLink, subPath string) (string, bool) {
	filePath, ok := resolveSharePath(link, subPath)
	if !ok || !link.IsDir {
		return filePath, ok
	}
	long, err := h.files.LongPath(filePath)
	if err != nil {
		// Missing paths 404 downstream; anything else fails closed
		return filePath, errors.Is(err, fs.ErrNotExist)
	}
	subSegs := strings.Split(strings.Trim(path.Clean(subPath), "/"), "/")
	longSegs := strings.Split(strings.Trim(long, "/"), "/")
	if len(longSegs) < len(subSegs) {
		return "", false
	}
	for _, seg := range longSegs[len(longSegs)-len(subSegs):] {
		if strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	linked, err := h.files.HasLink(link.FilePath, filePath)
	if err != nil {
		return filePath, errors.Is(err, fs.ErrNotExist)
	}
	return filePath, !linked
}

// rewriteShareHLS rewrites absolute `/api/stream/…` URLs inside an m3u8
// body to their public-share equivalent so share users can fetch the
// downstream playlist/init/segment without admin auth. It also strips the
// internal file path (which reveals directory structure above the share
// scope) and replaces it with just the basename.
func rewriteShareHLS(content []byte, token, internalPath string) []byte {
	encoded := urlEncodePath(internalPath)
	base := "/" + url.PathEscape(path.Base(internalPath))
	content = bytes.ReplaceAll(content, []byte(encoded), []byte(base))
	content = bytes.ReplaceAll(content, []byte("/api/stream/"), []byte("/api/public/s/"+token+"/stream/"))
	return content
}

func urlEncodePath(p string) string {
	segments := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return "/" + strings.Join(segments, "/")
}

// servePublicHLSPlaylist reads an m3u8 playlist file, rewrites its internal
// URLs for share-scoped access, and writes it with HLS headers.
func servePublicHLSPlaylist(w http.ResponseWriter, playlistPath, contentType, token, filePath string) {
	data, err := os.ReadFile(playlistPath)
	if err != nil {
		writeFileError(w, err)
		return
	}
	data = rewriteShareHLS(data, token, filePath)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write(data)
}

// transcodeClient marks a share visitor's transcodes as public and keys their limit by client
func (h *PublicHandler) transcodeClient(r *http.Request) service.TranscodeClient {
	return service.TranscodeClient{Public: true, Key: middleware.ClientKey(r, h.trustedProxy)}
}
