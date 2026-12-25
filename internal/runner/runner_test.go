package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/diff"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/llmproxy"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/redact"
)

// TestMain lets the test binary play the agent.
func TestMain(m *testing.M) {
	switch os.Getenv("AGENTREPLAY_TEST_AGENT") {
	case "":
		os.Exit(m.Run())
	case "ask":
		resp, err := http.Post(os.Getenv("ANTHROPIC_BASE_URL")+"/v1/messages", "application/json",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"the password is hunter2"}]}`))
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
	case "sleep":
		os.WriteFile(os.Getenv("AGENTREPLAY_TEST_STARTED"), nil, 0o600)
		time.Sleep(time.Minute)
	}
}

func options(t *testing.T, mode, agent string) Options {
	t.Setenv("AGENTREPLAY_TEST_AGENT", agent)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
	}))
	t.Cleanup(up.Close)
	return Options{Mode: mode, Key: []byte("k"), Agent: []string{os.Args[0]}, Timeout: 30 * time.Second, AgentOut: io.Discard,
		Upstream: map[string]string{llmproxy.Anthropic: up.URL}}
}

// A pattern can be the secret itself. It must not be readable in any cassette, and
// replay and test must still redact with it.
func TestOwnPatternsStayOutOfTheCassette(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, "rules.yaml")
	os.WriteFile(rules, []byte("patterns: [hunter2]\n"), 0o600)
	base, cand := filepath.Join(dir, "base.jsonl"), filepath.Join(dir, "cand.jsonl")

	o := options(t, "record", "ask")
	o.Out, o.RedactPath = base, rules
	if rep := Run(o); rep.Verdict != diff.Recorded {
		t.Fatalf("record: %+v", rep)
	}
	o = options(t, "replay", "ask")
	o.Baseline = base
	if rep := Run(o); rep.Verdict != diff.Same {
		t.Errorf("replay: %+v", rep)
	}
	o = options(t, "test", "ask")
	o.Baseline, o.Out = base, cand
	if rep := Run(o); rep.Verdict != diff.Same {
		t.Errorf("test: %+v", rep)
	}
	for _, p := range []string{base, cand} {
		raw, _ := os.ReadFile(p)
		if len(raw) == 0 || strings.Contains(string(raw), "hunter2") {
			t.Errorf("%s: %s", filepath.Base(p), raw)
		}
		if evs, err := cassette.ReadFile(p); err != nil || evs[0].SchemaVersion != cassette.SealedVersion {
			t.Errorf("%s: an older build must refuse this file: %v", filepath.Base(p), err)
		}
	}
}

// Cassettes from before the patterns were sealed hold them in the clear. They must
// still replay, and a test run must not copy the pattern into the new file.
func TestOldCassetteWithReadablePatterns(t *testing.T) {
	dir := t.TempDir()
	base, cand := filepath.Join(dir, "base.jsonl"), filepath.Join(dir, "cand.jsonl")
	rules := redact.Rules{Patterns: []string{"hunter2"}}.WithDefaults()
	w, _ := cassette.Create(base, true)
	w.Write(&cassette.Event{EventType: cassette.Header, Meta: toMeta(cassette.HeaderMeta{Mode: "record", KeyCheck: redact.KeyCheck([]byte("k")), Rules: rules})})
	w.Write(&cassette.Event{EventType: cassette.LLMExchange, ConnectionID: llmproxy.ConnAnthropic, Protocol: llmproxy.Anthropic,
		Request: []byte(`{}`), Response: []byte(`{"status":200,"body":{"content":[{"type":"text","text":"ok"}]}}`)})
	w.Write(&cassette.Event{EventType: cassette.AgentExit, Meta: map[string]any{"code": 0}})
	w.Close()

	o := options(t, "test", "ask")
	o.Baseline, o.Out = base, cand
	if rep := Run(o); rep.Verdict != diff.Same {
		t.Errorf("%+v", rep)
	}
	if raw, _ := os.ReadFile(cand); len(raw) == 0 || strings.Contains(string(raw), "hunter2") {
		t.Errorf("%s", raw)
	}
}

func TestInterruptDeletesTheKeyFile(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(name, tmp)
	}
	started, mcp := filepath.Join(dir, "started"), filepath.Join(dir, "mcp.json")
	t.Setenv("AGENTREPLAY_TEST_STARTED", started)
	os.WriteFile(mcp, []byte(`{"mcpServers":{}}`), 0o600)
	o := options(t, "record", "sleep")
	o.Out, o.MCPConfig, o.ShimCmd = filepath.Join(dir, "c.jsonl"), mcp, []string{"agentreplay", "mcp-shim"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := run(ctx, o); done <- err }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
	if keys, _ := filepath.Glob(filepath.Join(tmp, "agentreplay-*", "key")); len(keys) != 1 {
		t.Fatalf("want one key file during the run, got %v", keys)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Errorf("got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not stop")
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "agentreplay-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
