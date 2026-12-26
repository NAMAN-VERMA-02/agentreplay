package diff

import (
	"encoding/json"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/llmproxy"
)

// llm is one recorded model response.
func llm(seq int, protocol, body string) *cassette.Event {
	conn := llmproxy.ConnOpenAI
	if protocol == llmproxy.Anthropic {
		conn = llmproxy.ConnAnthropic
	}
	return &cassette.Event{ConnectionID: conn, Seq: seq, EventType: cassette.LLMExchange, Protocol: protocol,
		Response: json.RawMessage(`{"status":200,"body":` + body + `}`)}
}

func openAICall(name, args string) *cassette.Event {
	a, _ := json.Marshal(args)
	return llm(1, llmproxy.OpenAI, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"`+name+`","arguments":`+string(a)+`}}]}}]}`)
}

func TestFunctionToolsAreCompared(t *testing.T) {
	done := llm(2, llmproxy.OpenAI, `{"choices":[{"message":{"content":"done"}}]}`)
	base := []*cassette.Event{openAICall("refund", `{"user":"u-1","amount":5}`), done}
	cand := []*cassette.Event{openAICall("refund", `{"user":"u-2","amount":5000}`), done}
	if r := Compare("test", base, cand, nil); r.Verdict != Changed {
		t.Fatalf("a different refund was reported as %s\n%s", r.Verdict, Render(r))
	}
}

func TestCallsFromEveryProvider(t *testing.T) {
	for name, c := range map[string]struct{ protocol, body, want string }{
		"anthropic": {llmproxy.Anthropic, `{"content":[{"type":"text","text":"x"},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}`, `Bash{"command":"ls"}`},
		"responses": {llmproxy.Responses, `{"output":[{"type":"function_call","name":"refund","arguments":"{\"b\":1,\"a\":2}"}]}`, `refund{"a":2,"b":1}`},
		"custom":    {llmproxy.Responses, `{"output":[{"type":"custom_tool_call","name":"sql","input":"SELECT 1"}]}`, `sql"SELECT 1"`},
		"hosted": {llmproxy.Responses, `{"output":[{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q"}}]}`,
			`web_search_call{"action":{"query":"q","type":"search"}}`},
		"not JSON": {llmproxy.OpenAI, `{"choices":[{"message":{"tool_calls":[{"function":{"name":"f","arguments":"{broken"}}]}}]}`, `f"{broken"`},
	} {
		got := functionCalls([]*cassette.Event{llm(1, c.protocol, c.body)}, nil)
		if len(got) != 1 || got[0].Key != c.want {
			t.Errorf("%s: got %+v, want key %s", name, got, c.want)
		}
	}
}

func TestPolicyAppliesToFunctionTools(t *testing.T) {
	run := []*cassette.Event{openAICall("delete_user", `{"id":7}`)}
	r := Compare("test", run, run, &Policy{Forbidden: []string{"delete_user"}})
	if r.Verdict != Changed {
		t.Fatalf("a forbidden function call gave %s", r.Verdict)
	}
	r = Compare("test", run, run, &Policy{Required: []Requirement{{Tool: "delete_user", Arguments: map[string]any{"id": 7}}}})
	if r.Verdict != Same {
		t.Fatalf("a required function call was not found: %s", Render(r))
	}
}

// The model names an MCP tool and the MCP connection carries it: one call, not two.
func TestMCPCallsAreNotCountedTwice(t *testing.T) {
	mcp := map[string]map[string]bool{"mcp-my.files": {"read_file": true, "search": true}}
	for name, want := range map[string]bool{
		"read_file": true, "mcp__my_files__read_file": true, "my-files-read_file": true,
		"local_read_file": false, "research": false, "Bash": false,
	} {
		if got := len(servedByMCP(name, mcp)) > 0; got != want {
			t.Errorf("servedByMCP(%q) = %v, want %v", name, got, want)
		}
	}
	if len(servedByMCP("local_read_file", map[string]map[string]bool{"mcp-फाइल": {"read_file": true}})) > 0 {
		t.Error("a server name without latin letters hides every prefix")
	}
}

func TestEmptyRunsAreInconclusive(t *testing.T) {
	refused := llm(1, llmproxy.OpenAI, `{"error":"bad key"}`)
	refused.Response = json.RawMessage(`{"status":401,"body":{"error":"bad key"}}`)
	for name, evs := range map[string][]*cassette.Event{"no traffic": nil, "only refused calls": {refused}} {
		if r := Compare("test", evs, evs, nil); r.Verdict != Inconclusive {
			t.Errorf("%s: two runs that show nothing gave %s", name, r.Verdict)
		}
	}
}
