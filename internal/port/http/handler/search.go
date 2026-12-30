package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"unicode/utf8"

	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/service"
)

type SearchHandler struct {
	search *service.SearchService
}

func NewSearchHandler(search *service.SearchService) *SearchHandler {
	return &SearchHandler{search: search}
}

func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"results": []domain.SearchResult{},
			"total":   0,
		})
		return
	}

	// Characters, not bytes, to match the search box's maxlength
	if utf8.RuneCountInString(query) > service.MaxSearchQueryLen {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "search query too long"})
		return
	}

	results, total, err := h.search.Search(r.Context(), query, 20)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, service.ErrSearchTooSlow) {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search took too long, try a longer or more specific name"})
			return
		}
		slog.Warn("search failed", "query", query, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "search failed"})
		return
	}
	if results == nil {
		results = []domain.SearchResult{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"total":   total,
	})
}
