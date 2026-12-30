package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
)

type TokenHandler struct {
	tokens *service.TokenService
	auth   *service.AuthService
	rl     *middleware.RateLimiter
}

func NewTokenHandler(tokens *service.TokenService, auth *service.AuthService, rl *middleware.RateLimiter) *TokenHandler {
	return &TokenHandler{tokens: tokens, auth: auth, rl: rl}
}

// Create handles POST /api/tokens
func (h *TokenHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string `json:"name"`
		Scope     string `json:"scope"`
		ExpiresAt *int64 `json:"expiresAt"`
		Password  string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if utf8.RuneCountInString(req.Name) > 255 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name must not exceed 255 characters"})
		return
	}
	if !domain.IsValidTokenScope(req.Scope) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid scope"})
		return
	}

	// A token outlives the session, so a hijacked session alone must not be able to make one
	if len(req.Password) > 1024 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "incorrect password"})
		return
	}
	passwordHash, err := h.auth.CheckPassword(r.Context(), req.Password)
	if err != nil {
		slog.Warn("token create: password check failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create token"})
		return
	}
	if passwordHash == "" {
		slog.Info("security_event", "event", "token_create_password_rejected")
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "incorrect password"})
		return
	}
	h.rl.RecordSuccess(r)

	tok, fullToken, err := h.tokens.Create(req.Name, req.Scope, req.ExpiresAt, passwordHash)
	if err != nil {
		msg := err.Error()
		switch {
		case errors.Is(err, domain.ErrPasswordChanged):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "incorrect password"})
		case errors.Is(err, service.ErrTokenLimit):
			writeJSON(w, http.StatusConflict, map[string]string{"error": msg})
		case msg == "expiration must be in the future":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		default:
			slog.Warn("token create failed", "name", req.Name, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create token"})
		}
		return
	}

	slog.Info("security_event", "event", "token_create", "name", req.Name)
	noStore(w)
	tok.Token = fullToken
	writeJSON(w, http.StatusCreated, tok)
}

// List handles GET /api/tokens
func (h *TokenHandler) List(w http.ResponseWriter, r *http.Request) {
	tokens, err := h.tokens.List()
	if err != nil {
		slog.Warn("token list failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list tokens"})
		return
	}
	if tokens == nil {
		tokens = []domain.PersonalAccessToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens, "max": service.MaxActiveTokens})
}

// Delete handles DELETE /api/tokens/{id}
func (h *TokenHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	if err := h.tokens.Delete(id); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "token not found"})
			return
		}
		slog.Warn("token delete failed", "id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete token"})
		return
	}

	slog.Info("security_event", "event", "token_delete", "id", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
