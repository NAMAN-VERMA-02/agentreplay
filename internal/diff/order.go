package diff

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/llmproxy"
)

// Every connection numbers its own events, so a cassette holds no order for the whole run.
// Arrival times would not give one: parallel calls also arrive one after the other. The model
// requests do prove some orders. If a request carries the result of A and the response to it
// asks for B, then B was asked after A was answered. The order of any other two calls is
// unknown: it is reported as such and never changes the verdict.

// ask is one tool call in a model response.
type ask struct {
	ev   *cassette.Event
	call llmproxy.Call
}

// slot names a call the same way in both runs: the nth call on a connection with this name
// and these arguments.
type slot struct {
	conn, key string
	n         int
}

func (s slot) String() string {
	if s.n > 0 {
		return fmt.Sprintf("%s %s (call %d)", s.conn, s.key, s.n+1)
	}
	return s.conn + " " + s.key
}

// runOrder is what one run proves about the order of its calls.
type runOrder struct {
	asks     map[slot]*ask
	answered map[*cassette.Event]map[*ask]bool // the calls whose results were known when the model was asked
}

// follows reports whether b was asked after a was answered.
func (o runOrder) follows(b, a *ask) bool { return o.answered[b.ev][a] && !o.answered[a.ev][b] }

// orderBetween compares the order of calls on different connections. Each connection must have
// the same sequence in both runs, or the nth call would not be the same call. The check is nil
// if no order is proven in both runs.
func orderBetween(base, cand []*cassette.Event, calls []ToolCall, mcp map[string]map[string]bool, ignore cassette.IgnorePaths) (*Check, []string) {
	pairs, onConn := 0, map[string]int{}
	for i, c := range calls {
		pairs += i - onConn[c.Conn]
		onConn[c.Conn]++
	}
	if pairs == 0 {
		return nil, nil
	}
	b, c := orderOf(base, mcp, ignore), orderOf(cand, mcp, ignore)
	var slots []slot
	for s := range b.asks {
		if c.asks[s] != nil {
			slots = append(slots, s)
		}
	}
	slices.SortFunc(slots, func(x, y slot) int {
		return cmp.Or(strings.Compare(x.conn, y.conn), strings.Compare(x.key, y.key), x.n-y.n)
	})
	same := 0
	var swapped, together []string
	for _, first := range slots {
		for _, then := range slots {
			if first.conn == then.conn || !b.follows(b.asks[then], b.asks[first]) {
				continue
			}
			switch f, t := c.asks[first], c.asks[then]; {
			case c.follows(t, f):
				same++
			case c.follows(f, t):
				swapped = append(swapped, fmt.Sprintf("%s now comes before %s", then, first))
			case f.ev == t.ev:
				together = append(together, fmt.Sprintf("%s no longer waits for the result of %s: the model asked for both in one response", then, first))
			}
		}
	}
	notes := firstFew(together)
	if unknown := pairs - same - len(swapped); unknown > 0 {
		notes = append(notes, fmt.Sprintf("order between connections: unknown for %d of %d pair(s) of calls, so not compared", unknown, pairs))
	}
	if same+len(swapped) == 0 {
		return nil, notes
	}
	ch := &Check{Level: "structural", Name: "tool order between connections", Pass: len(swapped) == 0,
		Detail: fmt.Sprintf("%d pair(s) of calls in the same proven order", same)}
	if !ch.Pass {
		ch.Detail = strings.Join(firstFew(swapped), "; ")
	}
	return ch, notes
}

// firstFew shortens a list: one call that moved can change places with many others.
func firstFew(lines []string) []string {
	const most = 5
	if len(lines) <= most {
		return lines
	}
	return append(slices.Clone(lines[:most]), fmt.Sprintf("and %d more like this", len(lines)-most))
}

func orderOf(evs []*cassette.Event, mcp map[string]map[string]bool, ignore cassette.IgnorePaths) runOrder {
	var asks []*ask
	links := map[*cassette.Event]llmproxy.Links{}
	callID, responseID := unique[ask]{}, unique[cassette.Event]{}
	for _, e := range evs {
		if e.EventType != cassette.LLMExchange {
			continue
		}
		for _, c := range llmproxy.Calls(e) {
			a := &ask{e, c}
			asks = append(asks, a)
			callID.add(c.ID, a)
		}
		links[e] = llmproxy.LinksOf(e)
		responseID.add(links[e].Response, e)
	}
	// An id that a request used before the model gave it out belongs to an older call too.
	early := func(given, used *cassette.Event) bool {
		return given.ConnectionID == used.ConnectionID && given.Seq >= used.Seq
	}
	for e, l := range links {
		for _, id := range l.Results {
			if a := callID[id]; a != nil && early(a.ev, e) {
				callID[id] = nil
			}
		}
		if r := responseID[l.Previous]; r != nil && early(r, e) {
			responseID[l.Previous] = nil
		}
	}

	o := runOrder{map[slot]*ask{}, map[*cassette.Event]map[*ask]bool{}}
	var known func(e *cassette.Event) map[*ask]bool
	known = func(e *cassette.Event) map[*ask]bool {
		if set, ok := o.answered[e]; ok {
			return set
		}
		set := map[*ask]bool{}
		o.answered[e] = set
		for _, id := range slices.Backward(links[e].Results) { // the last one usually brings the others with it
			if a := callID[id]; a != nil && !set[a] {
				set[a] = true
				for earlier := range known(a.ev) {
					set[earlier] = true
				}
			}
		}
		if r := responseID[links[e].Previous]; r != nil {
			for earlier := range known(r) {
				set[earlier] = true
			}
		}
		return set
	}
	for _, a := range asks {
		known(a.ev)
	}

	for s, group := range callsMade(evs, asks, mcp, ignore) {
		for _, a := range group {
			earlier, later := 0, 0
			for _, other := range group {
				if o.follows(a, other) {
					earlier++
				} else if o.follows(other, a) {
					later++
				}
			}
			if earlier+later == len(group)-1 { // or it is not known which of these equal calls it is
				s.n = earlier
				o.asks[s] = a
			}
		}
	}
	return o
}

// callsMade finds the calls that the asks led to. It leaves out every call for which the asks
// and the calls a server received do not match one to one: the client refused one, the agent
// made one without the model, or the name fits two servers.
func callsMade(evs []*cassette.Event, asks []*ask, mcp map[string]map[string]bool, ignore cassette.IgnorePaths) map[slot][]*ask {
	received := map[slot]int{}
	for _, c := range toolCalls(evs, ignore) {
		received[slot{conn: c.Conn, key: withoutEmptyArgs(c.Name, c.Key)}]++
	}
	made, unclear := map[slot][]*ask{}, map[slot]bool{}
	for _, a := range asks {
		tools := servedByMCP(a.call.Name, mcp)
		if len(tools) == 0 { // the agent's own function: the ask is all there is to see
			s := slot{conn: a.ev.ConnectionID, key: a.call.Name + string(cassette.Canonical(a.call.Args))}
			made[s] = append(made[s], a)
			received[s]++
		}
		args := ignore.ToolArgsKey(map[string]any{"params": map[string]any{"arguments": a.call.Args}}) // as in toolCalls
		var fits []slot
		for _, t := range tools {
			if s := (slot{conn: t.conn, key: withoutEmptyArgs(t.name, t.name+args)}); received[s] > 0 {
				fits = append(fits, s)
			}
		}
		for _, s := range fits {
			made[s] = append(made[s], a)
			unclear[s] = unclear[s] || len(fits) > 1
		}
	}
	for s, group := range made {
		if unclear[s] || len(group) != received[s] {
			delete(made, s)
		}
	}
	return made
}

// withoutEmptyArgs gives a call without arguments one key: the model sends {} or an empty
// string where the client may send null.
func withoutEmptyArgs(name, key string) string {
	switch strings.TrimPrefix(key, name) {
	case "null", `""`, "{}":
		return name + "{}"
	}
	return key
}

// unique maps ids to what they name. An id that was given out twice names nothing: some
// servers number the calls of every response from 0.
type unique[T any] map[string]*T

func (u unique[T]) add(id string, v *T) {
	if _, used := u[id]; used || id == "" {
		v = nil
	}
	u[id] = v
}
