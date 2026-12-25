package llmproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// A streamed response is stored as the message it adds up to, in the same shape a
// non-streaming call returns. Redaction then sees whole strings (a secret can be split
// across chunks) and the checks need no second code path. Replay streams that message
// again, one delta per block, so chunk boundaries and timing are not reproduced.
//
// Anything the assembler does not know is an error, never a silent gap in the cassette.

type obj = map[string]any

// assemble turns a complete event stream into the equivalent non-streaming body.
func assemble(protocol string, raw []byte) (any, error) {
	var events []obj
	done := false
	for _, block := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n") {
		var data []string
		for _, line := range strings.Split(block, "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(rest, " "))
			}
		}
		payload := strings.Join(data, "\n")
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			done = true
			continue
		}
		v, err := cassette.Decode([]byte(payload))
		m, ok := v.(obj)
		if err != nil || !ok {
			return nil, errors.New("an event is not a JSON object")
		}
		events = append(events, m)
	}
	switch protocol {
	case OpenAI:
		return assembleOpenAI(events, done)
	case Responses:
		return assembleResponses(events)
	}
	return assembleAnthropic(events)
}

func str(v any) string { s, _ := v.(string); return s }

// appendTo adds a string delta to a field that may not exist yet.
func appendTo(m obj, key string, v any) { m[key] = str(m[key]) + str(v) }

func assembleAnthropic(events []obj) (any, error) {
	var msg obj
	blocks := map[string]obj{}
	partial := map[string]string{} // tool input arrives as JSON text
	var order []string
	stopped := false
	for _, e := range events {
		typ := str(e["type"])
		idx := fmt.Sprint(e["index"])
		if msg == nil && typ != "message_start" && typ != "ping" && typ != "error" {
			return nil, fmt.Errorf("%s before message_start", typ)
		}
		switch typ {
		case "ping":
		case "message_start":
			m, ok := e["message"].(obj)
			if !ok {
				return nil, errors.New("message_start has no message")
			}
			msg = m
		case "content_block_start":
			b, ok := e["content_block"].(obj)
			if !ok {
				return nil, errors.New("content_block_start has no block")
			}
			blocks[idx] = b
			order = append(order, idx)
		case "content_block_delta":
			b, d := blocks[idx], e["delta"]
			delta, ok := d.(obj)
			if b == nil || !ok {
				return nil, errors.New("delta for a block that was never started")
			}
			switch t := str(delta["type"]); t {
			case "text_delta":
				appendTo(b, "text", delta["text"])
			case "thinking_delta":
				appendTo(b, "thinking", delta["thinking"])
			case "signature_delta":
				appendTo(b, "signature", delta["signature"])
			case "input_json_delta":
				partial[idx] += str(delta["partial_json"])
			case "citations_delta":
				list, _ := b["citations"].([]any)
				b["citations"] = append(list, delta["citation"])
			default:
				return nil, fmt.Errorf("unsupported delta type %q", t)
			}
		case "content_block_stop":
			if e["incomplete"] == true {
				return nil, errors.New("incomplete content block (resumable messages) is not supported")
			}
		case "message_delta":
			if d, ok := e["delta"].(obj); ok {
				for k, v := range d {
					msg[k] = v
				}
			}
			if u, ok := e["usage"].(obj); ok { // cumulative, so the last value wins
				usage, _ := msg["usage"].(obj)
				if usage == nil {
					usage = obj{}
				}
				for k, v := range u {
					usage[k] = v
				}
				msg["usage"] = usage
			}
		case "message_stop":
			stopped = true
		case "error":
			return nil, errors.New("the stream carried an error event")
		default:
			return nil, fmt.Errorf("unsupported event type %q", typ)
		}
	}
	if !stopped {
		return nil, errors.New("the stream ended before message_stop")
	}
	content := make([]any, 0, len(order))
	for _, idx := range order {
		if p := partial[idx]; p != "" {
			in, err := cassette.Decode([]byte(p))
			if err != nil {
				return nil, errors.New("tool input is not valid JSON")
			}
			blocks[idx]["input"] = in
		}
		content = append(content, blocks[idx])
	}
	msg["content"] = content
	return msg, nil
}

func assembleOpenAI(events []obj, done bool) (any, error) {
	if !done {
		return nil, errors.New("the stream ended before [DONE]")
	}
	out := obj{"object": "chat.completion"}
	choices := map[string]obj{}
	calls := map[string]map[string]obj{} // choice index -> tool call index -> call
	for _, e := range events {
		if e["error"] != nil {
			return nil, errors.New("the stream carried an error event")
		}
		for k, v := range e {
			if k != "choices" && k != "object" && v != nil {
				out[k] = v
			}
		}
		list, _ := e["choices"].([]any)
		for _, c := range list {
			ch, ok := c.(obj)
			if !ok {
				return nil, errors.New("a choice is not an object")
			}
			idx := fmt.Sprint(ch["index"])
			if choices[idx] == nil {
				choices[idx] = obj{"index": ch["index"], "message": obj{"role": "assistant", "content": nil}, "finish_reason": nil}
				calls[idx] = map[string]obj{}
			}
			if ch["finish_reason"] != nil {
				choices[idx]["finish_reason"] = ch["finish_reason"]
			}
			msg := choices[idx]["message"].(obj)
			delta, _ := ch["delta"].(obj)
			for k, v := range delta {
				switch t := v.(type) {
				case nil:
				case string:
					if k == "role" {
						msg[k] = t
					} else {
						appendTo(msg, k, t)
					}
				case []any:
					if k != "tool_calls" {
						return nil, fmt.Errorf("unsupported delta field %q", k)
					}
					for _, x := range t {
						tc, ok := x.(obj)
						if !ok {
							return nil, errors.New("a tool call is not an object")
						}
						mergeToolCall(calls[idx], tc)
					}
				default:
					return nil, fmt.Errorf("unsupported delta field %q", k)
				}
			}
		}
	}
	list := []any{}
	for _, idx := range sortedKeys(choices) {
		if len(calls[idx]) > 0 {
			var tcs []any
			for _, k := range sortedKeys(calls[idx]) {
				tcs = append(tcs, calls[idx][k])
			}
			choices[idx]["message"].(obj)["tool_calls"] = tcs
		}
		list = append(list, choices[idx])
	}
	out["choices"] = list
	return out, nil
}

// mergeToolCall adds one tool call delta: names and ids are set, arguments grow, and
// provider extras such as Gemini's extra_content are kept.
func mergeToolCall(calls map[string]obj, delta obj) {
	idx := fmt.Sprint(delta["index"])
	call := calls[idx]
	if call == nil {
		call = obj{"type": "function"}
		calls[idx] = call
	}
	for k, v := range delta {
		switch k {
		case "index":
		case "function", "custom":
			d, _ := v.(obj)
			fn, _ := call[k].(obj)
			if fn == nil {
				fn = obj{"name": "", map[string]string{"function": "arguments", "custom": "input"}[k]: ""}
				call[k] = fn
			}
			for f, x := range d {
				if f != "name" {
					appendTo(fn, f, x)
				} else if str(x) != "" {
					fn[f] = x
				}
			}
		default:
			if v != nil && v != "" {
				call[k] = v
			}
		}
	}
}

// sortedKeys orders decimal index keys numerically.
func sortedKeys(m map[string]obj) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) < len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

// renderStream is the reverse of assemble: the event stream for a stored body.
func renderStream(protocol string, body []byte) ([]byte, error) {
	v, err := cassette.Decode(body)
	msg, ok := v.(obj)
	if err != nil || !ok {
		return nil, errors.New("the stored body is not a JSON object")
	}
	var out bytes.Buffer
	switch protocol {
	case OpenAI:
		renderOpenAI(&out, msg)
	case Responses:
		renderResponses(&out, msg)
	default:
		renderAnthropic(&out, msg)
	}
	return out.Bytes(), nil
}

func without(m obj, keys ...string) obj {
	out := make(obj, len(m))
	for k, v := range m {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

func renderAnthropic(out *bytes.Buffer, msg obj) {
	send := func(typ string, data obj) {
		data["type"] = typ
		fmt.Fprintf(out, "event: %s\ndata: %s\n\n", typ, cassette.Canonical(data))
	}
	start := without(msg)
	start["content"], start["stop_reason"], start["stop_sequence"] = []any{}, nil, nil
	send("message_start", obj{"message": start})
	content, _ := msg["content"].([]any)
	for i, c := range content {
		b, ok := c.(obj)
		if !ok {
			continue
		}
		head := without(b)
		var deltas []obj
		if s, ok := b["text"].(string); ok {
			head["text"] = ""
			deltas = append(deltas, obj{"type": "text_delta", "text": s})
		}
		if list, ok := b["citations"].([]any); ok {
			head["citations"] = []any{}
			for _, c := range list {
				deltas = append(deltas, obj{"type": "citations_delta", "citation": c})
			}
		}
		if s, ok := b["thinking"].(string); ok {
			head["thinking"] = ""
			deltas = append(deltas, obj{"type": "thinking_delta", "thinking": s})
		}
		if s, ok := b["signature"].(string); ok {
			head["signature"] = ""
			deltas = append(deltas, obj{"type": "signature_delta", "signature": s})
		}
		if in, ok := b["input"]; ok {
			head["input"] = obj{}
			deltas = append(deltas, obj{"type": "input_json_delta", "partial_json": string(cassette.Canonical(in))})
		}
		send("content_block_start", obj{"index": i, "content_block": head})
		for _, d := range deltas {
			send("content_block_delta", obj{"index": i, "delta": d})
		}
		send("content_block_stop", obj{"index": i})
	}
	end := obj{"delta": obj{"stop_reason": msg["stop_reason"], "stop_sequence": msg["stop_sequence"]}}
	if u, ok := msg["usage"]; ok {
		end["usage"] = u
	}
	send("message_delta", end)
	send("message_stop", obj{})
}

func renderOpenAI(out *bytes.Buffer, msg obj) {
	head := without(msg, "choices", "usage")
	head["object"] = "chat.completion.chunk"
	send := func(choices []any, usage any) {
		chunk := without(head)
		chunk["choices"] = choices
		if usage != nil {
			chunk["usage"] = usage
		}
		fmt.Fprintf(out, "data: %s\n\n", cassette.Canonical(chunk))
	}
	list, _ := msg["choices"].([]any)
	for _, c := range list {
		ch, ok := c.(obj)
		if !ok {
			continue
		}
		m, _ := ch["message"].(obj)
		delta := without(m)
		if tcs, ok := m["tool_calls"].([]any); ok {
			var indexed []any
			for i, x := range tcs {
				if tc, ok := x.(obj); ok {
					tc = without(tc)
					tc["index"] = i
					indexed = append(indexed, tc)
				}
			}
			delta["tool_calls"] = indexed
		}
		send([]any{obj{"index": ch["index"], "delta": delta, "finish_reason": nil}}, nil)
		send([]any{obj{"index": ch["index"], "delta": obj{}, "finish_reason": ch["finish_reason"]}}, nil)
	}
	if msg["usage"] != nil {
		send([]any{}, msg["usage"])
	}
	out.WriteString("data: [DONE]\n\n")
}

// isStream reports whether a decoded request asked for a streamed response.
func isStream(request json.RawMessage) bool {
	var r struct {
		Body struct {
			Stream bool `json:"stream"`
		} `json:"body"`
	}
	return json.Unmarshal(request, &r) == nil && r.Body.Stream
}
