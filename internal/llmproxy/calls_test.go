package llmproxy

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// The id of a call in one response has to be the id of its result in a later request.
func TestCallsAndResultsShareIDs(t *testing.T) {
	for name, c := range map[string]struct {
		protocol, response, request string
		want                        []string // ids of the calls
		links                       Links
	}{
		"anthropic": {Anthropic,
			`{"content":[{"type":"text","text":"x"},{"type":"tool_use","id":"t1","name":"f","input":{}},{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}]}`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1"},{"type":"web_search_tool_result","tool_use_id":"s1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1"}]}]}`,
			[]string{"t1", "s1"}, Links{Results: []string{"s1", "t1"}}},
		"openai": {OpenAI,
			`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{}"}},{"id":"c2","custom":{"name":"g","input":"x"}}]}}]}`,
			`{"messages":[{"role":"assistant","tool_calls":[{"id":"c1"},{"id":"c2"}]},{"role":"tool","tool_call_id":"c1"},{"role":"tool","tool_call_id":"c2"}]}`,
			[]string{"c1", "c2"}, Links{Results: []string{"c1", "c2"}}},
		"openai before tool_calls": {OpenAI,
			`{"choices":[{"message":{"function_call":{"name":"f","arguments":"{}"}}}]}`,
			`{"messages":[{"role":"function","name":"f","content":"ok"}]}`,
			[]string{""}, Links{}},
		"responses": {Responses,
			`{"id":"r2","output":[{"type":"function_call","id":"fc","call_id":"c1","name":"f","arguments":"{}"},{"type":"custom_tool_call","id":"ct","call_id":"c2","name":"g","input":"x"},{"type":"local_shell_call","id":"ls","call_id":"c3","action":{}},{"type":"web_search_call","id":"ws"}]}`,
			`{"previous_response_id":"r1","input":[{"type":"function_call","call_id":"c1"},{"type":"function_call_output","call_id":"c1"},{"type":"custom_tool_call_output","call_id":"c2"},{"type":"local_shell_call_output","call_id":"c3"}]}`,
			[]string{"c1", "c2", "c3", ""}, Links{Results: []string{"c1", "c2", "c3"}, Response: "r2", Previous: "r1"}},
		"input is a string": {Responses, `{"id":"r1","output":[]}`, `{"input":"hi"}`, nil, Links{Response: "r1"}},
	} {
		e := &cassette.Event{EventType: cassette.LLMExchange, Protocol: c.protocol,
			Request: json.RawMessage(`{"body":` + c.request + `}`), Response: json.RawMessage(`{"status":200,"body":` + c.response + `}`)}
		var ids []string
		for _, call := range Calls(e) {
			ids = append(ids, call.ID)
		}
		if !reflect.DeepEqual(ids, c.want) {
			t.Errorf("%s: call ids %q, want %q", name, ids, c.want)
		}
		if got := LinksOf(e); !reflect.DeepEqual(got, c.links) {
			t.Errorf("%s: links %+v, want %+v", name, got, c.links)
		}
	}
}
