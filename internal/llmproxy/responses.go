package llmproxy

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// The last event of a Responses stream carries the whole response, so there is nothing
// to add up. The items that arrived before it are only counted: some servers leave the
// final output empty, and that must not become an empty answer in the cassette.
func assembleResponses(events []obj) (any, error) {
	items := 0
	for _, e := range events {
		switch str(e["type"]) {
		case "response.output_item.done":
			items++
		case "error", "response.failed":
			return nil, errors.New("the stream carried an error event")
		case "response.completed", "response.incomplete":
			resp, ok := e["response"].(obj)
			if !ok {
				return nil, errors.New("the last event has no response")
			}
			if out, _ := resp["output"].([]any); len(out) != items {
				return nil, fmt.Errorf("the final response has %d output items, the stream had %d", len(out), items)
			}
			return resp, nil
		}
	}
	return nil, errors.New("the stream ended before response.completed")
}

// renderResponses streams text, refusals and tool arguments as one delta each. Other
// items, such as reasoning, arrive whole.
func renderResponses(out *bytes.Buffer, resp obj) {
	seq := 0
	send := func(typ string, data obj) {
		data["type"], data["sequence_number"] = typ, seq
		seq++
		fmt.Fprintf(out, "event: %s\ndata: %s\n\n", typ, cassette.Canonical(data))
	}
	start := without(resp, "usage")
	start["output"], start["status"] = []any{}, "in_progress"
	send("response.created", obj{"response": start})
	send("response.in_progress", obj{"response": start})

	items, _ := resp["output"].([]any)
	for i, x := range items {
		item, ok := x.(obj)
		if !ok {
			continue
		}
		at := func(more obj) obj { more["item_id"], more["output_index"] = item["id"], i; return more }
		head := without(item)
		switch str(item["type"]) {
		case "message":
			head["content"], head["status"] = []any{}, "in_progress"
			send("response.output_item.added", obj{"output_index": i, "item": head})
			parts, _ := item["content"].([]any)
			for j, p := range parts {
				part, _ := p.(obj)
				field, event := "text", "response.output_text"
				if str(part["type"]) == "refusal" {
					field, event = "refusal", "response.refusal"
				}
				empty := without(part)
				empty[field] = ""
				logprobs := part["logprobs"]
				if logprobs == nil {
					logprobs = []any{}
				}
				send("response.content_part.added", at(obj{"content_index": j, "part": empty}))
				send(event+".delta", at(obj{"content_index": j, "delta": part[field], "logprobs": logprobs}))
				send(event+".done", at(obj{"content_index": j, field: part[field], "logprobs": logprobs}))
				send("response.content_part.done", at(obj{"content_index": j, "part": part}))
			}
		case "function_call", "custom_tool_call":
			field, event := "arguments", "response.function_call_arguments"
			if item["type"] == "custom_tool_call" {
				field, event = "input", "response.custom_tool_call_input"
			}
			head[field], head["status"] = "", "in_progress"
			send("response.output_item.added", obj{"output_index": i, "item": head})
			send(event+".delta", at(obj{"delta": item[field]}))
			send(event+".done", at(obj{field: item[field], "name": item["name"]}))
		default:
			send("response.output_item.added", obj{"output_index": i, "item": head})
		}
		send("response.output_item.done", obj{"output_index": i, "item": item})
	}
	last := "response.completed"
	if resp["status"] == "incomplete" {
		last = "response.incomplete"
	}
	send(last, obj{"response": resp})
}
