package diff

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/llmproxy"
)

type m = map[string]any

// use is one call the model asks for. The client passes it to a server unless server is empty
// (the agent's own function) or refused is set.
type use struct {
	server, name, args string
	as                 string // the name the model uses, if it is another one
	refused            bool
}

var (
	backup = use{server: "a", name: "backup", args: `{"db":1}`}
	del    = use{server: "b", name: "delete", args: `{"db":1}`}
	notify = use{name: "notify", args: `{"to":"ops"}`} // a function tool
)

func jsonOf(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func toolCall(evs []*cassette.Event, server, name, args string) *cassette.Event {
	conn, seq := "mcp-"+server, 1
	for _, e := range evs {
		if e.ConnectionID == conn {
			seq++
		}
	}
	return &cassette.Event{ConnectionID: conn, Seq: seq, EventType: cassette.MCPExchange, Response: json.RawMessage(`{}`),
		Request: jsonOf(m{"method": "tools/call", "params": m{"name": name, "arguments": json.RawMessage(args)}})}
}

// talk appends one conversation to a run: a request and a response for each turn, the calls
// that the turn asks for, and an answer without calls at the end. keep is how many earlier
// turns the client sends again; ids are the calls' ids.
func talk(evs []*cassette.Event, protocol string, keep int, ids func(turn, i int) string, turns ...[]use) []*cassette.Event {
	seq := 0
	for _, e := range evs {
		if e.EventType == cassette.LLMExchange {
			seq++
		}
	}
	var history [][]any
	previous := ""
	for turn, uses := range append(turns, nil) {
		var items, out, results []any
		for _, h := range history[max(0, len(history)-keep):] {
			items = append(items, h...)
		}
		for i, u := range uses {
			id, name := ids(turn, i), u.name
			if u.as != "" {
				name = u.as
			}
			switch protocol {
			case llmproxy.Anthropic:
				out = append(out, m{"type": "tool_use", "id": id, "name": name, "input": json.RawMessage(u.args)})
				results = append(results, m{"role": "user", "content": []any{m{"type": "tool_result", "tool_use_id": id, "content": "ok"}}})
			case llmproxy.OpenAI:
				out = append(out, m{"id": id, "type": "function", "function": m{"name": name, "arguments": u.args}})
				results = append(results, m{"role": "tool", "tool_call_id": id, "content": "ok"})
			case llmproxy.Responses:
				out = append(out, m{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": name, "arguments": u.args})
				results = append(results, m{"type": "function_call_output", "call_id": id, "output": "ok"})
			}
			if u.server != "" && !u.refused {
				evs = append(evs, toolCall(evs, u.server, u.name, u.args))
			}
		}
		req, resp, conn := m{"messages": items}, m{"content": out}, llmproxy.ConnAnthropic
		switch protocol {
		case llmproxy.OpenAI:
			resp, conn = m{"choices": []any{m{"message": m{"role": "assistant", "tool_calls": out}}}}, llmproxy.ConnOpenAI
		case llmproxy.Responses:
			req, resp, conn = m{"input": items}, m{"id": fmt.Sprintf("resp_%d", seq+1), "output": out}, llmproxy.ConnOpenAI
			if keep == 1 { // the server keeps the rest
				req["previous_response_id"] = previous
				previous = fmt.Sprintf("resp_%d", seq+1)
			}
		}
		seq++
		evs = append(evs, &cassette.Event{ConnectionID: conn, Seq: seq, EventType: cassette.LLMExchange, Protocol: protocol,
			Request: jsonOf(m{"body": req}), Response: jsonOf(m{"status": 200, "body": resp})})
		history = append(history, results)
	}
	return evs
}

const all = 1000 // keep the whole history

func fresh(prefix string) func(turn, i int) string {
	return func(turn, i int) string { return fmt.Sprintf("%s_%d_%d", prefix, turn, i) }
}

func chat(turns ...[]use) []*cassette.Event {
	return talk(nil, llmproxy.Anthropic, all, fresh("call"), turns...)
}

// checkOrder compares two runs in which every connection has the same sequence. The text has
// to be in the report. want is Changed or Same; Same must not claim an order unless text does.
func checkOrder(t *testing.T, base, cand []*cassette.Event, want, text string) {
	t.Helper()
	r := Compare("test", base, cand, nil)
	out := Render(r)
	if r.Verdict != want || !strings.Contains(out, text) {
		t.Errorf("want %s with %q, got\n%s", want, text, out)
	}
	if strings.HasPrefix(text, "unknown") && strings.Contains(out, "tool order between connections") {
		t.Errorf("an order was claimed that is not known\n%s", out)
	}
}

const (
	unknown1 = "unknown for 1 of 1 pair(s)"
	swapped1 = `mcp-b delete{"db":1} now comes before mcp-a backup{"db":1}`
)

func TestOrderBetweenServers(t *testing.T) {
	seq := func(us ...use) (turns [][]use) {
		for _, u := range us {
			turns = append(turns, []use{u})
		}
		return turns
	}
	for _, c := range []struct {
		name       string
		base, cand [][]use
		want, text string
	}{
		{"unchanged", seq(backup, del), seq(backup, del), Same, "1 pair(s) of calls in the same proven order"},
		{"swapped", seq(backup, del), seq(del, backup), Changed, swapped1},
		{"unchanged, with a repeated call", seq(backup, del, backup), seq(backup, del, backup), Same, "2 pair(s) of calls in the same proven order"},
		{"parallel in both runs", [][]use{{backup, del}}, [][]use{{backup, del}}, Same, unknown1},
		{"parallel, listed the other way round", [][]use{{backup, del}}, [][]use{{del, backup}}, Same, unknown1},
		{"parallel, then in turn", [][]use{{backup, del}}, seq(del, backup), Same, unknown1},
		{"no longer waits", seq(backup, del), [][]use{{backup, del}}, Same,
			`note: mcp-b delete{"db":1} no longer waits for the result of mcp-a backup{"db":1}`},
		{"first of two backups moved", seq(backup, del, backup), seq(del, backup, backup), Changed, swapped1},
		{"second of two backups moved", seq(backup, del, backup), seq(backup, backup, del), Changed,
			`mcp-a backup{"db":1} (call 2) now comes before mcp-b delete{"db":1}`},
		{"equal calls in parallel", [][]use{{backup, backup}, {del}}, [][]use{{del}, {backup, backup}}, Same, "unknown for 2 of 2 pair(s)"},
		{"server and function tool", seq(backup, notify), seq(notify, backup), Changed, `notify{"to":"ops"} now comes before mcp-a backup{"db":1}`},
		{"server and function tool in parallel", [][]use{{backup, notify}}, [][]use{{notify, backup}}, Same, unknown1},
	} {
		for _, protocol := range []string{llmproxy.Anthropic, llmproxy.OpenAI, llmproxy.Responses} {
			t.Run(c.name+"/"+protocol, func(t *testing.T) {
				checkOrder(t, talk(nil, protocol, all, fresh("call"), c.base...), talk(nil, protocol, all, fresh("call"), c.cand...), c.want, c.text)
				// The client sends only the latest results: a chain of calls still proves the order.
				if c.want == Changed {
					checkOrder(t, talk(nil, protocol, 1, fresh("call"), c.base...), talk(nil, protocol, 1, fresh("call"), c.cand...), c.want, c.text)
				}
			})
		}
	}
}

func TestOrderFindsTheServerOfACall(t *testing.T) {
	find := func(server, args, as string) use { return use{server: server, name: "find", args: args, as: as} }
	for name, c := range map[string]struct {
		first, then use
		want, text  string
	}{
		"server name in front": {find("a", `{}`, "mcp__a__find"), find("b", `{}`, "mcp__b__find"), Changed, "mcp-b find{} now comes before mcp-a find{}"},
		"same name, only the arguments tell": {find("a", `{"x":1}`, ""), find("b", `{"x":2}`, ""), Changed,
			`mcp-b find{"x":2} now comes before mcp-a find{"x":1}`},
		"same name and arguments": {find("a", `{"x":1}`, ""), find("b", `{"x":1}`, ""), Same, unknown1},
	} {
		t.Run(name, func(t *testing.T) {
			checkOrder(t, chat([]use{c.first}, []use{c.then}), chat([]use{c.then}, []use{c.first}), c.want, c.text)
		})
	}
	t.Run("one ask, but both servers got such a call", func(t *testing.T) {
		a, b := find("a", `{}`, ""), find("b", `{}`, "")
		run := func(turns ...[]use) []*cassette.Event {
			return append(chat(turns...), toolCall(nil, b.server, b.name, b.args), toolCall(nil, "c", "stop", "{}"))
		}
		checkOrder(t, run([]use{a}, []use{notify}), run([]use{notify}, []use{a}), Same, "unknown for 6 of 6 pair(s)")
	})
	t.Run("no arguments", func(t *testing.T) {
		list := use{server: "a", name: "list", args: "null"}
		base, cand := chat([]use{list}, []use{del}), chat([]use{del}, []use{list})
		for _, evs := range [][]*cassette.Event{base, cand} { // the model writes {}, the client sends null
			for _, e := range evs {
				e.Response = json.RawMessage(strings.Replace(string(e.Response), `"input":null`, `"input":{}`, 1))
			}
		}
		checkOrder(t, base, cand, Changed, `mcp-b delete{"db":1} now comes before mcp-a list{}`)
	})
	t.Run("refused by the client", func(t *testing.T) {
		no := backup
		no.refused = true
		// The server got one backup: the first ask in one run, the second in the other.
		checkOrder(t, chat([]use{backup}, []use{del}, []use{no}), chat([]use{no}, []use{del}, []use{backup}), Same, unknown1)
	})
	t.Run("made without the model", func(t *testing.T) {
		alone := func(evs []*cassette.Event) []*cassette.Event {
			return append(evs, toolCall(evs, "a", "backup", backup.args))
		}
		checkOrder(t, alone(chat([]use{del})), alone(chat([]use{del})), Same, unknown1)
		checkOrder(t, alone(chat([]use{backup}, []use{del})), alone(chat([]use{del}, []use{backup})), Same, "unknown for 2 of 2 pair(s)")
	})
}

// An ignored argument differs in every run. It must not hide a changed order.
func TestOrderLeavesOutIgnoredArguments(t *testing.T) {
	run := func(ts int, names ...string) []*cassette.Event {
		var turns [][]use
		for _, n := range names {
			server := map[string]string{"backup": "a", "delete": "b"}[n]
			turns = append(turns, []use{{server: server, name: n, args: fmt.Sprintf(`{"db":1,"ts":%d}`, ts)}})
		}
		header := &cassette.Event{EventType: cassette.Header, Meta: m{"rules": m{"ignore": []string{"params.arguments.ts"}}}}
		return append([]*cassette.Event{header}, chat(turns...)...)
	}
	checkOrder(t, run(1, "backup", "delete"), run(2, "delete", "backup"), Changed, swapped1)
	checkOrder(t, run(1, "backup", "delete"), run(2, "backup", "delete"), Same, "1 pair(s) of calls in the same proven order")
}

func TestOrderAcrossConversations(t *testing.T) {
	two := func(ids1, ids2 string, first, second []use) []*cassette.Event {
		evs := talk(nil, llmproxy.OpenAI, all, fresh(ids1), first)
		return talk(evs, llmproxy.OpenAI, all, fresh(ids2), second)
	}
	// One agent does the backup and another one deletes. Which of them asks first is chance.
	checkOrder(t, two("x", "y", []use{backup}, []use{del}), two("x", "y", []use{del}, []use{backup}), Same, unknown1)
	// Some model servers use the same ids in every conversation.
	checkOrder(t, two("call", "call", []use{backup}, []use{del}), two("call", "call", []use{del}, []use{backup}), Same, unknown1)

	// The same call in two conversations: it is not known which is the first one.
	both := func(one, other [][]use) []*cassette.Event {
		return talk(talk(nil, llmproxy.Anthropic, all, fresh("x"), one...), llmproxy.Anthropic, all, fresh("y"), other...)
	}
	fwd, rev := [][]use{{backup}, {del}}, [][]use{{del}, {backup}}
	checkOrder(t, both(fwd, rev), both(rev, fwd), Same, "unknown for 4 of 4 pair(s)")
}

// Two agents take turns, and their model server gives both the same ids. The second request of
// the first agent carries the result of its backup, not of the other agent's delete.
func TestOrderWithEqualIDsInParallelConversations(t *testing.T) {
	evs := talk(nil, llmproxy.OpenAI, all, fresh("call"), []use{backup}, []use{notify})
	evs = talk(evs, llmproxy.OpenAI, all, fresh("call"), []use{del})
	turn := 0
	for _, e := range evs {
		if e.EventType == cassette.LLMExchange {
			e.Seq = []int{1, 3, 5, 2, 4}[turn]
			turn++
		}
	}
	checkOrder(t, evs, evs, Same, "unknown for 3 of 3 pair(s)")
}

func TestOrderWhenAResponseIsContinued(t *testing.T) {
	// backup, an answer to the user, then delete. The last request has no result in it.
	fwd, rev := [][]use{{backup}, {}, {del}}, [][]use{{del}, {}, {backup}}
	run := func(protocol string, turns [][]use) []*cassette.Event {
		return talk(nil, protocol, 1, fresh("call"), turns...)
	}
	checkOrder(t, run(llmproxy.Responses, fwd), run(llmproxy.Responses, rev), Changed, swapped1) // previous_response_id
	checkOrder(t, run(llmproxy.OpenAI, fwd), run(llmproxy.OpenAI, rev), Same, unknown1)          // a shortened history
}

func TestOrderIsUnknownWithoutUsableIDs(t *testing.T) {
	fwd, rev := [][]use{{backup}, {del}}, [][]use{{del}, {backup}}
	for name, ids := range map[string]func(turn, i int) string{
		"no ids":                          func(int, int) string { return "" },
		"every response counts from zero": func(_, i int) string { return fmt.Sprintf("call_%d", i) },
	} {
		t.Run(name, func(t *testing.T) {
			checkOrder(t, talk(nil, llmproxy.OpenAI, all, ids, fwd...), talk(nil, llmproxy.OpenAI, all, ids, rev...), Same, unknown1)
		})
	}
	t.Run("a result from before the recording", func(t *testing.T) {
		// The history starts with the result of an older call_0, so the delete of the first
		// request does not depend on the backup, which gets the same id later.
		run := func(first, then use) []*cassette.Event {
			evs := talk(nil, llmproxy.OpenAI, 0, fresh("call"), []use{first}, []use{then})
			evs[1].Request = jsonOf(m{"body": m{"messages": []any{m{"role": "tool", "tool_call_id": "call_1_0", "content": "old"}}}})
			return evs
		}
		checkOrder(t, run(del, backup), run(backup, del), Same, unknown1)
	})
	t.Run("two providers contradict each other", func(t *testing.T) {
		evs := talk(nil, llmproxy.OpenAI, 0, func(int, int) string { return "x" }, []use{backup})
		evs = append(evs, talk(nil, llmproxy.Anthropic, 0, func(int, int) string { return "y" }, []use{del})...)
		evs[1].Request = jsonOf(m{"body": m{"messages": []any{m{"role": "tool", "tool_call_id": "y"}}}})
		evs[4].Request = jsonOf(m{"body": m{"messages": []any{m{"content": []any{m{"type": "tool_result", "tool_use_id": "x"}}}}}})
		checkOrder(t, evs, evs, Same, unknown1)
	})
	t.Run("recorded without model requests", func(t *testing.T) {
		strip := func(evs []*cassette.Event) []*cassette.Event {
			for _, e := range evs {
				if e.EventType == cassette.LLMExchange {
					e.Request = nil
				}
			}
			return evs
		}
		checkOrder(t, strip(chat(fwd...)), strip(chat(rev...)), Same, unknown1)
	})
}

// An order is only one more check: a compromised run stays INCONCLUSIVE.
func TestSwappedOrderInACompromisedRun(t *testing.T) {
	cand := append(chat([]use{del}, []use{backup}), cassette.NewIssue("r", "llm", "bad_stream", cassette.ClassInconclusive, ""))
	checkOrder(t, chat([]use{backup}, []use{del}), cand, Inconclusive, swapped1)
}

// With a call missing on one server, the nth call is not the same call in both runs.
func TestOrderNeedsTheSameCallsOnEachConnection(t *testing.T) {
	r := Compare("test", chat([]use{backup}, []use{del}, []use{backup}), chat([]use{del}, []use{backup}), nil)
	if out := Render(r); r.Verdict != Changed || strings.Contains(out, "between connections") {
		t.Errorf("want CHANGED for the missing backup only, got\n%s", out)
	}
}

func TestLongListsOfSwapsAreShortened(t *testing.T) {
	var one [][]use
	for i := range 8 {
		one = append(one, []use{{server: "a", name: "step", args: fmt.Sprintf(`{"n":%d}`, i)}})
	}
	base, cand := append(one[:8:8], []use{del}), append([][]use{{del}}, one...)
	checkOrder(t, chat(base...), chat(cand...), Changed, "; and 3 more like this")
}
