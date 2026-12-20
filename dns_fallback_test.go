package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFallbackNameserver(t *testing.T) {
	if got := fallbackNameserver("8.8.8.8", ""); got != "8.8.8.8:53" {
		t.Errorf("env server: got %q", got)
	}
	if got := fallbackNameserver("9.9.9.9:5353", ""); got != "9.9.9.9:5353" {
		t.Errorf("env server with port: got %q", got)
	}
	if got := fallbackNameserver("", ""); got != "1.1.1.1:53" {
		t.Errorf("default: got %q", got)
	}

	prefix := t.TempDir()
	if err := os.MkdirAll(filepath.Join(prefix, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := "# Termux\nnameserver 8.8.4.4\nnameserver 1.1.1.1\n"
	if err := os.WriteFile(filepath.Join(prefix, "etc", "resolv.conf"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := fallbackNameserver("", prefix); got != "8.8.4.4:53" {
		t.Errorf("termux resolv.conf: got %q", got)
	}
}
