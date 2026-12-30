package handler

import (
	"errors"
	"net/http"

	"github.com/Elexation/onyx/internal/service"
)

type UploadHandler struct {
	files *service.FileService
}

func NewUploadHandler(files *service.FileService) *UploadHandler {
	return &UploadHandler{files: files}
}

// CheckConflicts handles POST /api/files/check-conflicts
func (h *UploadHandler) CheckConflicts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetDir string   `json:"targetDir"`
		Paths     []string `json:"paths"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.Paths) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "paths is required"})
		return
	}
	if len(req.Paths) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many paths (max 500)"})
		return
	}
	if req.TargetDir == "" {
		req.TargetDir = "/"
	}

	conflicts, err := h.files.CheckConflicts(req.TargetDir, req.Paths)
	if errors.Is(err, service.ErrUploadInvalidPath) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
		return
	}
	if err != nil {
		writeFileError(w, err)
		return
	}
	if conflicts == nil {
		conflicts = []service.ConflictInfo{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"conflicts": conflicts})
}
