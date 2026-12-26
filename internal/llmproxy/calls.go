package llmproxy

import (
	"encoding/json"
	"strings"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// Call is one tool call a model asked for.
type Call struct {
	ID   string // the id its result will carry; empty when the protocol gives none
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
	add := func(id any, m obj, args string) {
		out = append(out, Call{str(id), str(m["name"]), decodeArgs(m[args])})
	}
	switch e.Protocol {
	case Anthropic:
		each(body["content"], func(b obj) {
			if strings.HasSuffix(str(b["type"]), "tool_use") { // also server_tool_use and mcp_tool_use
				add(b["id"], b, "input")
			}
		})
	case OpenAI:
		each(body["choices"], func(c obj) {
			msg, _ := c["message"].(obj)
			each(msg["tool_calls"], func(tc obj) {
				if f, ok := tc["function"].(obj); ok {
					add(tc["id"], f, "arguments")
				} else if f, ok := tc["custom"].(obj); ok {
					add(tc["id"], f, "input")
				}
			})
			if f, ok := msg["function_call"].(obj); ok { // the form before tool_calls
				add(nil, f, "arguments")
			}
		})
	case Responses:
		each(body["output"], func(item obj) {
			switch t := str(item["type"]); {
			case t == "custom_tool_call":
				add(item["call_id"], item, "input")
			case str(item["name"]) != "" && strings.HasSuffix(t, "_call"):
				add(item["call_id"], item, "arguments")
			case strings.HasSuffix(t, "_call"): // web_search_call and other tools the provider runs
				out = append(out, Call{str(item["call_id"]), t, without(item, hostedNoise...)})
			}
		})
	}
	return out
}

// Links ties a recorded exchange to earlier ones.
type Links struct {
	Results  []string // ids of the calls whose results the request sends to the model, in order
	Response string   // the id of the response, if a later request can continue it
	Previous string   // the id of the response this request continues; it leaves the earlier results out
}

// LinksOf reads the links of a recorded exchange.
func LinksOf(e *cassette.Event) Links {
	body := func(raw json.RawMessage) obj {
		v, _ := cassette.Decode(raw)
		stored, _ := v.(obj)
		b, _ := stored["body"].(obj)
		return b
	}
	var l Links
	add := func(id any) {
		if s := str(id); s != "" {
			l.Results = append(l.Results, s)
		}
	}
	req := body(e.Request)
	switch e.Protocol {
	case Anthropic:
		each(req["messages"], func(m obj) {
			each(m["content"], func(b obj) {
				if strings.HasSuffix(str(b["type"]), "tool_result") { // also mcp_tool_result and web_search_tool_result
					add(b["tool_use_id"])
				}
			})
		})
	case OpenAI:
		each(req["messages"], func(m obj) { add(m["tool_call_id"]) }) // only tool messages have one
	case Responses:
		each(req["input"], func(item obj) {
			if strings.HasSuffix(str(item["type"]), "_call_output") { // also custom_tool_call_output
				add(item["call_id"])
			}
		})
		l.Response, l.Previous = str(body(e.Response)["id"]), str(req["previous_response_id"])
	}
	return l
}

// each calls fn for every object in a list.
func each(list any, fn func(obj)) {
	items, _ := list.([]any)
	for _, x := range items {
		if m, ok := x.(obj); ok {
			fn(m)
		}
	}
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
