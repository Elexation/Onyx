package handler

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
)

// A zip that fails midway must reach the client as a failed transfer, not a 200 that looks complete
func TestDownloadZipAbortsOnFailure(t *testing.T) {
	// Socket paths have a short length limit
	dir, err := os.MkdirTemp("", "zip")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	folder := filepath.Join(dir, "folder")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), make([]byte, 256<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	// A socket can't be opened as a file, even by root
	sock, err := net.Listen("unix", filepath.Join(folder, "b.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	ls, err := storage.NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Close()

	h := NewFileHandler(service.NewFileService(ls))
	srv := httptest.NewServer(middleware.Recovery(http.HandlerFunc(h.DownloadZip)))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/download/zip?path=/folder")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatalf("client read a complete %d response from a failed zip", resp.StatusCode)
	}
}
