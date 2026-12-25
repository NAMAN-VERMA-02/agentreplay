package llmproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/redact"
)

const apiKey = "sk-ant-PLANTEDAPIKEY000000000000"

func setup(t *testing.T) (*cassette.Pipeline, string) {
	t.Helper()
	pipe, err := cassette.NewPipeline([]byte("k"), redact.Rules{}.WithDefaults())
	if err != nil {
		t.Fatal(err)
	}
	return pipe, t.TempDir()
}

func upstream(hits *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), `"second"`) {
			io.WriteString(w, `{"content":[{"type":"text","text":"two"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
			return
		}
		io.WriteString(w, `{"content":[{"type":"text","text":"one"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func record(t *testing.T, pipe *cassette.Pipeline, dir string, up string) string {
	t.Helper()
	path := filepath.Join(dir, "base.jsonl")
	w, _ := cassette.Create(path, true)
	p := New("record", "r1", pipe, w, map[string]string{Anthropic: up}, nil)
	srv := httptest.NewServer(p)
	post(t, srv.URL, `{"model":"m","messages":[{"role":"user","content":"first"}]}`)
	post(t, srv.URL, `{"model":"m","messages":[{"role":"user","content":"second"}]}`)
	srv.Close()
	w.Close()
	return path
}

func TestRecordThenReplayOffline(t *testing.T) {
	pipe, dir := setup(t)
	var hits atomic.Int64
	up := upstream(&hits)
	defer up.Close()
	path := record(t, pipe, dir, up.URL)
	if hits.Load() != 2 {
		t.Fatalf("record sent %d upstream calls, want 2", hits.Load())
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "PLANTEDAPIKEY") {
		t.Fatal("API key reached the cassette")
	}

	base, _ := cassette.ReadFile(path)
	hits.Store(0)
	w, _ := cassette.Create(filepath.Join(dir, "replay.jsonl"), true)
	defer w.Close()
	p := New("replay", "r2", pipe, w, map[string]string{Anthropic: up.URL}, base)
	srv := httptest.NewServer(p)
	defer srv.Close()
	_, b1 := post(t, srv.URL, `{"messages":[{"content":"first","role":"user"}],"model":"m"}`)
	_, b2 := post(t, srv.URL, `{"model":"m","messages":[{"role":"user","content":"second"}]}`)
	if !strings.Contains(b1, `"one"`) || !strings.Contains(b2, `"two"`) {
		t.Fatalf("replay served wrong bodies: %s / %s", b1, b2)
	}
	if hits.Load() != 0 || p.Outbound() != 0 {
		t.Fatalf("replay reached the network: upstream hits %d, outbound %d", hits.Load(), p.Outbound())
	}
	if len(p.Unused()) != 0 {
		t.Fatal("all recorded calls were used but some are reported unused")
	}
}

func TestClaudeCodeIdentityIsNotStoredOrMatched(t *testing.T) {
	pipe, dir := setup(t)
	var hits atomic.Int64
	up := upstream(&hits)
	defer up.Close()
	body := func(userID string) string {
		return `{"model":"m","metadata":{"user_id":` + userID + `},"messages":[{"role":"user","content":"first"}]}`
	}
	run := func(mode string, base []*cassette.Event, userID string) (int, string) {
		path := filepath.Join(dir, mode+strings.Trim(userID[:4], `"{\`)+".jsonl")
		w, _ := cassette.Create(path, true)
		srv := httptest.NewServer(New(mode, "r", pipe, w, map[string]string{Anthropic: up.URL}, base))
		status, _ := post(t, srv.URL, body(userID))
		srv.Close()
		w.Close()
		return status, path
	}
	_, path := run("record", nil, `"{\"device_id\":\"dev-1\",\"account_uuid\":\"acc-1\",\"session_id\":\"s-1\"}"`)
	raw, _ := os.ReadFile(path)
	for _, s := range []string{"dev-1", "acc-1", "s-1"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("%s reached the cassette", s)
		}
	}
	base, _ := cassette.ReadFile(path)
	if status, _ := run("replay", base, `"{\"device_id\":\"dev-2\",\"account_uuid\":\"\",\"session_id\":\"s-2\"}"`); status != http.StatusOK {
		t.Errorf("a new session on another machine got %d, want 200", status)
	}
	if status, _ := run("replay", base, `"customer-7"`); status != http.StatusConflict {
		t.Errorf("an application's own user_id got %d, want 409: it must still count", status)
	}
}

func TestReplayDivergenceIsReported(t *testing.T) {
	pipe, dir := setup(t)
	var hits atomic.Int64
	up := upstream(&hits)
	defer up.Close()
	base, _ := cassette.ReadFile(record(t, pipe, dir, up.URL))

	outPath := filepath.Join(dir, "replay.jsonl")
	w, _ := cassette.Create(outPath, true)
	p := New("replay", "r2", pipe, w, nil, base)
	srv := httptest.NewServer(p)
	status, _ := post(t, srv.URL, `{"model":"other-model","messages":[{"role":"user","content":"first"}]}`)
	srv.Close()
	w.Close()
	if status != http.StatusConflict {
		t.Fatalf("divergent call got %d, want 409", status)
	}
	evs, _ := cassette.ReadFile(outPath)
	for _, e := range evs {
		if d := e.MetaString("detail"); e.MetaString("kind") == "divergence" && !strings.Contains(d, `body.model is "other-model", recorded "m"`) {
			t.Fatalf("the divergence does not name the field that changed: %s", d)
		}
	}
	if !hasIssue(evs, "divergence") {
		t.Fatal("no divergence issue written")
	}
}

func TestUnknownEndpointIsRefused(t *testing.T) {
	pipe, dir := setup(t)
	outPath := filepath.Join(dir, "out.jsonl")
	w, _ := cassette.Create(outPath, true)
	p := New("record", "r", pipe, w, map[string]string{Anthropic: "http://127.0.0.1:1"}, nil)
	srv := httptest.NewServer(p)
	resp, _ := http.Post(srv.URL+"/v1/embeddings", "application/json", strings.NewReader(`{}`))
	srv.Close()
	w.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("got %d, want 501", resp.StatusCode)
	}
	evs, _ := cassette.ReadFile(outPath)
	if !hasIssue(evs, "unsupported_endpoint") {
		t.Fatal("unsupported features were not recorded as issues")
	}
	if p.Outbound() != 0 {
		t.Fatal("refused requests were forwarded")
	}
}

func hasIssue(evs []*cassette.Event, kind string) bool {
	for _, e := range evs {
		if e.EventType == cassette.Issue && e.MetaString("kind") == kind {
			return true
		}
	}
	return false
}

// One path rule has to cover an answer whether it is streamed or not.
func TestPathRuleCoversTheAnswer(t *testing.T) {
	pipe, err := cassette.NewPipeline([]byte("k"), redact.Rules{Paths: []string{"body.content.*.input.password"}})
	if err != nil {
		t.Fatal(err)
	}
	for kind, answer := range map[string]string{
		"application/json": `{"content":[{"type":"tool_use","id":"t","name":"login","input":{"password":"hunter2"}}]}`,
		"text/event-stream": `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"login","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"password\":\"hun"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"ter2\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", kind)
			io.WriteString(w, answer)
		}))
		path := filepath.Join(t.TempDir(), "c.jsonl")
		w, _ := cassette.Create(path, true)
		srv := httptest.NewServer(New("record", "r", pipe, w, map[string]string{Anthropic: up.URL}, nil))
		_, got := post(t, srv.URL, `{"model":"m","stream":true,"messages":[]}`)
		srv.Close()
		up.Close()
		w.Close()
		raw, _ := os.ReadFile(path)
		if got != answer {
			t.Errorf("%s: the agent did not get the original answer: %s", kind, got)
		}
		if strings.Contains(string(raw), "hunter2") || !strings.Contains(string(raw), `"password":"hmac:`) {
			t.Errorf("%s: %s", kind, raw)
		}
	}
}
