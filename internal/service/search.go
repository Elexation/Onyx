package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Elexation/onyx/internal/domain"
)

// MaxSearchQueryLen caps the q parameter; each token becomes an FTS5 prefix phrase.
const MaxSearchQueryLen = 256

const (
	searchTimeout = 5 * time.Second
	// Fewer than the database's connections, so searches can't stall sign-in and shares
	maxSearches = 2
)

// ErrSearchTooSlow: the search was cut off so it could not hold up the rest of the app
var ErrSearchTooSlow = errors.New("search took too long")

type SearchService struct {
	repo  SearchRepo
	slots chan struct{}
}

func NewSearchService(repo SearchRepo) *SearchService {
	return &SearchService{repo: repo, slots: make(chan struct{}, maxSearches)}
}

func (s *SearchService) Search(ctx context.Context, query string, limit int) ([]domain.SearchResult, int, error) {
	if len(strings.TrimSpace(query)) < 1 {
		return nil, 0, nil
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	tooSlow := func() bool { return parent.Err() == nil && ctx.Err() != nil }
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		if tooSlow() {
			return nil, 0, ErrSearchTooSlow
		}
		return nil, 0, ctx.Err()
	}
	results, total, err := s.repo.Search(ctx, query, limit)
	if err != nil && tooSlow() {
		return nil, 0, ErrSearchTooSlow
	}
	return results, total, err
}
