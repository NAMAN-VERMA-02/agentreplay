package llmproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// Every block kind in the Messages streaming docs, with a key split across two deltas.
const anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":25,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQB"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: ping
data: {"type": "ping"}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"key sk-ant-PLANTED"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"APIKEY000000000000 done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"n\": 12345678901234567890, \"ci"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"ty\": \"SF\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: content_block_start
data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"noargs","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":3}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":89}}

event: message_stop
data: {"type":"message_stop"}

`

const openaiStream = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"hi "},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"there"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":""}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"g","arguments":"{}"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4}}

data: [DONE]

`

// Text, a refusal, a function call, a custom tool call and an item that arrives whole.
const responsesBody = `{"id":"resp_1","object":"response","model":"m","status":"completed","usage":{"input_tokens":3,"output_tokens":4},"output":[
	{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"abc"},
	{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[
		{"type":"output_text","text":"hi there","annotations":[]},{"type":"refusal","refusal":"no"}]},
	{"type":"function_call","id":"fc_1","call_id":"call_1","name":"f","arguments":"{\"a\":1}","status":"completed"},
	{"type":"custom_tool_call","id":"ct_1","call_id":"call_2","name":"g","input":"free text","status":"completed"}]}`

func responsesStream(final string, items ...string) string {
	s := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"output\":[]}}\n\n"
	for _, it := range items {
		s += "data: {\"type\":\"response.output_item.done\",\"item\":" + it + "}\n\n"
	}
	return s + "data: {\"type\":\"" + final + "\",\"response\":" + strings.ReplaceAll(responsesBody, "\n", "") + "}\n\n"
}

func TestAssembleMatchesTheNonStreamingBody(t *testing.T) {
	for protocol, c := range map[string]struct{ stream, want string }{
		Anthropic: {anthropicStream, `{"id":"msg_1","type":"message","role":"assistant","model":"m","stop_reason":"tool_use","stop_sequence":null,
			"usage":{"input_tokens":25,"output_tokens":89},"content":[
			{"type":"thinking","thinking":"hmm","signature":"EqQB"},
			{"type":"text","text":"key sk-ant-PLANTEDAPIKEY000000000000 done"},
			{"type":"tool_use","id":"toolu_1","name":"get","input":{"n":12345678901234567890,"city":"SF"}},
			{"type":"tool_use","id":"toolu_2","name":"noargs","input":{}}]}`},
		OpenAI: {openaiStream, `{"id":"c1","object":"chat.completion","created":1,"model":"m","usage":{"prompt_tokens":3,"completion_tokens":4},
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"hi there","tool_calls":[
			{"id":"call_a","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}},
			{"id":"call_b","type":"function","function":{"name":"g","arguments":"{}"}}]}}]}`},
		Responses: {responsesStream("response.completed", "{}", "{}", "{}", "{}"), responsesBody},
	} {
		got, err := assemble(protocol, []byte(c.stream))
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		want, err := cassette.Decode([]byte(c.want))
		if err != nil {
			t.Fatal(err)
		}
		if g, w := string(cassette.Canonical(got)), string(cassette.Canonical(want)); g != w {
			t.Errorf("%s\n got %s\nwant %s", protocol, g, w)
		}
		// What replay sends must add up to the same message again.
		again, err := renderStream(protocol, cassette.Canonical(got))
		if err != nil {
			t.Fatal(err)
		}
		back, err := assemble(protocol, again)
		if err != nil || !reflect.DeepEqual(cassette.Canonical(back), cassette.Canonical(got)) {
			t.Errorf("%s: replayed stream differs (%v):\n%s", protocol, err, again)
		}
	}
}

func TestAssembleRefusesWhatItCannotStore(t *testing.T) {
	cut := func(s, at string) string { return s[:strings.Index(s, at)] }
	for name, c := range map[string]struct{ protocol, stream string }{
		"cut anthropic stream": {Anthropic, cut(anthropicStream, "event: message_stop")},
		"cut openai stream":    {OpenAI, cut(openaiStream, "data: [DONE]")},
		"empty":                {Anthropic, ""},
		"unknown delta":        {Anthropic, strings.Replace(anthropicStream, "thinking_delta", "new_delta", 1)},
		"unknown event":        {Anthropic, strings.Replace(anthropicStream, `{"type": "ping"}`, `{"type":"new_event"}`, 1)},
		"error event":          {Anthropic, strings.Replace(anthropicStream, `{"type": "ping"}`, `{"type":"error","error":{"type":"overloaded_error"}}`, 1)},
		"broken tool input":    {Anthropic, strings.Replace(anthropicStream, `ty\": \"SF\"}`, `ty\": `, 1)},
		"cut responses stream": {Responses, cut(responsesStream("response.completed"), "data: {\"type\":\"response.completed")},
		"responses failed":     {Responses, responsesStream("response.failed", "{}", "{}", "{}", "{}")},
		"responses lost items": {Responses, responsesStream("response.completed", "{}")},
		"openai error":         {OpenAI, "data: {\"error\":{\"message\":\"x\"}}\n\ndata: [DONE]\n\n"},
	} {
		if v, err := assemble(c.protocol, []byte(c.stream)); err == nil {
			t.Errorf("%s: accepted as %v", name, v)
		}
	}
}

func TestStreamIsRelayedRedactedAndReplayed(t *testing.T) {
	pipe, dir := setup(t)
	query := ""
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		io.WriteString(w, anthropicStream)
	}))
	defer up.Close()
	path := filepath.Join(dir, "base.jsonl")
	w, _ := cassette.Create(path, true)
	srv := httptest.NewServer(New("record", "r1", pipe, w, map[string]string{Anthropic: up.URL}, nil))
	const req = `{"model":"m","stream":true,"messages":[{"role":"user","content":"x"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages?beta=true", "application/json", strings.NewReader(req))
	if err != nil {
		t.Fatal(err)
	}
	live, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	srv.Close()
	w.Close()
	if string(live) != anthropicStream || query != "beta=true" {
		t.Fatalf("the live stream or query was changed on the way through (query %q)", query)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "PLANTED") || strings.Contains(string(raw), "APIKEY0000") {
		t.Fatal("a key split across two chunks reached the cassette")
	}

	base, _ := cassette.ReadFile(path)
	rw, _ := cassette.Create(filepath.Join(dir, "replay.jsonl"), true)
	defer rw.Close()
	p := New("replay", "r2", pipe, rw, nil, base)
	rsrv := httptest.NewServer(p)
	defer rsrv.Close()
	status, body := post(t, rsrv.URL, req)
	got, err := assemble(Anthropic, []byte(body))
	if status != http.StatusOK || err != nil {
		t.Fatalf("replay gave %d, %v: %s", status, err, body)
	}
	if m := got.(map[string]any); len(m["content"].([]any)) != 4 || p.Outbound() != 0 {
		t.Fatalf("replayed message is wrong or replay used the network: %v", got)
	}
}

func TestCutStreamMakesTheRunInconclusive(t *testing.T) {
	pipe, dir := setup(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, anthropicStream[:900])
	}))
	defer up.Close()
	path := filepath.Join(dir, "out.jsonl")
	w, _ := cassette.Create(path, true)
	srv := httptest.NewServer(New("record", "r", pipe, w, map[string]string{Anthropic: up.URL}, nil))
	post(t, srv.URL, `{"model":"m","stream":true,"messages":[]}`)
	srv.Close()
	w.Close()
	evs, _ := cassette.ReadFile(path)
	if !hasIssue(evs, "bad_stream") {
		t.Fatal("a cut stream was recorded without an issue")
	}
}

func TestStreamedToolCallsKeepCustomToolsAndExtras(t *testing.T) {
	got, err := assemble(OpenAI, []byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","type":"custom","custom":{"name":"sql","input":"SEL"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"custom":{"input":"ECT 1"}},{"index":1,"id":"b","type":"function","function":{"name":"f","arguments":"{}"},"extra_content":{"google":{"thought_signature":"s"}}}]}}]}

data: [DONE]

`))
	if err != nil {
		t.Fatal(err)
	}
	const want = `"tool_calls":[{"custom":{"input":"SELECT 1","name":"sql"},"id":"a","type":"custom"},{"extra_content":{"google":{"thought_signature":"s"}},"function":{"arguments":"{}","name":"f"},"id":"b","type":"function"}]`
	if s := string(cassette.Canonical(got)); !strings.Contains(s, want) {
		t.Fatalf("got %s\nwant %s", s, want)
	}
}
