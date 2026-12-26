package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/diff"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/fake/mcpserver"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/runner"
)

// The runner starts this binary as the agent, the real shim and a fake MCP server.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp-shim":
			os.Exit(runShim(os.Args[2:]))
		case "test-server":
			if err := mcpserver.Serve(os.Stdin, os.Stdout, false); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		case "test-agent":
			var cfg runner.MCPConfig
			b, err := os.ReadFile(os.Getenv("AGENTREPLAY_MCP_CONFIG"))
			if err != nil || json.Unmarshal(b, &cfg) != nil {
				os.Exit(1)
			}
			s := cfg.MCPServers["s"]
			cmd := exec.Command(s.Command, s.Args...)
			cmd.Stderr = os.Stderr
			cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_files",` +
				`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},` +
				`"arguments":` + os.Args[2] + "}}\n")
			if err := cmd.Run(); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func TestRunnerIgnoresVolatileToolArgument(t *testing.T) {
	dir := t.TempDir()
	config, rules := filepath.Join(dir, "mcp.json"), filepath.Join(dir, "rules.yaml")
	cfg, _ := json.Marshal(runner.MCPConfig{MCPServers: map[string]runner.MCPServer{
		"s": {Command: os.Args[0], Args: []string{"test-server"}},
	}})
	if err := os.WriteFile(config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rules, []byte("ignore: [params.arguments.ts]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base, cand := filepath.Join(dir, "base.jsonl"), filepath.Join(dir, "cand.jsonl")
	run := func(mode, out, args string) diff.Report {
		o := runner.Options{Mode: mode, MCPConfig: config, Out: out, Key: []byte("k"), Timeout: 30 * time.Second,
			ShimCmd: []string{os.Args[0], "mcp-shim"}, Agent: []string{os.Args[0], "test-agent", args}, AgentOut: os.Stderr}
		if mode == "record" {
			o.RedactPath = rules
		} else {
			o.Baseline = base
		}
		return runner.Run(o)
	}
	if r := run("record", base, `{"root":"/allowed-root","query":"report","ts":1}`); r.Verdict != diff.Recorded {
		t.Fatal(diff.Render(r))
	}
	const later = `{"root":"/allowed-root","query":"report","ts":2}`
	if r := run("replay", "", later); r.Verdict != diff.Same {
		t.Error(diff.Render(r))
	}
	if r := run("test", cand, later); r.Verdict != diff.Same {
		t.Error(diff.Render(r))
	}
	for file, ts := range map[string]string{base: "1", cand: "2"} {
		evs, err := cassette.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if calls := diff.ToolCalls(evs); len(calls) != 1 || calls[0].Args["ts"] != json.Number(ts) {
			t.Errorf("%s: missing timestamp %s in %+v", file, ts, calls)
		}
	}
	r := run("test", filepath.Join(dir, "changed.jsonl"), `{"root":"/allowed-root","query":"other","ts":2}`)
	if r.Verdict != diff.Changed || len(r.Issues) != 1 || r.Issues[0].Kind != "unexpected_tool_call" {
		t.Error(diff.Render(r))
	}
}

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
