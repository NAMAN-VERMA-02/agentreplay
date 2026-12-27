package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	case "replace":
		path := os.Getenv("AGENTREPLAY_TEST_OUTPUT")
		if os.Rename(path, path+".moved") != nil || os.WriteFile(path, []byte("replacement"), 0o600) != nil {
			os.Exit(1)
		}
	case "mark":
		if err := os.WriteFile(os.Getenv("AGENTREPLAY_TEST_STARTED"), nil, 0o600); err != nil {
			os.Exit(1)
		}
	case "sleep":
		os.WriteFile(os.Getenv("AGENTREPLAY_TEST_STARTED"), nil, 0o600)
		time.Sleep(time.Minute)
	case "orphan-wrapper":
		// Start a child that outlives this wrapper and writes a marker file.
		// agentreplay must kill the whole tree on timeout, not just this process.
		child := exec.Command(os.Args[0], "-test.run=^$")
		child.Env = append(os.Environ(), "AGENTREPLAY_TEST_AGENT=orphan-child")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		_ = os.WriteFile(os.Getenv("AGENTREPLAY_TEST_STARTED"), []byte(fmt.Sprint(child.Process.Pid)), 0o600)
		time.Sleep(10 * time.Minute)
	case "orphan-child":
		time.Sleep(3 * time.Second)
		_ = os.WriteFile(os.Getenv("AGENTREPLAY_TEST_ORPHAN_FILE"), []byte("orphan"), 0o600)
		time.Sleep(10 * time.Minute)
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
	if _, err := os.Stat(o.Out); !os.IsNotExist(err) {
		t.Errorf("interrupted run left an output file: %v", err)
	}
}

func TestOutputMustBeCreatableBeforeStartingAgent(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	t.Setenv("AGENTREPLAY_TEST_STARTED", started)
	o := options(t, "record", "mark")
	o.Out = filepath.Join(dir, "missing", "record.jsonl")

	if _, err := run(context.Background(), o); err == nil {
		t.Fatal("expected an output creation error")
	}
	if _, err := os.Stat(started); !os.IsNotExist(err) {
		t.Errorf("agent started before output was checked: %v", err)
	}
}

func TestFailedStartRemovesReservedOutput(t *testing.T) {
	dir := t.TempDir()
	o := options(t, "record", "mark")
	o.Out = filepath.Join(dir, "record.jsonl")
	o.Agent = []string{filepath.Join(dir, "no-such-agent")}

	if _, err := run(context.Background(), o); err == nil {
		t.Fatal("expected agent start to fail")
	}
	if _, err := os.Stat(o.Out); !os.IsNotExist(err) {
		t.Errorf("failed run left an output file: %v", err)
	}
}

func TestReplacedOutputIsNotRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows may prevent renaming an open file")
	}
	dir := t.TempDir()
	o := options(t, "record", "replace")
	o.Out = filepath.Join(dir, "record.jsonl")
	t.Setenv("AGENTREPLAY_TEST_OUTPUT", o.Out)

	if _, err := run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "removed or replaced") {
		t.Fatalf("expected a replaced output error, got %v", err)
	}
	content, err := os.ReadFile(o.Out)
	if err != nil || string(content) != "replacement" {
		t.Fatalf("replacement was changed or removed: %q, %v", content, err)
	}
}

func TestTimeoutKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, "orphan.txt")
	started := filepath.Join(dir, "started")
	t.Setenv("AGENTREPLAY_TEST_ORPHAN_FILE", orphan)
	t.Setenv("AGENTREPLAY_TEST_STARTED", started)

	o := options(t, "record", "orphan-wrapper")
	o.Out = filepath.Join(dir, "c.jsonl")
	o.Timeout = 2 * time.Second

	start := time.Now()
	rep := Run(o)
	if rep.Verdict != diff.Inconclusive {
		t.Fatalf("verdict = %s, want inconclusive (%s)", rep.Verdict, rep.Reason)
	}
	foundTimeout := false
	for _, issue := range rep.Issues {
		if issue.Kind == "agent_timeout" {
			foundTimeout = true
			break
		}
	}
	if !foundTimeout {
		t.Fatalf("expected agent_timeout issue, got %+v", rep.Issues)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}

	// The wrapper was killed by the timeout. The child it spawned must not
	// survive and write the marker file after the wrapper exits.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(orphan); err == nil {
			t.Fatalf("orphan child outlived timeout and wrote %s", orphan)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
