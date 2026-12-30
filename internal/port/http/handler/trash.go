package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/service"
)

type TrashHandler struct {
	trash *service.TrashService
}

func NewTrashHandler(trash *service.TrashService) *TrashHandler {
	return &TrashHandler{trash: trash}
}

// List handles GET /api/trash
func (h *TrashHandler) List(w http.ResponseWriter, r *http.Request) {
	items, err := h.trash.List()
	if err != nil {
		slog.Warn("trash list failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list trash"})
		return
	}
	if items == nil {
		items = []domain.TrashItem{}
	}

	count, err := h.trash.Count()
	if err != nil {
		slog.Warn("trash count failed", "error", err)
		count = len(items)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": count})
}

// Restore handles POST /api/trash/{id}/restore?strategy=replace|keepBoth|skip
func (h *TrashHandler) Restore(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}

	strategy := r.URL.Query().Get("strategy")
	if !validStrategy(strategy) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid strategy"})
		return
	}

	path, err := h.trash.Restore(id, strategy)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "trash item not found"})
			return
		}
		// Conflict path stays 409 for back-compat (the conflict message is
		// already generic and contains no internal paths).
		if isRestoreConflict(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		// Send fixed text; err holds absolute paths
		slog.Warn("trash restore failed", "id", id, "strategy", strategy, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to restore"})
		return
	}

	// Skip only skips when the path is taken; a free path restores normally
	if path == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "skipped"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "restored", "path": path})
}

func validStrategy(s string) bool {
	return s == "" || s == "replace" || s == "keepBoth" || s == "skip"
}

func isRestoreConflict(err error) bool {
	return strings.HasPrefix(err.Error(), "cannot restore: a file or directory already exists")
}

// RestoreMany handles POST /api/trash/restore. Each result is restored, skipped, conflict or failed.
func (h *TrashHandler) RestoreMany(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []struct {
			ID       string `json:"id"`
			Strategy string `json:"strategy"`
		} `json:"items"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if len(body.Items) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "items is required"})
		return
	}
	if len(body.Items) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many items (max 500)"})
		return
	}
	for _, it := range body.Items {
		if !validStrategy(it.Strategy) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid strategy"})
			return
		}
	}

	type result struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	results := make([]result, len(body.Items))
	for i, it := range body.Items {
		status := "restored"
		path, err := h.trash.Restore(it.ID, it.Strategy)
		switch {
		case err == nil && path == "":
			status = "skipped"
		case err != nil && isRestoreConflict(err):
			status = "conflict"
		case err != nil:
			slog.Warn("trash restore failed", "id", it.ID, "strategy", it.Strategy, "error", err)
			status = "failed"
		}
		results[i] = result{ID: it.ID, Status: status}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// CheckRestoreConflicts handles POST /api/trash/check-restore-conflicts
func (h *TrashHandler) CheckRestoreConflicts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	// Cap the per-request id count: each dir id triggers a recursive
	// dirSize walk, so an unbounded array is a disk-I/O DoS vector even
	// behind admin auth (stolen session/PAT). 500 mirrors the spirit of
	// the existing /api/download/zip 1000-paths cap.
	if len(body.IDs) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many ids (max 500)"})
		return
	}
	conflicts, err := h.trash.CheckRestoreConflicts(body.IDs)
	if err != nil {
		slog.Warn("trash restore conflict check failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check conflicts"})
		return
	}
	if conflicts == nil {
		conflicts = []service.RestoreConflict{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"conflicts": conflicts})
}

// PermanentDelete handles DELETE /api/trash/{id}
func (h *TrashHandler) PermanentDelete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}

	if err := h.trash.PermanentDelete(id); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "trash item not found"})
			return
		}
		slog.Warn("trash permanent delete failed", "id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// PermanentDeleteMany handles DELETE /api/trash/items. Answers with the ids still in trash.
func (h *TrashHandler) PermanentDeleteMany(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids is required"})
		return
	}
	if len(body.IDs) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many ids (max 500)"})
		return
	}
	failed := []string{}
	for _, id := range body.IDs {
		if err := h.trash.PermanentDelete(id); err != nil && !errors.Is(err, domain.ErrNotFound) {
			slog.Warn("trash permanent delete failed", "id", id, "error", err)
			failed = append(failed, id)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"failed": failed})
}

// EmptyTrash handles DELETE /api/trash
func (h *TrashHandler) EmptyTrash(w http.ResponseWriter, r *http.Request) {
	failed, err := h.trash.EmptyTrash()
	if err != nil {
		slog.Warn("trash empty failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to empty trash"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "emptied", "failed": failed})
}

// Count handles GET /api/trash/count
func (h *TrashHandler) Count(w http.ResponseWriter, r *http.Request) {
	count, err := h.trash.Count()
	if err != nil {
		slog.Warn("trash count failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to count trash"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]int{"count": count})
}
