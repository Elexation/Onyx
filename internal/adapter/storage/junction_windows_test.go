package storage

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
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

	if res := ls.Copy(t.Context(), []string{"/src"}, "/dst"); !res[0].Success {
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

func TestReplaceOpenFileReportsInUse(t *testing.T) {
	dir := t.TempDir()
	dst, staged := filepath.Join(dir, "v.mp4"), filepath.Join(t.TempDir(), "staged")
	for p, body := range map[string]string{dst: "old", staged: "new"} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })

	// Opened as ffmpeg does, without delete sharing
	name, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.AdoptFile(staged, "/v.mp4"); !IsInUse(err) {
		t.Errorf("AdoptFile over an open file: %v", err)
	}
	if err := ls.Rename("/v.mp4", "w.mp4"); !IsInUse(err) {
		t.Errorf("Rename of an open file: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "old" {
		t.Errorf("old file: %q, %v", got, err)
	}
	windows.CloseHandle(h)

	if err := ls.AdoptFile(staged, "/v.mp4"); err != nil {
		t.Errorf("AdoptFile once closed: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".onyx-tmp-*")); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
}
