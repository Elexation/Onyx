package handler

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/domain"
	"github.com/Elexation/onyx/internal/service"
)

func TestShareIgnoresLinks(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"shared/sub", "private"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"shared/a.txt", "shared/sub/b.txt", "private/secret.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"shared/filelink":     "../private/secret.txt",
		"shared/folderlink":   "../private",
		"shared/sub/filelink": "../../private/secret.txt",
		"sharedlink":          "shared",
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skipf("symlinks not available here: %v", err)
		}
	}
	ls, err := storage.NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })
	h := &PublicHandler{files: service.NewFileService(ls)}

	// Sharing a link itself is the admin's choice, so /sharedlink still works
	for _, root := range []string{"/shared", "/sharedlink"} {
		link := &domain.ShareLink{FilePath: root, IsDir: true}
		for sub, want := range map[string]bool{
			"/a.txt":                 true,
			"/sub/b.txt":             true,
			"/missing.txt":           true,
			"/filelink":              false,
			"/folderlink":            false,
			"/folderlink/secret.txt": false,
			"/sub/filelink":          false,
		} {
			if _, ok := h.shareTarget(link, sub); ok != want {
				t.Errorf("%s%s allowed=%v, want %v", root, sub, ok, want)
			}
		}
		rec := httptest.NewRecorder()
		h.writeShareInfo(rec, link)
		body := rec.Body.String()
		if !strings.Contains(body, `"a.txt"`) || !strings.Contains(body, `"sub"`) || strings.Contains(body, "filelink") || strings.Contains(body, "folderlink") {
			t.Errorf("%s listing: %s", root, body)
		}
	}
}
