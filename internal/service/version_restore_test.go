package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Elexation/onyx/internal/adapter/database"
	"github.com/Elexation/onyx/internal/adapter/storage"
)

func TestRestoreVersion_KeepsUploadThatLandsFirst(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(filepath.Join(tmp, "onyx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ls, err := storage.NewLocalStorage(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })
	store, err := storage.NewVersionStore(dataDir, filepath.Join(tmp, ".versions"))
	if err != nil {
		t.Fatal(err)
	}
	versions := NewVersionService(database.NewVersionRepo(db), store, NewSettingsService(&stubSettingsRepo{}), dataDir)
	fs := NewFileService(ls)
	versions.SetPathLocker(fs.LockPath)

	file := filepath.Join(dataDir, "a.txt")
	if err := os.WriteFile(file, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := versions.CreateVersion("/a.txt"); err != nil {
		t.Fatal(err)
	}
	before, err := versions.ListVersions("/a.txt")
	if err != nil || len(before) != 1 {
		t.Fatalf("versions %v, err %v", before, err)
	}

	// An upload finalizing to a.txt holds its lock and lands while the restore waits
	unlock := fs.LockPath("/a.txt")
	done := make(chan error, 1)
	go func() { done <- versions.RestoreVersion(before[0].ID) }()
	select {
	case err := <-done:
		t.Fatalf("restore finished while the path was locked: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.WriteFile(file, []byte("upload"), 0o644); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(file); string(got) != "old" {
		t.Fatalf("restored content %q, want old", got)
	}
	after, err := versions.ListVersions("/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range after {
		if got, _ := os.ReadFile(filepath.Join(tmp, ".versions", v.VersionPath)); string(got) == "upload" {
			return
		}
	}
	t.Fatal("the upload was overwritten without a version of it being kept")
}
