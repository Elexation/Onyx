package server

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Elexation/onyx/internal/adapter/upload"
	"github.com/Elexation/onyx/internal/port/http/handler"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
	"github.com/Elexation/onyx/web"
)

// perWriteTimeout drops a client that has read nothing for this long; downloads themselves are not capped
const perWriteTimeout = 30 * time.Second

// A public download averaging under 16 KB/s over a minute is dropped
const (
	minDownloadRate   = 16 << 10
	minDownloadWindow = time.Minute
)

// shareLimitKey keys a limiter by share without the token itself, which is a secret and gets logged
func shareLimitKey(r *http.Request) string {
	sum := sha256.Sum256([]byte(chi.URLParam(r, "token")))
	return "share:" + hex.EncodeToString(sum[:8])
}

func NewRouter(auth *service.AuthService, files *service.FileService, settings *service.SettingsService, trash *service.TrashService, versions *service.VersionService, tus *upload.TusHandler, search *service.SearchService, shares *service.ShareService, tokens *service.TokenService, thumbs *service.ThumbnailService, probe *service.ProbeService, transcode *service.TranscodeService, events *service.EventStore, trustedProxy, requireHTTPS, activeTLS bool, activeListenPort string, envOverrides map[string]string) http.Handler {
	r := chi.NewRouter()
	rl := middleware.NewRateLimiter(trustedProxy)
	shareRL := middleware.NewRateLimiter(trustedProxy)
	streamRL := middleware.NewStreamRateLimiter(trustedProxy)
	trashRL := middleware.NewStreamRateLimiter(trustedProxy)
	thumbRL := middleware.NewThumbRateLimiter(trustedProxy)
	uploadCL := middleware.NewConcurrencyLimiter(trustedProxy, 8)
	// Every tab, script and token of one client together; uploads create folders 6 at a time
	fileOpCL := middleware.NewConcurrencyLimiter(trustedProxy, 8)
	sseCL := middleware.NewConcurrencyLimiter(trustedProxy, 10)
	// Each download holds a file, a goroutine and, for zips, a compressor until the client finishes
	downloadCL := middleware.NewConcurrencyLimiter(trustedProxy, 8)
	publicDLCL := middleware.NewConcurrencyLimiter(trustedProxy, 4)
	// Per share, so one leaked link can only fill a quarter of the public pool
	shareDLCL := middleware.NewConcurrencyLimiterBy(8, shareLimitKey)
	// Each segment request can wait 30s on the encoder, then holds a file while it is read
	publicStreamCL := middleware.NewConcurrencyLimiter(trustedProxy, 8)
	shareStreamCL := middleware.NewConcurrencyLimiterBy(16, shareLimitKey)
	publicStreamGlobal := middleware.NewGlobalLimiter(64)
	// Public-only, so share visitors can never take the admin's download slots
	publicDLGlobal := middleware.NewGlobalLimiter(32)
	slowDL := middleware.MinThroughput(minDownloadRate, minDownloadWindow)
	authHandler := handler.NewAuthHandler(auth, tokens, rl, trustedProxy, requireHTTPS)
	fileHandler := handler.NewFileHandler(files)
	fileOpsHandler := handler.NewFileOpsHandler(files)
	uploadHandler := handler.NewUploadHandler(files)
	settingsHandler := handler.NewSettingsHandler(settings, shares, versions, activeListenPort, activeTLS, envOverrides)
	trashHandler := handler.NewTrashHandler(trash)
	versionHandler := handler.NewVersionHandler(versions, files)
	searchHandler := handler.NewSearchHandler(search)
	shareHandler := handler.NewShareHandler(shares)
	publicHandler := handler.NewPublicHandler(shares, files, probe, transcode, shareRL, trustedProxy, requireHTTPS)
	tokenHandler := handler.NewTokenHandler(tokens, auth, rl)
	thumbsHandler := handler.NewThumbsHandler(thumbs)
	streamHandler := handler.NewStreamHandler(probe, transcode)
	storageHandler := handler.NewStorageHandler(files)
	changesHandler := handler.NewChangesHandler(events, auth)

	r.Use(middleware.Recovery)
	r.Use(middleware.Logging)
	r.Use(middleware.WriteDeadline(perWriteTimeout))
	r.Use(normalizePath)
	r.Use(middleware.SecurityHeaders(trustedProxy, requireHTTPS))
	r.Use(middleware.BodyLimit(1 << 20))

	r.Get("/api/health", healthHandler)

	// Auth routes (public, with optional session context for status)
	r.Route("/api/auth", func(r chi.Router) {
		r.Get("/status", optionalAuth(auth, authHandler.Status))
		r.With(rl.Middleware).Post("/login", authHandler.Login)
		r.With(rl.Middleware).Post("/setup", authHandler.Setup)
		r.With(middleware.Auth(auth, tokens), middleware.CSRF).Post("/logout", authHandler.Logout)
		r.With(middleware.Auth(auth, tokens), middleware.CSRF, rl.Middleware).Post("/change-password", authHandler.ChangePassword)
	})

	// Protected API routes
	r.Route("/api", func(r chi.Router) {
		r.Use(middleware.Auth(auth, tokens))
		r.Use(middleware.CSRF)

		r.Route("/files", func(r chi.Router) {
			r.Group(func(r chi.Router) {
				r.Use(fileOpCL.Middleware)
				r.Post("/mkdir", fileOpsHandler.MakeDir)
				r.Post("/rename", fileOpsHandler.Rename)
				r.Post("/move", fileOpsHandler.Move)
				r.Post("/copy", fileOpsHandler.Copy)
				r.Post("/check-conflicts", uploadHandler.CheckConflicts)
				r.Delete("/", fileOpsHandler.Delete)
			})
			r.Get("/*", fileHandler.List)
		})
		r.Group(func(r chi.Router) {
			r.Use(downloadCL.Middleware)
			r.Get("/download/zip", fileHandler.DownloadZip)
			r.Post("/download/zip", fileHandler.PrepareZip)
			r.Get("/download/*", fileHandler.Download)
			r.Get("/preview/*", fileHandler.Preview)
		})
		r.With(thumbRL.Middleware).Get("/thumbs/*", thumbsHandler.Get)
		r.Group(func(r chi.Router) {
			r.Use(streamRL.Middleware)
			r.Get("/search", searchHandler.Search)
			r.Get("/stream/info/*", streamHandler.Info)
			r.Get("/stream/master/*", streamHandler.Master)
			r.Get("/stream/playlist/{v}/*", streamHandler.Playlist)
			r.Get("/stream/init/{v}/*", streamHandler.Init)
			r.Get("/stream/segment/{v}/{n}/*", streamHandler.Segment)
		})

		r.Route("/trash", func(r chi.Router) {
			r.Get("/", trashHandler.List)
			r.Get("/count", trashHandler.Count)
			r.With(trashRL.Middleware).Post("/check-restore-conflicts", trashHandler.CheckRestoreConflicts)
			r.With(trashRL.Middleware, fileOpCL.Middleware).Post("/restore", trashHandler.RestoreMany)
			r.With(trashRL.Middleware, fileOpCL.Middleware).Delete("/items", trashHandler.PermanentDeleteMany)
			r.With(trashRL.Middleware).Post("/{id}/restore", trashHandler.Restore)
			r.With(trashRL.Middleware).Delete("/{id}", trashHandler.PermanentDelete)
			r.With(trashRL.Middleware).Delete("/", trashHandler.EmptyTrash)
		})

		r.Route("/versions", func(r chi.Router) {
			r.Get("/", versionHandler.List)
			r.Get("/count", versionHandler.Count)
			r.With(trashRL.Middleware).Post("/{id}/restore", versionHandler.Restore)
			r.With(trashRL.Middleware).Delete("/{id}", versionHandler.Delete)
		})

		r.Route("/shares", func(r chi.Router) {
			r.With(trashRL.Middleware).Post("/", shareHandler.Create)
			r.Get("/", shareHandler.List)
			r.Get("/by-path", shareHandler.GetByPath)
			r.Get("/count", shareHandler.Count)
			r.Delete("/{id}", shareHandler.Delete)
		})

		r.Get("/settings", settingsHandler.GetAll)
		r.Patch("/settings", settingsHandler.Update)

		r.Get("/storage", storageHandler.GetUsage)

		r.Route("/tokens", func(r chi.Router) {
			r.With(rl.Middleware).Post("/", tokenHandler.Create)
			r.Get("/", tokenHandler.List)
			r.Delete("/{id}", tokenHandler.Delete)
		})

		r.With(sseCL.Middleware).Get("/changes", changesHandler.Get)
	})

	// Public share API routes (no auth). All read endpoints sit behind
	// streamRL because unauthenticated callers can trigger expensive I/O
	// (recursive zip, transcoding, file reads). /verify keeps shareRL
	// (auth-lockout type) for password brute-force resistance.
	r.With(shareRL.Middleware).Post("/api/public/s/{token}/verify", publicHandler.Verify)
	r.Group(func(r chi.Router) {
		r.Use(streamRL.Middleware)
		r.Get("/api/public/s/{token}", publicHandler.Info)
		r.Group(func(r chi.Router) {
			r.Use(publicDLCL.Middleware, shareDLCL.Middleware, publicDLGlobal.Middleware)
			// No speed floor on raw: a media element reads at playback speed, which can sit under it
			r.With(slowDL).Get("/api/public/s/{token}/zip", publicHandler.DownloadZip)
			r.Get("/api/public/s/{token}/raw", publicHandler.Raw)
			r.Get("/api/public/s/{token}/raw/*", publicHandler.Raw)
			r.With(slowDL).Get("/api/public/s/{token}/dl", publicHandler.Download)
			r.With(slowDL).Get("/api/public/s/{token}/dl/*", publicHandler.Download)
		})
		r.Group(func(r chi.Router) {
			r.Use(publicStreamCL.Middleware, shareStreamCL.Middleware, publicStreamGlobal.Middleware)
			r.Get("/api/public/s/{token}/stream/info", publicHandler.StreamInfo)
			r.Get("/api/public/s/{token}/stream/info/*", publicHandler.StreamInfo)
			r.Get("/api/public/s/{token}/stream/master", publicHandler.StreamMaster)
			r.Get("/api/public/s/{token}/stream/master/*", publicHandler.StreamMaster)
			r.Get("/api/public/s/{token}/stream/playlist/{v}/*", publicHandler.StreamPlaylist)
			r.Get("/api/public/s/{token}/stream/init/{v}/*", publicHandler.StreamInit)
			r.With(slowDL).Get("/api/public/s/{token}/stream/segment/{v}/{n}/*", publicHandler.StreamSegment)
		})
	})

	r.NotFound(apiAware404(web.SPAHandler()))

	// Intercept /api/upload before Chi to avoid path mangling.
	// OPTIONS is answered in-process without auth or CORS headers.
	return apiNoStore(uploadInterceptor(auth, tokens, tus, uploadCL, trustedProxy, requireHTTPS, r))
}

// Mark /api responses uncacheable unless handler overrides; outside chi and pre-normalize, so clean here
func apiNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := path.Clean(r.URL.Path); p == "/api" || strings.HasPrefix(p, "/api/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// uploadInterceptor routes /api/upload requests directly to tusd,
// bypassing Chi's routing which modifies URL paths. uploadCL caps
// concurrent in-flight upload requests per IP. Each tus chunk holds
// disk and goroutine resources for an extended period, so unbounded
// concurrency is a DoS vector even behind admin auth.
func uploadInterceptor(auth middleware.SessionValidator, tokens middleware.TokenValidator, tus http.Handler, uploadCL *middleware.ConcurrencyLimiter, trustedProxy, requireHTTPS bool, next http.Handler) http.Handler {
	stripped := http.StripPrefix("/api/upload/", tus)
	authed := middleware.Recovery(middleware.Logging(normalizePath(validUploadID(middleware.SecurityHeaders(trustedProxy, requireHTTPS)(middleware.Auth(auth, tokens)(uploadCL.Middleware(middleware.CSRF(stripped))))))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/upload" && !strings.HasPrefix(r.URL.Path, "/api/upload/") {
			next.ServeHTTP(w, r)
			return
		}
		slog.Debug("upload interceptor", "method", r.Method, "path", r.URL.Path)
		if r.Method == http.MethodOptions {
			handleUploadPreflight(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
}

// handleUploadPreflight responds to OPTIONS for /api/upload in-process,
// advertising tus capabilities without forwarding to tusd. We deliberately
// emit no CORS headers: same-origin requests don't preflight, and cross-origin
// requests should be blocked. A desktop tus client (no CORS) still works.
func handleUploadPreflight(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Tus-Resumable", "1.0.0")
	w.Header().Set("Tus-Version", "1.0.0")
	w.Header().Set("Tus-Extension", "creation,creation-with-upload,termination")
	w.WriteHeader(http.StatusNoContent)
}

// normalizePath canonicalizes r.URL.Path with path.Clean, resolving "." and
// ".." segments and collapsing double slashes before any routing or
// scope-checking middleware sees the path. A trailing slash on the original
// is preserved: chi's wildcard routes (e.g. /files/*) match /files/ but not
// /files, and the SPA hits /api/files/ for the root listing.
func normalizePath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" {
			next.ServeHTTP(w, r)
			return
		}
		original := r.URL.Path
		cleaned := path.Clean(original)
		if cleaned == "." {
			cleaned = "/"
		}
		if len(original) > 1 && strings.HasSuffix(original, "/") && !strings.HasSuffix(cleaned, "/") {
			cleaned += "/"
		}
		if cleaned == original {
			next.ServeHTTP(w, r)
			return
		}
		r2 := *r
		u := *r.URL
		u.Path = cleaned
		u.RawPath = ""
		r2.URL = &u
		next.ServeHTTP(w, &r2)
	})
}

// tusd generates upload ids from uid.Uid() (hex) but never validates the id it
// reads back off the URL: extractIDFromPath is a bare strings.Trim, and the
// filestore feeds the result straight to filepath.Join. normalizePath alone
// does not cover it because path.Clean does not treat "\" as a separator while
// Windows does, so an encoded "..\" suffix escapes the upload store.
var uploadIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)

// validUploadID rejects any /api/upload/ suffix that is not a bare tus id.
// Runs after normalizePath so "." and ".." segments are already collapsed, and
// inside Logging so rejections are recorded.
func validUploadID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/upload"), "/")
		if !uploadIDPattern.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// apiAware404 returns 404 JSON for any unmatched /api/* path and falls back
// to the SPA for everything else. Without this, requests like /api/garbage
// would return the SPA HTML with 200 OK, masking which endpoints exist.
func apiAware404(spa http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"not found"}`))
			return
		}
		spa(w, r)
	}
}

// optionalAuth tries to load the session but doesn't require it
func optionalAuth(validator middleware.SessionValidator, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("session")
		if err == nil {
			session, _ := validator.ValidateSession(cookie.Value)
			if session != nil {
				ctx := r.Context()
				ctx = middleware.ContextWithSession(ctx, session)
				r = r.WithContext(ctx)
			}
		}
		next(w, r)
	}
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}
