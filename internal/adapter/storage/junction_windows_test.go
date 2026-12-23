package storage

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestCopyKeepsJunctions(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"src", "real", "dst"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "r.txt"), []byte("r"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "src", "j"), filepath.Join(dir, "real")).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })

	if res := ls.Copy([]string{"/src"}, "/dst"); !res[0].Success {
		t.Fatalf("copy: %+v", res[0])
	}
	want, err := os.Readlink(filepath.Join(dir, "src", "j"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(dir, "dst", "src", "j")); err != nil || got != want {
		t.Fatalf("copied junction points at %q (err %v), want %q", got, err, want)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "dst", "src", "j", "r.txt")); err != nil || string(got) != "r" {
		t.Fatalf("read through the copied junction: %q, %v", got, err)
	}
}

// The root follows no junction, since each holds an absolute path
func TestWriteZipSkipsJunctions(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone")
	for name, target := range map[string]string{"outside": t.TempDir(), "broken": gone} {
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(src, name), target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v %s", err, out)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })

	var buf bytes.Buffer
	if err := ls.WriteZip(&buf, []string{"/src"}, false); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if want := []string{"src/", "src/a.txt"}; !slices.Equal(names, want) {
		t.Fatalf("entries %v, want %v", names, want)
	}
}
