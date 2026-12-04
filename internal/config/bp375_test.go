package config

import (
	"os"
	"path/filepath"
	"testing"
)

// BP-375: a UTF-8 BOM from Windows Notepad must not break config loading.
func TestBP375LoadConfigWithBOM(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte("\xef\xbb\xbf{\"listen\":\"127.0.0.1:1\"}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load with BOM: %v", err)
	}
	if cfg.Listen != "127.0.0.1:1" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
}
