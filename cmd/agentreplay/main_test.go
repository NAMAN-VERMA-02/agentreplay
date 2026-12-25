package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerThatDoesNotStartKeepsItsArgumentsPrivate(t *testing.T) {
	dir := t.TempDir()
	key, part := filepath.Join(dir, "key"), filepath.Join(dir, "part.jsonl")
	os.WriteFile(key, []byte("k"), 0o600)
	code := runShim([]string{"--mode", "record", "--conn", "mcp-db", "--run-id", "r", "--part", part, "--key-file", key,
		"--", "no-such-server", "--token", "tok-1", "postgres://admin:hunter2@db/prod"})
	raw, _ := os.ReadFile(part)
	if code == 0 || !strings.Contains(string(raw), "could not start no-such-server") {
		t.Fatalf("exit %d: %s", code, raw)
	}
	if strings.Contains(string(raw), "tok-1") || strings.Contains(string(raw), "hunter2") {
		t.Errorf("arguments reached the cassette: %s", raw)
	}
}
