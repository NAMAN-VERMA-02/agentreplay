package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
)

// HTTPServer is an MCP server reached over Streamable HTTP.
type HTTPServer struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// bridge makes an HTTP server look like a stdio one, so recording has one code path.
// It keeps what belongs to the transport: the session, the headers and the SSE framing.
//
// shortcut: it does not open the GET stream for messages a server sends on its own; add it when a server needs that.
type bridge struct {
	server HTTPServer
	client *http.Client
	issue  func(kind, detail string)
	wg     sync.WaitGroup

	outMu sync.Mutex
	out   *io.PipeWriter

	mu      sync.Mutex
	session string // Mcp-Session-Id, legacy era only
	version string // the version the legacy handshake settled on
}

// Dial returns the server as an Upstream. issue is called for anything the bridge cannot carry.
func (h HTTPServer) Dial(issue func(kind, detail string)) *Upstream {
	r, w := io.Pipe()
	b := &bridge{server: h, issue: issue, out: w, client: &http.Client{
		// Following a redirect would hand the configured credentials to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	return &Upstream{Stdin: b, Stdout: r}
}

// Write sends one message. Requests run side by side as they do on stdio; the handshake
// and notifications finish first, because the messages after them depend on them.
func (b *bridge) Write(line []byte) (int, error) {
	msg, ok := parse(line)
	if !ok {
		return len(line), nil // the shim has already reported it
	}
	if classify(msg) == kRequest && msg["method"] != "initialize" {
		body := bytes.Clone(line)
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.post(body, msg)
		}()
		return len(line), nil
	}
	b.post(line, msg)
	return len(line), nil
}

// Close lets open requests finish and ends the session. It does not block: the shim
// stops waiting for the reader after a few seconds.
func (b *bridge) Close() error {
	go func() {
		b.wg.Wait()
		if b.session != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if req, err := b.request(ctx, http.MethodDelete, nil, nil); err == nil {
				if resp, err := b.client.Do(req); err == nil { // a server may refuse this; nothing depends on it
					resp.Body.Close()
				}
			}
		}
		b.out.Close()
	}()
	return nil
}

func (b *bridge) request(ctx context.Context, method string, body []byte, msg map[string]any) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.server.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range b.server.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if v, _ := metaOf(msg)[metaVersion].(string); v >= ModernVersion { // 2026-07-28 repeats these in headers
		req.Header.Set("MCP-Protocol-Version", v)
		name, _ := msg["method"].(string)
		req.Header.Set("Mcp-Method", name)
		params, _ := msg["params"].(map[string]any)
		key := map[string]string{"tools/call": "name", "prompts/get": "name", "resources/read": "uri"}[name]
		if s, ok := params[key].(string); ok {
			req.Header.Set("Mcp-Name", headerValue(s))
		}
		return req, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != "" {
		req.Header.Set("Mcp-Session-Id", b.session)
	}
	if b.version != "" {
		req.Header.Set("MCP-Protocol-Version", b.version)
	}
	return req, nil
}

// headerValue wraps a value that a header cannot carry as it is.
func headerValue(s string) string {
	plain := s == strings.TrimSpace(s) && !(strings.HasPrefix(s, "=?base64?") && strings.HasSuffix(s, "?="))
	for _, r := range s {
		plain = plain && r >= ' ' && r <= '~'
	}
	if plain {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

func (b *bridge) post(line []byte, msg map[string]any) {
	isRequest := classify(msg) == kRequest
	fail := func(kind, detail string) {
		b.issue(kind, detail)
		if isRequest { // the agent must get an answer, or it waits forever
			e, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "error": map[string]any{"code": -32000, "message": "agentreplay: " + detail}})
			b.send(e)
		}
	}
	req, err := b.request(context.Background(), http.MethodPost, bytes.TrimSpace(line), msg)
	if err != nil {
		fail("http_error", "bad MCP server URL")
		return
	}
	resp, err := b.client.Do(req)
	if err != nil {
		fail("http_error", "the MCP server could not be reached") // err holds the URL, which can hold a key
		return
	}
	defer resp.Body.Close()
	if !isRequest {
		if resp.StatusCode/100 != 2 {
			fail("http_error", fmt.Sprintf("the MCP server answered %v with HTTP %d", msg["method"], resp.StatusCode))
		}
		return
	}
	if !b.relay(resp, msg) {
		fail("http_error", fmt.Sprintf("the MCP server answered %v with HTTP %d and no usable JSON-RPC response", msg["method"], resp.StatusCode))
	}
}

// relay passes on every message in the body and reports whether the answer was among them.
func (b *bridge) relay(resp *http.Response, request map[string]any) bool {
	pass := func(raw []byte) (answered bool) {
		msg, ok := parse(raw)
		if !ok {
			return false
		}
		if classify(msg) == kResponse {
			if idKey(msg) != idKey(request) {
				return false
			}
			answered = true
			if request["method"] == "initialize" {
				result, _ := msg["result"].(map[string]any)
				b.mu.Lock()
				b.session = resp.Header.Get("Mcp-Session-Id")
				b.version, _ = result["protocolVersion"].(string)
				b.mu.Unlock()
			}
			if request["method"] == "tools/list" && bytes.Contains(raw, []byte(`"x-mcp-header"`)) {
				b.issue("unsupported_header_params", "a tool wants arguments repeated in Mcp-Param headers, which v1 does not send")
			}
		}
		b.send(cassette.Canonical(msg)) // one line, whatever the layout of the body
		return answered
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		raw, err := io.ReadAll(resp.Body)
		return err == nil && pass(raw)
	}
	var data []byte
	answered := false
	br := bufio.NewReader(resp.Body)
	for { // to the end: a notification may follow the answer
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(append(data, rest...), '\n')
		}
		if (len(line) == 0 || err != nil) && len(data) > 0 {
			answered, data = pass(data) || answered, nil
		}
		if err != nil {
			return answered
		}
	}
}

func (b *bridge) send(line []byte) {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	b.out.Write(append(line, '\n'))
}
