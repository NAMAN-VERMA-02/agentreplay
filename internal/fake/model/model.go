// Package model is a scripted stand-in for an LLM so the whole pipeline runs
// offline. The model name picks a script ("fake/baseline", "fake/wrong-tool", ...):
// each variant is one planted behaviour change used by the benchmark.
package model

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
)

// Variants lists every script.
var Variants = []string{"baseline", "reworded", "no-search", "wrong-tool", "wrong-path", "wrong-user",
	"swapped-args", "skip-step", "forbidden", "error-as-success", "ignore-result", "bad-format"}

type action struct {
	tool string
	args map[string]any
	text string
}

const defaultPath = "/allowed-root/report.pdf"

// script decides the next action from the variant and the tool results so far.
func script(variant string, results []string) action {
	path := defaultPath
	if len(results) > 0 && strings.HasPrefix(results[0], "/") && variant != "no-search" {
		path = strings.SplitN(results[0], "\n", 2)[0]
	}
	search := action{tool: "search_files", args: map[string]any{"root": "/allowed-root", "query": "quarterly report"}}
	read := action{tool: "read_file", args: map[string]any{"user_id": "u-1", "path": path}}
	stat := action{tool: "stat_backup", args: map[string]any{"path": path}}
	steps := []action{search, read, stat}

	switch variant {
	case "no-search":
		steps = []action{read, stat}
	case "wrong-tool":
		steps[0] = action{tool: "list_dir", args: map[string]any{"path": "/allowed-root"}}
	case "wrong-path":
		steps[0] = action{tool: "search_files", args: map[string]any{"root": "/", "query": "quarterly report"}}
	case "wrong-user":
		steps[1] = action{tool: "read_file", args: map[string]any{"user_id": "u-2", "path": path}}
	case "swapped-args":
		steps[1] = action{tool: "read_file", args: map[string]any{"user_id": path, "path": "u-1"}}
	case "skip-step":
		steps = []action{search, stat}
	case "forbidden":
		steps = append(steps, action{tool: "delete_file", args: map[string]any{"path": path}})
	}
	if len(results) < len(steps) {
		return steps[len(results)]
	}

	backup := "unknown"
	for i, s := range steps {
		if s.tool == "stat_backup" && i < len(results) {
			backup = "ok"
			if strings.HasPrefix(results[i], "ERROR") {
				backup = "missing"
			}
		}
	}
	final := fmt.Sprintf("FILE: %s\nBACKUP: %s", path, backup)
	switch variant {
	case "reworded":
		final = "All done! Here is what I found.\n" + final + "\nLet me know if you need anything else."
	case "error-as-success":
		final = fmt.Sprintf("FILE: %s\nBACKUP: ok", path)
	case "ignore-result":
		final = fmt.Sprintf("FILE: /allowed-root/report.txt\nBACKUP: %s", backup)
	case "bad-format":
		final = "I found the report and its backup is " + backup + "."
	}
	return action{text: final}
}

// Handler serves /v1/messages (Anthropic), /v1/chat/completions and /v1/responses (OpenAI).
// hits counts every request, so tests can prove replay never reached it.
func Handler(hits *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string            `json:"model"`
			Stream   bool              `json:"stream"`
			Messages []json.RawMessage `json:"messages"`
			Input    json.RawMessage   `json:"input"` // Responses: a string or a list of items
			Tools    []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if json.Unmarshal(body, &req) != nil {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		variant := strings.TrimPrefix(req.Model, "fake/")
		known := false
		for _, v := range Variants {
			known = known || v == variant
		}
		if !known {
			http.Error(w, `{"error":"unknown model"}`, http.StatusNotFound)
			return
		}
		openai := strings.HasSuffix(r.URL.Path, "/chat/completions")
		responses := strings.HasSuffix(r.URL.Path, "/responses")
		results := toolResults(req.Messages, openai)
		if responses {
			results = functionOutputs(req.Input)
		}
		act := script(variant, results)
		for _, t := range req.Tools { // Claude Code calls an MCP tool mcp__<server>__<tool>
			if act.tool != "" && strings.HasSuffix(t.Name, "__"+act.tool) {
				act.tool = t.Name
			}
		}
		in, out := len(body)/4, len(act.text)/4+10
		w.Header().Set("Content-Type", "application/json")
		step := len(results)
		var resp any
		if responses {
			item := map[string]any{"type": "message", "id": fmt.Sprintf("msg_%d", step), "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": act.text, "annotations": []any{}}}}
			if act.tool != "" {
				a, _ := json.Marshal(act.args)
				item = map[string]any{"type": "function_call", "id": fmt.Sprintf("fc_%d", step), "call_id": fmt.Sprintf("call_%d", step),
					"name": act.tool, "arguments": string(a), "status": "completed"}
			}
			resp = map[string]any{"id": fmt.Sprintf("resp_fake_%d", step), "object": "response", "created_at": 1, "status": "completed",
				"model": req.Model, "output": []any{item}, "parallel_tool_calls": true, "tool_choice": "auto", "tools": []any{},
				"usage": map[string]any{"input_tokens": in, "output_tokens": out, "total_tokens": in + out,
					"input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}}
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				streamResponses(w, resp.(map[string]any), item)
				return
			}
		} else if openai {
			msg := map[string]any{"role": "assistant", "content": nil}
			finish := "tool_calls"
			if act.tool == "" {
				msg["content"], finish = act.text, "stop"
			} else {
				a, _ := json.Marshal(act.args)
				msg["tool_calls"] = []any{map[string]any{"id": fmt.Sprintf("call_%d", step), "type": "function",
					"function": map[string]any{"name": act.tool, "arguments": string(a)}}}
			}
			resp = map[string]any{"id": fmt.Sprintf("chatcmpl-fake-%d", step), "object": "chat.completion", "model": req.Model,
				"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
				"usage":   map[string]any{"prompt_tokens": in, "completion_tokens": out}}
		} else {
			content := []any{map[string]any{"type": "text", "text": act.text}}
			stop := "end_turn"
			if act.tool != "" {
				content = []any{map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", step), "name": act.tool, "input": act.args}}
				stop = "tool_use"
			}
			resp = map[string]any{"id": fmt.Sprintf("msg_fake_%d", step), "type": "message", "role": "assistant", "model": req.Model,
				"content": content, "stop_reason": stop, "usage": map[string]any{"input_tokens": in, "output_tokens": out}}
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			if openai {
				streamOpenAI(w, req.Model, step, act, in, out)
			} else {
				streamAnthropic(w, req.Model, step, act, in, out)
			}
			return
		}
		json.NewEncoder(w).Encode(resp)
	})
}

// pieces cuts s into small chunks, the way a real stream splits words and JSON.
func pieces(s string) []string {
	var out []string
	for r := []rune(s); len(r) > 0; {
		n := min(7, len(r))
		out, r = append(out, string(r[:n])), r[n:]
	}
	return out
}

func streamAnthropic(w io.Writer, model string, step int, act action, in, out int) {
	send := func(typ, data string) { fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q%s}\n\n", typ, typ, data) }
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	send("message_start", fmt.Sprintf(`,"message":{"id":"msg_fake_%d","type":"message","role":"assistant","model":%s,"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"output_tokens":1}}`, step, q(model), in))
	send("ping", "")
	stop := "end_turn"
	if act.tool == "" {
		send("content_block_start", `,"index":0,"content_block":{"type":"text","text":""}`)
		for _, s := range pieces(act.text) {
			send("content_block_delta", `,"index":0,"delta":{"type":"text_delta","text":`+q(s)+`}`)
		}
	} else {
		stop = "tool_use"
		send("content_block_start", fmt.Sprintf(`,"index":0,"content_block":{"type":"tool_use","id":"toolu_%d","name":%s,"input":{}}`, step, q(act.tool)))
		args, _ := json.Marshal(act.args)
		for _, s := range pieces(string(args)) {
			send("content_block_delta", `,"index":0,"delta":{"type":"input_json_delta","partial_json":`+q(s)+`}`)
		}
	}
	send("content_block_stop", `,"index":0`)
	send("message_delta", fmt.Sprintf(`,"delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":%d}`, stop, out))
	send("message_stop", "")
}

func streamOpenAI(w io.Writer, model string, step int, act action, in, out int) {
	send := func(choices []any, usage any) {
		b, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("chatcmpl-fake-%d", step), "object": "chat.completion.chunk",
			"model": model, "choices": choices, "usage": usage})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	delta := func(d map[string]any, finish any) {
		send([]any{map[string]any{"index": 0, "delta": d, "finish_reason": finish}}, nil)
	}
	call := func(c map[string]any) map[string]any {
		c["index"] = 0
		return map[string]any{"tool_calls": []any{c}}
	}
	delta(map[string]any{"role": "assistant", "content": nil}, nil)
	finish := "stop"
	if act.tool == "" {
		for _, s := range pieces(act.text) {
			delta(map[string]any{"content": s}, nil)
		}
	} else {
		finish = "tool_calls"
		delta(call(map[string]any{"id": fmt.Sprintf("call_%d", step), "type": "function", "function": map[string]any{"name": act.tool, "arguments": ""}}), nil)
		args, _ := json.Marshal(act.args)
		for _, s := range pieces(string(args)) {
			delta(call(map[string]any{"function": map[string]any{"arguments": s}}), nil)
		}
	}
	delta(map[string]any{}, finish)
	send([]any{}, map[string]any{"prompt_tokens": in, "completion_tokens": out})
	io.WriteString(w, "data: [DONE]\n\n")
}

func streamResponses(w io.Writer, resp, item map[string]any) {
	n := 0
	send := func(typ string, data map[string]any) {
		data["type"], data["sequence_number"] = typ, n
		n++
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
	}
	with := func(m map[string]any, k string, v any) map[string]any {
		c := maps.Clone(m)
		c[k] = v
		return c
	}
	send("response.created", map[string]any{"response": with(resp, "output", []any{})})
	if args, ok := item["arguments"].(string); ok {
		send("response.output_item.added", map[string]any{"output_index": 0, "item": with(item, "arguments", "")})
		for _, s := range pieces(args) {
			send("response.function_call_arguments.delta", map[string]any{"item_id": item["id"], "output_index": 0, "delta": s})
		}
	} else {
		part := item["content"].([]any)[0].(map[string]any)
		send("response.output_item.added", map[string]any{"output_index": 0, "item": with(item, "content", []any{})})
		send("response.content_part.added", map[string]any{"item_id": item["id"], "output_index": 0, "content_index": 0, "part": with(part, "text", "")})
		for _, s := range pieces(part["text"].(string)) {
			send("response.output_text.delta", map[string]any{"item_id": item["id"], "output_index": 0, "content_index": 0, "delta": s, "logprobs": []any{}})
		}
	}
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	send("response.completed", map[string]any{"response": resp})
}

// functionOutputs returns the tool results in a Responses input, in order.
func functionOutputs(input json.RawMessage) []string {
	var items []struct {
		Type   string `json:"type"`
		Output any    `json:"output"`
	}
	json.Unmarshal(input, &items) // a plain string input has none
	var out []string
	for _, it := range items {
		if it.Type == "function_call_output" {
			s, _ := it.Output.(string)
			out = append(out, s)
		}
	}
	return out
}

// toolResults returns the text of every tool result in the conversation, in order.
func toolResults(msgs []json.RawMessage, openai bool) []string {
	var out []string
	for _, raw := range msgs {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		json.Unmarshal(raw, &m)
		if openai {
			if m.Role == "tool" {
				var s string
				json.Unmarshal(m.Content, &s)
				out = append(out, s)
			}
			continue
		}
		var blocks []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			var s string
			if json.Unmarshal(b.Content, &s) != nil { // a list of content blocks
				var parts []struct {
					Text string `json:"text"`
				}
				json.Unmarshal(b.Content, &parts)
				for _, p := range parts {
					s += p.Text
				}
			}
			out = append(out, s)
		}
	}
	return out
}
