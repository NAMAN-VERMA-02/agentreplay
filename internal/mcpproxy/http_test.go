package mcpproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/cassette"
	"github.com/NAMAN-VERMA-02/agentreplay/internal/fake/mcpserver"
)

func startHTTP(t *testing.T, era Era, url, token string) *harness {
	t.Helper()
	var h *harness
	up := HTTPServer{URL: url, Headers: map[string]string{"Authorization": "Bearer " + token}}.Dial(func(kind, detail string) {
		h.note(kind, detail)
	})
	h = startWith(t, "record", era, nil, up)
	return h
}

// The full session from the stdio tests, recorded over HTTP and replayed without a server.
func TestRecordOverHTTPThenReplay(t *testing.T) {
	const token = "plain-token-no-pattern"
	for _, era := range []Era{Legacy, Modern} {
		t.Run(string(era), func(t *testing.T) {
			srv := httptest.NewServer(mcpserver.HTTPHandler(token))
			rec := startHTTP(t, era, srv.URL, token)
			script(t, rec, func(i int) any { return i + 1 })
			base := rec.finish()
			srv.Close()
			if got := issues(base); len(got) != 0 {
				t.Fatalf("recording has issues: %v", got)
			}
			if raw, _ := os.ReadFile(rec.path); strings.Contains(string(raw), token) {
				t.Fatal("the configured token reached the cassette")
			}
			rep := start(t, "replay", era, base)
			script(t, rep, func(i int) any { return fmt.Sprintf("other-%d", i) })
			if got := issues(rep.finish()); len(got) != 0 {
				t.Fatalf("replay has issues: %v", got)
			}
		})
	}
}

// Whatever goes wrong, the agent gets an answer and the recording is not a baseline.
func TestHTTPFailuresAreIssues(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed with Authorization %q", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	for name, handler := range map[string]http.HandlerFunc{
		"wrong token": mcpserver.HTTPHandler("right").ServeHTTP,
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		},
		"accepted only": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) },
		"stream cut": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"jsonrpc\"")
		},
		"someone else's id": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"jsonrpc":"2.0","id":99,"result":{}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			defer srv.Close()
			h := startHTTP(t, Legacy, srv.URL, "wrong")
			got := h.call(1, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
			if got["error"] == nil {
				t.Errorf("the agent got %v, want an error", got)
			}
			if is := issues(h.finish()); is["http_error"] != cassette.ClassInconclusive {
				t.Errorf("issues %v, want http_error", is)
			}
		})
	}
}

func TestHeaderValue(t *testing.T) {
	for in, want := range map[string]string{"read_file": "read_file", "naïve": "=?base64?bmHDr3Zl?=", " x": "=?base64?IHg=?=", "a\nb": "=?base64?YQpi?="} {
		if got := headerValue(in); got != want {
			t.Errorf("headerValue(%q) = %q, want %q", in, got, want)
		}
	}
}
