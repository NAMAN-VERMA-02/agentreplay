package llmproxy

import (
	"encoding/json"
	"strings"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// Call is one tool call a model asked for.
type Call struct {
	Name string
	Args any // a decoded object, or the raw string when the model did not send JSON
}

// hostedNoise are the fields of a provider-run tool call that hold ids or results, not what was asked.
var hostedNoise = []string{"id", "type", "status", "call_id", "container_id", "result", "results", "output", "outputs", "error"}

// Calls returns the tool calls in a recorded response, in order.
func Calls(e *cassette.Event) []Call {
	v, err := cassette.Decode(e.Response)
	if err != nil {
		return nil
	}
	stored, _ := v.(obj)
	body, _ := stored["body"].(obj)
	var out []Call
	each := func(list any, fn func(obj)) {
		items, _ := list.([]any)
		for _, x := range items {
			if m, ok := x.(obj); ok {
				fn(m)
			}
		}
	}
	add := func(m obj, args string) { out = append(out, Call{str(m["name"]), decodeArgs(m[args])}) }
	switch e.Protocol {
	case Anthropic:
		each(body["content"], func(b obj) {
			if strings.HasSuffix(str(b["type"]), "tool_use") { // also server_tool_use and mcp_tool_use
				add(b, "input")
			}
		})
	case OpenAI:
		each(body["choices"], func(c obj) {
			msg, _ := c["message"].(obj)
			each(msg["tool_calls"], func(tc obj) {
				if f, ok := tc["function"].(obj); ok {
					add(f, "arguments")
				} else if f, ok := tc["custom"].(obj); ok {
					add(f, "input")
				}
			})
			if f, ok := msg["function_call"].(obj); ok { // the form before tool_calls
				add(f, "arguments")
			}
		})
	case Responses:
		each(body["output"], func(item obj) {
			switch t := str(item["type"]); {
			case t == "custom_tool_call":
				add(item, "input")
			case str(item["name"]) != "" && strings.HasSuffix(t, "_call"):
				add(item, "arguments")
			case strings.HasSuffix(t, "_call"): // web_search_call and other tools the provider runs
				out = append(out, Call{t, without(item, hostedNoise...)})
			}
		})
	}
	return out
}

func decodeArgs(v any) any {
	if s, ok := v.(string); ok {
		if d, err := cassette.Decode([]byte(s)); err == nil {
			return d
		}
	}
	return v
}

// Answered reports whether the model gave a successful response.
func Answered(e *cassette.Event) bool {
	var stored struct {
		Status int `json:"status"`
	}
	return e.EventType == cassette.LLMExchange && json.Unmarshal(e.Response, &stored) == nil && stored.Status/100 == 2
}
