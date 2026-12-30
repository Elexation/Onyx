package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSelfSignedCertNeverReplacesHalfAPair(t *testing.T) {
	for _, have := range []string{"tls.crt", "tls.key"} {
		dir := t.TempDir()
		kept := filepath.Join(dir, have)
		if err := os.WriteFile(kept, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ensureSelfSignedCert(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")); err == nil {
			t.Errorf("only %s present: no error", have)
		}
		if got, _ := os.ReadFile(kept); string(got) != "mine" {
			t.Errorf("%s was overwritten", have)
		}
	}
	dir := t.TempDir()
	if err := ensureSelfSignedCert(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")); err != nil {
		t.Errorf("fresh pair: %v", err)
	}
}
