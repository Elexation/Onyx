package handler

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
)

func TestZipByTicket(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	ls, err := storage.NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Close()
	h := NewFileHandler(service.NewFileService(ls))
	prepare := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/download/zip", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.PrepareZip(rec, req)
		return rec
	}
	get := func(ticket string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.DownloadZip(rec, httptest.NewRequest("GET", "/api/download/zip?ticket="+ticket, nil))
		return rec
	}

	var res struct{ Ticket string }
	if rec := prepare(`{"paths":["/a.txt"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("prepare: %d %s", rec.Code, rec.Body)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	// Twice: browsers may ask again to retry or resume
	for range 2 {
		rec := get(res.Ticket)
		if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("download: %d, %v", rec.Code, err)
		}
	}
	h.zipTickets[0].expires = time.Now().Add(-time.Second)
	if rec := get(res.Ticket); rec.Code != http.StatusNotFound {
		t.Fatalf("expired ticket: %d, want 404", rec.Code)
	}
	if rec := prepare(`{"paths":["` + strings.Repeat(`/a","`, maxZipPaths) + `/a"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("too many paths: %d, want 400", rec.Code)
	}
}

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
	// Fails the zip when picked itself, even for root
	sock, err := net.Listen("unix", filepath.Join(dir, "b.sock"))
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

	resp, err := http.Get(srv.URL + "/api/download/zip?path=/folder&path=/b.sock")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatalf("client read a complete %d response from a failed zip", resp.StatusCode)
	}
}
