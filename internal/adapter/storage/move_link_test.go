package storage

import (
	"os"
	"path/filepath"
	"testing"
)

// A link and the file it points at are two entries, so neither may replace the other
func TestMoveKeepsLinkTarget(t *testing.T) {
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(data, "a", "f.txt")
	if err := os.WriteFile(real, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("a", "f.txt"), filepath.Join(data, "f.txt")); err != nil {
		t.Skipf("symlinks not available here: %v", err)
	}
	s, err := NewLocalStorage(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if res := s.Move([]string{"/f.txt"}, "/a"); res[0].Success {
		t.Error("link moved over its target")
	}
	if got, err := os.ReadFile(real); err != nil || string(got) != "content" {
		t.Fatalf("target after the move: %q, %v", got, err)
	}
}

func TestMoveRefusesHardlinkTwin(t *testing.T) {
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(data, "f.txt"), filepath.Join(data, "a", "f.txt")); err != nil {
		t.Skipf("hardlinks not available here: %v", err)
	}
	s, err := NewLocalStorage(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if res := s.Move([]string{"/f.txt"}, "/a"); res[0].Success {
		t.Error("move over a hardlink of the same file reported success")
	}
}
