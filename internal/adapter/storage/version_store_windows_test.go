package storage

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRestoreVersionOverOpenFileReportsInUse(t *testing.T) {
	data, versions := t.TempDir(), t.TempDir()
	dst := filepath.Join(data, "a.txt")
	for p, body := range map[string]string{dst: "now", filepath.Join(versions, "a.txt.1"): "old"} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := NewVersionStore(data, versions)
	if err != nil {
		t.Fatal(err)
	}

	// Without delete sharing, as most programs open files
	name, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreVersion("/a.txt", "a.txt.1"); !IsInUse(err) {
		t.Errorf("restore over an open file: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "now" {
		t.Errorf("open file: %q, %v", got, err)
	}
	windows.CloseHandle(h)

	if err := store.RestoreVersion("/a.txt", "a.txt.1"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "old" {
		t.Errorf("restored file: %q, %v", got, err)
	}
}
