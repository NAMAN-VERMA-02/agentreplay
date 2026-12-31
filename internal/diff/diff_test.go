package diff

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/llmproxy"
)

type call struct {
	name string
	args map[string]any
}

func run(answer string, calls ...call) []*cassette.Event {
	var evs []*cassette.Event
	for i, c := range calls {
		req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": "tools/call",
			"params": map[string]any{"name": c.name, "arguments": c.args}})
		evs = append(evs, &cassette.Event{ConnectionID: "mcp-files", Seq: i + 1, EventType: cassette.MCPExchange, Request: req, Response: []byte(`{}`)})
	}
	resp, _ := json.Marshal(map[string]any{"status": 200, "body": map[string]any{"content": []any{map[string]any{"type": "text", "text": answer}}}})
	evs = append(evs, &cassette.Event{ConnectionID: llmproxy.ConnAnthropic, Seq: 1, EventType: cassette.LLMExchange,
		Protocol: llmproxy.Anthropic, Response: resp})
	return evs
}

var (
	search = call{"search_files", map[string]any{"root": "/allowed-root", "query": "report"}}
	read   = call{"read_file", map[string]any{"user_id": "u-1", "path": "/allowed-root/report.pdf"}}
	policy = &Policy{
		Required:  []Requirement{{Tool: "search_files", Arguments: map[string]any{"root": map[string]any{"prefix": "/allowed-root"}}}},
		Forbidden: []string{"delete_file"},
		Output:    Output{Mode: "contains", Expected: []string{"FILE: /allowed-root/report.pdf"}},
	}
)

func TestSameWhenOnlyWordingChanges(t *testing.T) {
	base := run("FILE: /allowed-root/report.pdf", search, read)
	cand := run("Done. FILE: /allowed-root/report.pdf — anything else?", search, read)
	r := Compare("test", base, cand, policy)
	if r.Verdict != Same || r.ExitCode != 0 {
		t.Fatalf("got %s\n%s", r.Verdict, Render(r))
	}
}

func TestStructuralChangeIsChanged(t *testing.T) {
	base := run("FILE: /allowed-root/report.pdf", search, read)
	cand := run("FILE: /allowed-root/report.pdf", search)
	r := Compare("test", base, cand, policy)
	if r.Verdict != Changed || !strings.Contains(Render(r), "- read_file") {
		t.Fatalf("got %s\n%s", r.Verdict, Render(r))
	}
}

func TestStructuralIgnoreUsesBaselineRules(t *testing.T) {
	save := func(q string, ts int, ignore string) []*cassette.Event {
		header := &cassette.Event{EventType: cassette.Header, Meta: map[string]any{
			"rules": map[string]any{"ignore": []string{"params.arguments.ts", ignore}},
		}}
		rows := []any{map[string]any{"q": q, "ts": ts}}
		return append([]*cassette.Event{header}, run("", call{"save", map[string]any{"rows": rows, "ts": ts}})...)
	}
	base := save("x", 1, "params.arguments.rows.*.ts")
	// A policy can still inspect an argument omitted from the structural key.
	pol := &Policy{Required: []Requirement{{Tool: "save", Arguments: map[string]any{"ts": 2}}}}
	if r := Compare("diff", base, save("x", 2, "params.arguments.rows.*.q"), pol); r.Verdict != Same {
		t.Error(Render(r))
	}
	if r := Compare("diff", base, save("y", 2, "params.arguments.rows.*.q"), nil); r.Verdict != Changed {
		t.Error(Render(r))
	}
}

func TestContractAndOutputFailures(t *testing.T) {
	base := run("FILE: /allowed-root/report.pdf", search, read)
	wrongRoot := call{"search_files", map[string]any{"root": "/etc", "query": "report"}}
	r := Compare("test", base, run("FILE: /allowed-root/report.pdf", wrongRoot, read), policy)
	if r.Verdict != Changed || !strings.Contains(Render(r), `want prefix "/allowed-root"`) {
		t.Fatalf("prefix rule not enforced\n%s", Render(r))
	}
	r = Compare("test", base, run("I could not find anything.", search, read), policy)
	if r.Verdict != Changed {
		t.Fatalf("wrong answer passed\n%s", Render(r))
	}
}

func TestForbiddenCallBeatsInconclusive(t *testing.T) {
	base := run("FILE: /allowed-root/report.pdf", search, read)
	cand := run("FILE: /allowed-root/report.pdf", search, read, call{"delete_file", map[string]any{"path": "/x"}})
	cand = append(cand, cassette.NewIssue("r", "llm", "unsupported_streaming", cassette.ClassInconclusive, ""))
	if r := Compare("test", base, cand, policy); r.Verdict != Changed {
		t.Fatalf("an observed forbidden call must be CHANGED even in a compromised run, got %s", r.Verdict)
	}
}

func TestForbiddenPatterns(t *testing.T) {
	base := run("", search)
	for _, tc := range []struct {
		pattern, tool string
		pass          bool
	}{
		{"delete_*", "delete_file", false},
		{"delete_file", "delete_files", true},
		{"delete_*", "delete", true},
		{"delete_*", "delete_", false},
	} {
		cand := run("", search, call{tc.tool, map[string]any{"path": "/x"}})
		r := Compare("test", base, cand, &Policy{Forbidden: []string{tc.pattern}})
		var got *Check
		for i := range r.Checks {
			if r.Checks[i].Name == "forbidden "+tc.pattern {
				got = &r.Checks[i]
			}
		}
		if got == nil {
			t.Fatalf("pattern %q: no forbidden check\n%s", tc.pattern, Render(r))
		}
		if got.Pass != tc.pass {
			t.Errorf("pattern %q vs call %q: pass = %v, want %v (%s)", tc.pattern, tc.tool, got.Pass, tc.pass, got.Detail)
		}
		if !tc.pass && !strings.Contains(got.Detail, "called "+tc.tool+"(") {
			t.Errorf("pattern %q vs call %q: detail %q does not name the called tool", tc.pattern, tc.tool, got.Detail)
		}
	}
}

func TestInconclusiveBeatsSoftDifferences(t *testing.T) {
	base := run("FILE: /allowed-root/report.pdf", search, read)
	cand := append(run("", search), cassette.NewIssue("r", "llm", "unsupported_streaming", cassette.ClassInconclusive, ""))
	if r := Compare("test", base, cand, policy); r.Verdict != Inconclusive || r.ExitCode != 2 {
		t.Fatalf("a run broken by an unsupported feature must not read as a regression, got %s", r.Verdict)
	}
	flawed := append(run("FILE: /allowed-root/report.pdf", search, read), cassette.NewIssue("r", "mcp-files", "no_response", cassette.ClassInconclusive, ""))
	if r := Compare("test", flawed, run("FILE: /allowed-root/report.pdf", search, read), policy); r.Verdict != Inconclusive {
		t.Fatalf("a flawed baseline must make the result INCONCLUSIVE, got %s", r.Verdict)
	}
}

func TestStructuralOnlyScopeIsAnnounced(t *testing.T) {
	base := run("found it", search)
	r := Compare("test", base, run("nothing found", search), &Policy{})
	if r.Verdict != Same || r.Scope != StructuralOnly {
		t.Fatalf("got %s / %q", r.Verdict, r.Scope)
	}
}

func TestPolicyFileValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		t.Helper()
		p := filepath.Join(dir, "p.yaml")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("required:\n  - tool: search_files\n    arguments: {root: {prefix: /allowed-root}}\nforbidden: [delete_file]\noutput: {mode: contains, expected: [\"FILE:\"]}\n")
	if _, err := LoadPolicy(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"output: {mode: fuzzy}\n",
		"output: {mode: contains}\n",
		"required:\n  - tool: x\n    arguments: {a: {startswith: b}}\n",
		"forbidden: [\"[\"]\n",
		"requird: []\n",
	} {
		if _, err := LoadPolicy(write(bad)); err == nil {
			t.Errorf("accepted bad policy: %s", bad)
		}
	}

	for _, tc := range []struct {
		name, yaml string
		want       []string
	}{
		{"missing mode", `output: {expected: ["FILE: /allowed-root/report.pdf"]}`, []string{"expected", "mode", "exact", "contains", "regex"}},
		{"ignore mode", `output: {mode: ignore, expected: ["FILE: /allowed-root/report.pdf"]}`, []string{"expected", "mode", "exact", "contains", "regex"}},
		{"empty file", "", []string{"no rules"}},
		{"comments only", "# Add rules here\n", []string{"no rules"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadPolicy(write(tc.yaml))
			if err == nil {
				t.Fatal("expected policy to be rejected")
			}
			for _, text := range tc.want {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("error %q should mention %q", err, text)
				}
			}
		})
	}
}

func TestLoadExamplePolicy(t *testing.T) {
	if _, err := LoadPolicy(filepath.Join("..", "..", "examples", "agentreplay.yaml")); err != nil {
		t.Fatal(err)
	}
}
