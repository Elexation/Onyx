package storage

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Elexation/onyx/internal/domain"
)

// src holds a file, a file link, a folder link, a loop back to src and a link out of the root
func writeLinkFixture(t *testing.T, outside bool) (*LocalStorage, string) {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"src/sub", "real", "dst"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"src/a.txt", "real/r.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{"src/file": "../real/r.txt", "src/folder": "../real", "src/sub/loop": "../../src"}
	if outside {
		links["src/outside"] = t.TempDir()
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skipf("symlinks not available here: %v", err)
		}
	}
	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })
	return ls, dir
}

func TestFolderLinksOpenOnlyInsideRoot(t *testing.T) {
	ls, dir := writeLinkFixture(t, true)
	for name, target := range map[string]string{
		"src/absolute": filepath.Join(dir, "real"), "src/top": "..", "src/broken": "gone", "src/through": "folder",
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	items, err := ls.ListDir("/src")
	if err != nil {
		t.Fatal(err)
	}
	folders := map[string]bool{}
	for _, it := range items {
		folders[it.Name] = it.IsDir
		if it.Name == "folder" && it.ItemCount != 1 {
			t.Errorf("folder link shows %d items, want 1", it.ItemCount)
		}
	}
	for name, want := range map[string]string{
		"sub": "", "a.txt": "", "file": "", "broken": "", "outside": "", "sub/loop": "/src", "sub/loop/sub": "/src/sub",
		"folder": "/real", "absolute": "/real", "through": "/real", "top": "/", "folder/r.txt": "", "missing": "",
	} {
		got, ok := ls.FolderBehindLink("/src/" + name)
		if got != want || ok != (want != "") {
			t.Errorf("%s leads to %q, %v, want %q", name, got, ok, want)
		}
		if listed, found := folders[name]; found && listed != (want != "" || name == "sub") {
			t.Errorf("%s listed as folder=%v", name, listed)
		}
	}
	for _, stat := range []func(string) (*domain.FileInfo, error){ls.Stat, ls.Lstat} {
		if info, err := stat("/"); err != nil || info.Path != "/" {
			t.Errorf("root: %+v, %v, want path /", info, err)
		}
	}
	for _, name := range []string{"folder", "absolute", "outside"} {
		if res := ls.Delete([]string{"/src/" + name}); !res[0].Success {
			t.Fatalf("delete %s: %+v", name, res)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "real", "r.txt")); err != nil {
		t.Fatalf("deleting a link reached the real folder: %v", err)
	}
}

func TestCopyKeepsFolderLinks(t *testing.T) {
	ls, dir := writeLinkFixture(t, true)
	if res := ls.Copy(t.Context(), []string{"/src", "/src/folder"}, "/dst"); !res[0].Success || !res[1].Success {
		t.Fatalf("copy: %+v", res)
	}
	for _, name := range []string{"src/folder", "src/sub/loop", "src/outside", "folder"} {
		info, err := os.Lstat(filepath.Join(dir, "dst", name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s copied as %v, want a link", name, info.Mode())
		}
	}
	info, err := os.Lstat(filepath.Join(dir, "dst", "src", "file"))
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("file link copied as %v (err %v), want a plain file", info, err)
	}
}

func TestCopyFailureLeavesNothingBehind(t *testing.T) {
	ls, dir := writeLinkFixture(t, false)
	if err := os.WriteFile(filepath.Join(dir, "blocker"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The rename onto a file fails after the whole tree was copied
	if err := ls.copyOne(t.Context(), "src", "blocker", false); err == nil {
		t.Fatal("copy over a file succeeded")
	}
	left, err := filepath.Glob(filepath.Join(dir, ".onyx-tmp-*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind %v (err %v)", left, err)
	}
}

func TestWriteZipFolderLinks(t *testing.T) {
	for _, tc := range []struct {
		forShare bool
		want     []string
	}{
		{false, []string{"src/", "src/a.txt", "src/file", "src/folder/", "src/folder/r.txt", "src/sub/"}},
		{true, []string{"src/", "src/a.txt", "src/sub/"}},
	} {
		ls, _ := writeLinkFixture(t, true)
		var buf bytes.Buffer
		if err := ls.WriteZip(&buf, []string{"/src"}, tc.forShare); err != nil {
			t.Fatal(err)
		}
		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range zr.File {
			names = append(names, f.Name)
			if f.Name != "src/file" {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(rc)
			rc.Close()
			if !f.Mode().IsRegular() || string(body) != "real/r.txt" {
				t.Errorf("file link zipped as %v %q, want a plain file", f.Mode(), body)
			}
		}
		slices.Sort(names)
		if !slices.Equal(names, tc.want) {
			t.Errorf("forShare=%v: entries %v, want %v", tc.forShare, names, tc.want)
		}
	}
}
