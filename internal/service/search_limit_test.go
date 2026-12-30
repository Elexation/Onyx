package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Elexation/onyx/internal/domain"
)

type stuckSearchRepo struct{ SearchRepo }

func (stuckSearchRepo) Search(ctx context.Context, _ string, _ int) ([]domain.SearchResult, int, error) {
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

func TestSearchGivesUpOnlyWhenTooSlow(t *testing.T) {
	s := NewSearchService(stuckSearchRepo{})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := s.Search(ctx, "a", 10); errors.Is(err, ErrSearchTooSlow) || err == nil {
		t.Errorf("caller left: got %v", err)
	}
	started := time.Now()
	if _, _, err := s.Search(t.Context(), "a", 10); !errors.Is(err, ErrSearchTooSlow) {
		t.Errorf("slow search: got %v", err)
	}
	if d := time.Since(started); d > searchTimeout+2*time.Second {
		t.Errorf("gave up after %v", d)
	}
}
