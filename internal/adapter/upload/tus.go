package upload

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tus/tusd/v2/pkg/filelocker"
	"github.com/tus/tusd/v2/pkg/filestore"
	tusd "github.com/tus/tusd/v2/pkg/handler"

	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/service"
)

// Client-facing finalize errors. tusd writes the error message verbatim into
// the response body, so these stay generic; details go to slog only.
var (
	errUploadConflict = tusd.NewError("ERR_UPLOAD_CONFLICT", "file already exists", http.StatusUnprocessableEntity)
	errDestIsFolder   = tusd.NewError("ERR_DEST_IS_FOLDER", "a folder with this name already exists", http.StatusUnprocessableEntity)
	errPathBlocked    = tusd.NewError("ERR_PATH_BLOCKED", "a file with this name already exists in the path", http.StatusUnprocessableEntity)
	errFileInUse      = tusd.NewError("ERR_FILE_IN_USE", "file is in use, try again", http.StatusUnprocessableEntity)
	errInvalidPath    = tusd.NewError("ERR_INVALID_UPLOAD_PATH", "invalid upload path", http.StatusBadRequest)
	errFinalizeFailed = tusd.NewError("ERR_FINALIZE_FAILED", "could not finalize upload", http.StatusInternalServerError)
	// 403, not 409 or 5xx, so tus clients don't retry it
	errReplaceNotAllowed = tusd.NewError("ERR_REPLACE_NOT_ALLOWED", "upload-scope tokens cannot replace existing files", http.StatusForbidden)
)

// Upload tokens add files but never overwrite one. Checked at create and at finalize, since another token may finish the upload.
func replaceForbidden(hook tusd.HookEvent) bool {
	return hook.Upload.MetaData["conflictStrategy"] == "replace" &&
		hook.Context != nil && domain.TokenScopeFromContext(hook.Context) == domain.ScopeUpload
}

// TusHandler wraps tusd to provide resumable file uploads.
type TusHandler struct {
	handler  *tusd.Handler
	storedir string
	settings *service.SettingsService
}

// NewTusHandler creates a tusd handler backed by local disk storage.
// storeDir is the directory for incomplete uploads (e.g. /cache/uploads).
func NewTusHandler(storeDir string, basePath string, files *service.FileService, settings *service.SettingsService, trustedProxy bool) (*TusHandler, error) {
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		return nil, fmt.Errorf("create upload store dir: %w", err)
	}

	// Locks from the last run: in a container the new process can have the same id, so they'd look held
	for _, ext := range []string{"*.lock", "*.stop"} {
		left, _ := filepath.Glob(filepath.Join(storeDir, ext))
		for _, p := range left {
			os.Remove(p)
		}
	}

	store := filestore.New(storeDir)
	locker := filelocker.New(storeDir)

	composer := tusd.NewStoreComposer()
	store.UseIn(composer)
	locker.UseIn(composer)

	h, err := tusd.NewHandler(tusd.Config{
		BasePath:      basePath,
		StoreComposer: composer,
		// tusd builds absolute Location headers from r.TLS and r.Host; without
		// forwarded headers, a TLS-terminating proxy with a plain-HTTP upstream
		// gets http:// URLs and the SPA's PATCHes are blocked as mixed content.
		RespectForwardedHeaders: trustedProxy,
		// Finalize runs for every completed upload, so a partial would land as a file
		DisableConcatenation: true,
		// Nothing reads uploads back over tus, and a GET here would serve staged bytes outside the write deadline
		DisableDownload: true,
		// Finalize synchronously, in the request goroutine, before the 204 is
		// returned. This runs up to the client's concurrency wide (not serialized
		// through one channel consumer) and lets a finalize failure propagate to
		// the client as an upload error instead of being silently swallowed.
		PreFinishResponseCallback: func(hook tusd.HookEvent) (tusd.HTTPResponse, error) {
			meta := hook.Upload.MetaData
			uploadID := hook.Upload.ID
			filename := meta["name"]
			targetDir := meta["targetDir"]
			strategy := meta["conflictStrategy"]

			// For folder uploads, relativePath includes subdirectory structure.
			relativePath := meta["relativePath"]
			if relativePath == "" {
				relativePath = filename
			}

			tusFile := filepath.Join(storeDir, uploadID)
			if replaceForbidden(hook) {
				slog.Warn("upload token tried to replace a file", "id", uploadID, "file", filename)
				removeStaged(tusFile)
				return tusd.HTTPResponse{}, errReplaceNotAllowed
			}
			// Lets recoverUploads finish the job if the server stops in here
			if err := os.WriteFile(tusFile+finalizingExt, nil, 0644); err != nil {
				slog.Warn("mark upload as finalizing", "id", uploadID, "error", err)
			}
			finalPath, ferr := files.CompleteUpload(targetDir, relativePath, strategy, tusFile)

			// On success, cleanup of the tus temp file is left to the client's
			// terminate (DELETE), which @uppy/tus always sends once it sees the
			// 204 and removes the file from its queue. Removing it here too
			// would race that DELETE and make it 404. The 24h sweep
			// (cleanupStaleUploads) is the backstop if the client never sends it.
			if ferr != nil {
				slog.Error("finalize upload", "id", uploadID, "file", filename, "error", ferr)
				// The stored upload is byte-complete, so a client retry would
				// HEAD offset==length and report success without finalize ever
				// running. Remove it so retries recreate and re-finalize; the
				// client's best-effort DELETE then 404s harmlessly.
				removeStaged(tusFile)
				// Sanitized errors only: raw ferr text (paths, syscall detail)
				// would be written verbatim into the response body by tusd.
				// Collisions get a non-retryable 422 (NOT 409/5xx; tus clients
				// auto-retry those, and a collision never resolves by retrying).
				switch {
				case errors.Is(ferr, service.ErrUploadConflict):
					return tusd.HTTPResponse{}, errUploadConflict
				case errors.Is(ferr, service.ErrUploadIsDir):
					return tusd.HTTPResponse{}, errDestIsFolder
				case errors.Is(ferr, service.ErrUploadBlockedByFile):
					return tusd.HTTPResponse{}, errPathBlocked
				case errors.Is(ferr, service.ErrUploadInUse):
					return tusd.HTTPResponse{}, errFileInUse
				case errors.Is(ferr, service.ErrUploadInvalidTarget), errors.Is(ferr, service.ErrUploadInvalidPath):
					return tusd.HTTPResponse{}, errInvalidPath
				}
				return tusd.HTTPResponse{}, errFinalizeFailed
			}

			markFinalized(tusFile)
			slog.Info("upload complete", "file", finalPath)
			return tusd.HTTPResponse{}, nil
		},
		PreUploadCreateCallback: func(hook tusd.HookEvent) (tusd.HTTPResponse, tusd.FileInfoChanges, error) {
			meta := hook.Upload.MetaData
			if meta["name"] == "" {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{},
					tusd.NewError("ERR_FILENAME_REQUIRED", "filename metadata is required", http.StatusBadRequest)
			}
			if meta["targetDir"] == "" {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{},
					tusd.NewError("ERR_TARGET_REQUIRED", "targetDir metadata is required", http.StatusBadRequest)
			}
			relativePath := meta["relativePath"]
			if relativePath == "" {
				relativePath = meta["name"]
			}
			// Mirror CompleteUpload's lexical checks so traversal-shaped metadata
			// is refused at create, before any bytes transfer.
			if _, _, err := service.CleanUploadPaths(meta["targetDir"], relativePath); err != nil {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, errInvalidPath
			}
			if replaceForbidden(hook) {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, errReplaceNotAllowed
			}
			if hook.Upload.SizeIsDeferred {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{},
					tusd.NewError("ERR_UPLOAD_SIZE_UNKNOWN", "deferred-length uploads are not allowed", http.StatusBadRequest)
			}
			// Fail closed: this is the only per-file size check
			maxStr, err := settings.Get(domain.SettingUploadMaxSize)
			if err != nil {
				slog.Warn("read upload size cap", "error", err)
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{},
					tusd.NewError("ERR_SETTINGS_UNAVAILABLE", "could not check upload size limit", http.StatusServiceUnavailable)
			}
			maxSize := domain.GetInt64(maxStr)
			if maxSize > 0 && hook.Upload.Size > maxSize {
				return tusd.HTTPResponse{}, tusd.FileInfoChanges{},
					tusd.NewError("ERR_FILE_TOO_LARGE", "file exceeds maximum upload size", http.StatusRequestEntityTooLarge)
			}
			return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create tusd handler: %w", err)
	}

	th := &TusHandler{
		handler:  h,
		storedir: storeDir,
		settings: settings,
	}

	th.recoverUploads(files)
	go th.cleanupStaleUploads()

	return th, nil
}

// Markers beside a byte-complete staged upload
const (
	finalizingExt = ".finalizing"
	doneExt       = ".done"
)

func removeStaged(tusFile string) {
	for _, ext := range []string{"", ".info", finalizingExt, doneExt} {
		os.Remove(tusFile + ext)
	}
}

func markFinalized(tusFile string) {
	if err := os.Rename(tusFile+finalizingExt, tusFile+doneExt); err != nil {
		slog.Warn("mark upload as finalized", "file", tusFile, "error", err)
	}
}

// recoverUploads handles uploads whose bytes all arrived before the server stopped. tusd tells a resuming client they
// succeeded, so finish them, or drop them so the client sends them again.
func (t *TusHandler) recoverUploads(files *service.FileService) {
	infos, _ := filepath.Glob(filepath.Join(t.storedir, "*.info"))
	for _, infoPath := range infos {
		tusFile := strings.TrimSuffix(infoPath, ".info")
		var up tusd.FileInfo
		data, err := os.ReadFile(infoPath)
		if err != nil || json.Unmarshal(data, &up) != nil {
			continue
		}
		if st, err := os.Stat(tusFile); err != nil || st.Size() != up.Size {
			continue
		}
		if _, err := os.Stat(tusFile + doneExt); err == nil {
			continue
		}
		if _, err := os.Stat(tusFile + finalizingExt); err != nil {
			slog.Warn("upload was never finalized, dropping it so the client sends it again", "id", up.ID)
			removeStaged(tusFile)
			continue
		}
		rel := up.MetaData["relativePath"]
		if rel == "" {
			rel = up.MetaData["name"]
		}
		finalPath, err := files.CompleteUpload(up.MetaData["targetDir"], rel, up.MetaData["conflictStrategy"], tusFile)
		if err != nil {
			slog.Error("finalize interrupted upload", "id", up.ID, "error", err)
			removeStaged(tusFile)
			continue
		}
		markFinalized(tusFile)
		slog.Info("interrupted upload complete", "file", finalPath)
	}
}

func (t *TusHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t.handler.ServeHTTP(w, r)
	if id := strings.Trim(r.URL.Path, "/"); r.Method == http.MethodDelete && id != "" {
		t.removeOrphanMarkers(id)
	}
}

func (t *TusHandler) removeOrphanMarkers(id string) {
	tusFile := filepath.Join(t.storedir, id)
	if _, err := os.Lstat(tusFile); os.IsNotExist(err) {
		os.Remove(tusFile + doneExt)
		os.Remove(tusFile + finalizingExt)
	}
}

// cleanupStaleUploads drops staging files idle 24h (1h if empty) and orphaned .info files
func (t *TusHandler) cleanupStaleUploads() {
	t.doCleanup()
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		t.doCleanup()
	}
}

func (t *TusHandler) doCleanup() {
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour)
	emptyCutoff := now.Add(-1 * time.Hour)
	entries, err := os.ReadDir(t.storedir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		// Not entry.Info: Windows leaves the directory entry's size and time behind while a file is being written
		info, err := os.Stat(filepath.Join(t.storedir, name))
		if err != nil {
			continue
		}
		switch filepath.Ext(name) {
		case ".lock", ".stop":
			continue
		case finalizingExt, doneExt:
			t.removeOrphanMarkers(strings.TrimSuffix(name, filepath.Ext(name)))
			continue
		}
		if strings.HasSuffix(name, ".info") {
			// filestore never rewrites .info after creation, so its mtime stays
			// frozen at creation time regardless of upload progress. Staleness
			// keys on the data file; reap a .info alone only once orphaned.
			if _, err := os.Lstat(filepath.Join(t.storedir, strings.TrimSuffix(name, ".info"))); err == nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				os.Remove(filepath.Join(t.storedir, name))
			}
			continue
		}
		// Data-file mtime advances with every written chunk, so this matches
		// only uploads without progress. filestore creates the data file empty
		// at create time, so zero bytes means no chunk ever arrived and there is
		// nothing to resume; reap those sooner than an interrupted transfer.
		stale := cutoff
		if info.Size() == 0 {
			stale = emptyCutoff
		}
		if !info.ModTime().Before(stale) {
			continue
		}
		// Windows refuses while the file is open; its upload is still running then
		if err := os.Remove(filepath.Join(t.storedir, name)); err != nil && !os.IsNotExist(err) {
			continue
		}
		removeStaged(filepath.Join(t.storedir, name))
	}
}

// Close is a no-op placeholder for graceful shutdown.
func (t *TusHandler) Close() {
}
