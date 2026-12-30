package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Elexation/onyx/internal/domain"
)

const MaxActiveTokens = 50

var ErrTokenLimit = fmt.Errorf("maximum of %d active tokens reached. Revoke one to create another", MaxActiveTokens)

type TokenRepo interface {
	// Create inserts only while fewer than maxActive unexpired tokens exist. False if at the cap.
	// domain.ErrPasswordChanged if passwordHash is no longer the stored one.
	Create(name, tokenHash, tokenLast8, scope string, createdAt int64, expiresAt *int64, maxActive int, passwordHash string) (int64, bool, error)
	GetByTokenHash(tokenHash string) (*domain.PersonalAccessToken, error)
	List() ([]domain.PersonalAccessToken, error)
	Delete(id int64) error
	DeleteAll() (int64, error)
	CountActive(now int64) (int64, error)
	UpdateLastUsed(id, ts int64) error
	DeleteExpired(now int64) (int64, error)
}

type TokenService struct {
	repo   TokenRepo
	events EventRecorder
}

func NewTokenService(repo TokenRepo) *TokenService {
	return &TokenService{repo: repo}
}

func (s *TokenService) SetEvents(r EventRecorder) {
	s.events = r
}

// Create generates a new PAT. expiresAt is an absolute unix seconds timestamp;
// pass nil for no expiry.
func (s *TokenService) Create(name, scope string, expiresAt *int64, passwordHash string) (*domain.PersonalAccessToken, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", fmt.Errorf("name is required")
	}
	if utf8.RuneCountInString(name) > 255 {
		return nil, "", fmt.Errorf("name must not exceed 255 characters")
	}
	if !domain.IsValidTokenScope(scope) {
		return nil, "", fmt.Errorf("invalid scope")
	}

	now := time.Now().Unix()
	if expiresAt != nil && *expiresAt <= now {
		return nil, "", fmt.Errorf("expiration must be in the future")
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, "", fmt.Errorf("generate token: %w", err)
	}
	fullToken := "onyx_" + base64.RawURLEncoding.EncodeToString(tokenBytes)

	hash := sha256.Sum256([]byte(fullToken))
	tokenHash := hex.EncodeToString(hash[:])
	tokenLast8 := fullToken[len(fullToken)-8:]

	id, created, err := s.repo.Create(name, tokenHash, tokenLast8, scope, now, expiresAt, MaxActiveTokens, passwordHash)
	if err != nil {
		return nil, "", err
	}
	if !created {
		return nil, "", ErrTokenLimit
	}

	tok := &domain.PersonalAccessToken{
		ID:         id,
		Name:       name,
		TokenLast8: tokenLast8,
		Scope:      scope,
		CreatedAt:  now,
	}
	if expiresAt != nil {
		tok.ExpiresAt = *expiresAt
	}
	recordIf(s.events, "token.changed", TokenChangedPayload{Kind: "create", ID: id})
	return tok, fullToken, nil
}

// ValidateToken takes a raw token string, verifies it against the database,
// checks expiry, and updates last_used_at. Returns nil, nil if the token
// does not exist or is expired.
func (s *TokenService) ValidateToken(token string) (*domain.PersonalAccessToken, error) {
	if !strings.HasPrefix(token, "onyx_") {
		return nil, nil
	}
	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	tok, err := s.repo.GetByTokenHash(tokenHash)
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}

	now := time.Now().Unix()
	if tok.ExpiresAt > 0 && tok.ExpiresAt < now {
		return nil, nil
	}

	// Throttle last_used_at writes to once per minute
	if now-tok.LastUsedAt > 60 {
		if err := s.repo.UpdateLastUsed(tok.ID, now); err != nil {
			slog.Warn("failed to update token last_used_at", "id", tok.ID, "error", err)
		}
		tok.LastUsedAt = now
	}

	return tok, nil
}

func (s *TokenService) List() ([]domain.PersonalAccessToken, error) {
	return s.repo.List()
}

func (s *TokenService) Delete(id int64) error {
	if err := s.repo.Delete(id); err != nil {
		return err
	}
	recordIf(s.events, "token.changed", TokenChangedPayload{Kind: "revoke", ID: id})
	return nil
}

func (s *TokenService) DeleteAll() (int64, error) {
	n, err := s.repo.DeleteAll()
	if err == nil && n > 0 {
		recordIf(s.events, "token.changed", TokenChangedPayload{Kind: "revoke"})
	}
	return n, err
}

func (s *TokenService) Count() (int64, error) {
	return s.repo.CountActive(time.Now().Unix())
}

// CheckScope is a method wrapper over the package-level CheckScope helper so
// that TokenService satisfies the TokenValidator interface consumed by the
// auth middleware without forcing the middleware to import this package.
func (s *TokenService) CheckScope(scope, method, path string) bool {
	return CheckScope(scope, method, path)
}

func (s *TokenService) CleanExpired() {
	n, err := s.repo.DeleteExpired(time.Now().Unix())
	if err != nil {
		slog.Warn("token cleanup failed", "error", err)
		return
	}
	if n > 0 {
		slog.Info("cleaned up expired tokens", "count", n)
		recordIf(s.events, "token.changed", TokenChangedPayload{Kind: "expired"})
	}
}

func (s *TokenService) StartCleanup(interval time.Duration) {
	go func() {
		s.CleanExpired()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			s.CleanExpired()
		}
	}()
}

// CheckScope decides whether a given (scope, method, path) combination is
// allowed for a bearer-authenticated request. Admin-only endpoints
// (/api/tokens, /api/auth, /api/settings, /api/changes) are blocked for all
// bearer tokens regardless of scope; they require a real browser session.
// Permanent file deletes and upload replaces are refused in their handlers, which see the body.
func CheckScope(scope, method, path string) bool {
	// Admin endpoints are never accessible via bearer token, even with full scope.
	// A leaked token must not be able to create more tokens, change the password,
	// alter server settings, or watch the change feed.
	if strings.HasPrefix(path, "/api/tokens") ||
		strings.HasPrefix(path, "/api/auth") ||
		strings.HasPrefix(path, "/api/settings") ||
		strings.HasPrefix(path, "/api/changes") {
		return false
	}
	// Share links outlive a revoked token, and purging trash or versions can't be undone
	if (method == http.MethodPost && (path == "/api/shares" || path == "/api/shares/")) ||
		(method == http.MethodDelete && (strings.HasPrefix(path, "/api/trash") || strings.HasPrefix(path, "/api/versions"))) {
		return false
	}

	switch scope {
	case domain.ScopeFull:
		return true

	case domain.ScopeRead:
		return method == http.MethodGet || method == http.MethodHead

	case domain.ScopeUpload:
		// Reads needed to navigate and locate upload targets.
		if method == http.MethodGet || method == http.MethodHead {
			return true
		}
		// tus resumable-upload protocol uses POST (create), PATCH (append),
		// HEAD (resume), DELETE (cancel) on /api/upload/*.
		if strings.HasPrefix(path, "/api/upload") {
			return true
		}
		// Directory creation is needed so upload scripts can create their
		// target folders before uploading.
		if method == http.MethodPost && (path == "/api/files/mkdir" || path == "/api/files/check-conflicts") {
			return true
		}
		return false
	}
	return false
}
