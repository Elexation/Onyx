package storage

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newVersionStore(t *testing.T) (store *VersionStore, data, versions string) {
	t.Helper()
	data, versions = t.TempDir(), t.TempDir()
	store, err := NewVersionStore(data, versions)
	if err != nil {
		t.Fatal(err)
	}
	return store, data, versions
}

// One Linux copy call moves at most 2 GiB. The file is sparse, so it needs little disk.
func TestVersionCopiesFilesOver2GiB(t *testing.T) {
	if runtime.GOOS != "linux" || testing.Short() {
		t.Skip("needs sparse files")
	}
	store, data, versions := newVersionStore(t)
	live := filepath.Join(data, "big.bin")
	const size = 2<<30 + 4096
	f, err := os.Create(live)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("tail"), size-4); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rel, err := store.StoreVersion("/big.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreVersion("/big.bin", rel); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(versions, rel), live} {
		if info, err := os.Stat(p); err != nil || info.Size() != size {
			t.Errorf("%s: %v, err %v, want %d bytes", p, info.Size(), err, size)
		}
	}
}

func TestRestoreVersionKeepsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permissions")
	}
	store, data, _ := newVersionStore(t)
	live := filepath.Join(data, "a.txt")
	if err := os.WriteFile(live, []byte("old"), 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live, 0o664); err != nil {
		t.Fatal(err)
	}
	rel, err := store.StoreVersion("/a.txt", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreVersion("/a.txt", rel); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(live); info.Mode().Perm() != 0o664 {
		t.Errorf("mode after restore %v, want 0664", info.Mode().Perm())
	}
}

func TestStoreVersionFitsLongNames(t *testing.T) {
	store, data, versions := newVersionStore(t)
	name := strings.Repeat("a", 251) + ".txt"
	if err := os.WriteFile(filepath.Join(data, name), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := store.StoreVersion("/"+name, 1700000000000000000)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(versions, rel)); err != nil || string(got) != "x" {
		t.Fatalf("stored version: %q, %v", got, err)
	}
}
