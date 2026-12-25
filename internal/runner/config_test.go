package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/redact"
)

func TestShimConfig(t *testing.T) {
	t.Setenv("MCP_TOKEN", "s3cret-token")
	write := func(mode, config string) (string, string, error) {
		dir := t.TempDir()
		in := filepath.Join(dir, "in.json")
		os.WriteFile(in, []byte(config), 0o600)
		path, _, err := writeShimConfig(Options{Mode: mode, MCPConfig: in, ShimCmd: []string{"agentreplay", "mcp-shim"}, Key: []byte("k")}, dir, "r", redact.Rules{})
		out, _ := os.ReadFile(path)
		file, _ := os.ReadFile(filepath.Join(dir, "http-0.json"))
		return string(out), string(file), err
	}
	const web = `{"mcpServers":{"web":{"type":"http","url":"https://${MCP_HOST:-example.com}/mcp","headers":{"Authorization":"Bearer ${MCP_TOKEN}"}}}}`

	out, file, err := write("record", web)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "s3cret") || !strings.Contains(out, "--http") {
		t.Errorf("the generated config must point at a file and hold no token:\n%s", out)
	}
	if !strings.Contains(file, "https://example.com/mcp") || !strings.Contains(file, "Bearer s3cret-token") {
		t.Errorf("variables were not resolved: %s", file)
	}
	if _, file, err := write("replay", strings.Replace(web, "MCP_TOKEN", "UNSET_TOKEN", 1)); err != nil || file != "" {
		t.Errorf("replay must not need the credentials: %v %s", err, file)
	}
	for name, bad := range map[string]string{
		"unset variable": strings.Replace(web, "MCP_TOKEN", "UNSET_TOKEN", 1),
		"old SSE":        `{"mcpServers":{"web":{"type":"sse","url":"https://example.com"}}}`,
		"empty entry":    `{"mcpServers":{"web":{}}}`,
	} {
		if _, _, err := write("record", bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
