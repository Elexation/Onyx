package database

import (
	"path/filepath"
	"testing"

	"github.com/Elexation/onyx/internal/domain"
)

// Uploads can save several versions of a file within one second
func TestVersionsInOneSecondKeepSaveOrder(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "onyx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	repo := NewVersionRepo(db)
	for _, p := range []string{"a.1", "a.2", "a.3"} {
		if err := repo.Insert(&domain.FileVersion{FilePath: "/a", VersionPath: p, CreatedAt: 100}); err != nil {
			t.Fatal(err)
		}
	}

	newest, err := repo.ListByPath("/a")
	if err != nil {
		t.Fatal(err)
	}
	oldest, err := repo.ListOldestFirst()
	if err != nil {
		t.Fatal(err)
	}
	if len(newest) != 3 || newest[0].VersionPath != "a.3" || newest[2].VersionPath != "a.1" {
		t.Errorf("newest first: %+v", newest)
	}
	if len(oldest) != 3 || oldest[0].VersionPath != "a.1" || oldest[2].VersionPath != "a.3" {
		t.Errorf("oldest first: %+v", oldest)
	}
}
