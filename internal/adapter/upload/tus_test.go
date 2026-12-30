package upload

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	tusd "github.com/tus/tusd/v2/pkg/handler"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/service"
)

// doCleanup splits retention on whether any bytes ever arrived, so the ages
// between the two limits are paired with both a zero-byte and a written data file. partial-fresh is the
// case that fails if the shorter cutoff leaks onto uploads with progress.
func TestDoCleanupRetentionSplit(t *testing.T) {
	dir := t.TempDir()

	write := func(name string, size int, age time.Duration) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}

	write("empty-fresh", 0, 10*time.Minute)
	write("empty-stale", 0, 2*time.Hour)
	write("empty-stale.info", 64, 2*time.Hour)
	write("partial-fresh", 8, 2*time.Hour)
	write("partial-stale", 8, 25*time.Hour)
	write("partial-stale.info", 64, 25*time.Hour)
	write("orphan.info", 64, 25*time.Hour)
	write("live", 8, 10*time.Minute)
	write("live.info", 64, 25*time.Hour)

	(&TusHandler{storedir: dir}).doCleanup()

	want := map[string]bool{
		"empty-fresh":        true,
		"empty-stale":        false,
		"empty-stale.info":   false,
		"partial-fresh":      true,
		"partial-stale":      false,
		"partial-stale.info": false,
		"orphan.info":        false,
		// A frozen .info mtime must not outweigh a live data sibling.
		"live":      true,
		"live.info": true,
	}
	for name, present := range want {
		_, err := os.Lstat(filepath.Join(dir, name))
		if got := err == nil; got != present {
			t.Errorf("%s: present=%v, want %v", name, got, present)
		}
	}
}

func TestDoCleanupKeepsUploadBeingWritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "up")
	if err := os.WriteFile(path+".info", nil, 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	(&TusHandler{storedir: dir}).doCleanup()
	for _, p := range []string{path, path + ".info"} {
		if _, err := os.Lstat(p); err != nil {
			t.Error(err)
		}
	}
}

// tusd reports a byte-complete upload as done, so a restart must finish it or drop it
func TestRestartSettlesCompleteUploads(t *testing.T) {
	stage, data := t.TempDir(), t.TempDir()
	ls, err := storage.NewLocalStorage(data)
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Close()
	put := func(id string, size int64, marker string) {
		t.Helper()
		info, _ := json.Marshal(tusd.FileInfo{ID: id, Size: size, MetaData: tusd.MetaData{"name": id + ".txt", "targetDir": "/"}})
		files := map[string][]byte{id: []byte("body"), id + ".info": info, id + ".lock": []byte("1")}
		if marker != "" {
			files[id+marker] = nil
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(stage, name), body, 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("cut", 4, finalizingExt)
	put("unstarted", 4, "")
	put("finished", 4, doneExt)
	put("partial", 9, "")

	if _, err := NewTusHandler(stage, "/api/upload/", service.NewFileService(ls), nil, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(data, "cut.txt")); err != nil || string(got) != "body" {
		t.Errorf("interrupted upload: %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(data); len(entries) != 1 {
		t.Errorf("data dir has %v, want only cut.txt", entries)
	}
	for id, want := range map[string]bool{"cut": true, "unstarted": false, "finished": true, "partial": true} {
		if _, err := os.Lstat(filepath.Join(stage, id)); (err == nil) != want {
			t.Errorf("%s staged: %v, want %v", id, err == nil, want)
		}
	}
	if locks, _ := filepath.Glob(filepath.Join(stage, "*.lock")); len(locks) != 0 {
		t.Errorf("stale locks left: %v", locks)
	}
}
