package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCopyItemRecreatesJunctions(t *testing.T) {
	dir := t.TempDir()
	src, dst, outside := filepath.Join(dir, "src"), filepath.Join(dir, "dst"), filepath.Join(dir, "outside")
	for _, d := range []string{src, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	kept := filepath.Join(outside, "f.txt")
	if err := os.WriteFile(kept, []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(src, "j"), outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	if err := copyItem(src, dst); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(dst, "j")); err != nil || got != outside {
		t.Fatalf("copied junction points at %q (err %v), want %q", got, err, outside)
	}
	// Trash removes the original after copying
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("junction target lost: %v", err)
	}
}

// EvalSymlinks leaves junctions unresolved, so containment must check for them itself
func TestTrashAndVersionsRefuseJunctionPaths(t *testing.T) {
	h := newHistory(t)
	outside := filepath.Join(h.dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "s.txt")
	if err := os.WriteFile(secret, []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", h.path("/j"), outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	if r := h.trash.MoveToTrash([]string{"/j/s.txt"})[0]; r.Success {
		t.Error("trashed a file outside the data folder")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatal(err)
	}
	if err := h.versions.CreateVersion("/j/s.txt"); err == nil {
		t.Error("versioned a file outside the data folder")
	}
	// The junction itself can still be trashed
	if r := h.trash.MoveToTrash([]string{"/j"})[0]; !r.Success {
		t.Error(r.Error)
	}
}
