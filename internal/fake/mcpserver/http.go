package mcpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
)

const session = "session-1"

// HTTPHandler serves the same tools over Streamable HTTP, as strictly as the spec allows:
// it refuses a request without the token, the session (legacy) or the mirrored headers (modern).
func HTTPHandler(token string) http.Handler {
	var ticket atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			return
		}
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name string         `json:"name"`
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		json.Unmarshal(body, &msg)
		var out bytes.Buffer
		s := &server{out: &out, ticket: &ticket}
		if v := msg.Params.Meta["io.modelcontextprotocol/protocolVersion"]; v != nil {
			if r.Header.Get("MCP-Protocol-Version") != v || r.Header.Get("Mcp-Method") != msg.Method || r.Header.Get("Mcp-Name") != msg.Params.Name {
				http.Error(w, "headers do not match the body", http.StatusBadRequest)
				return
			}
		} else if msg.Method != "initialize" {
			if r.Header.Get("Mcp-Session-Id") != session || r.Header.Get("MCP-Protocol-Version") != "2025-11-25" {
				http.Error(w, "no session", http.StatusBadRequest)
				return
			}
			s.legacy.Store(true)
		}
		if msg.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.handle(body)
		s.wg.Wait()
		if msg.Method == "initialize" { // one plain JSON answer, the rest as events
			w.Header().Set("Mcp-Session-Id", session)
			w.Header().Set("Content-Type", "application/json")
			w.Write(out.Bytes())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, line := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", line)
		}
	})
}
