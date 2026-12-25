package codex

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPServersAreChecked(t *testing.T) {
	dir := t.TempDir()
	for name, s := range map[string]MCPServer{
		"with.dot": {URL: "https://example.com/mcp"},
		"":         {URL: "https://example.com/mcp"},
		"nourl":    {},
		"file":     {URL: "file:///secret-path"},
	} {
		_, err := Open(Config{ID: "id", Cwd: dir, Socket: filepath.Join(dir, "s"), MCPServers: map[string]MCPServer{name: s}})
		if err == nil {
			t.Errorf("server %q accepted", name)
		} else if strings.Contains(err.Error(), "secret-path") {
			t.Errorf("the error shows the URL: %v", err)
		}
	}
}

func TestMCPConfig(t *testing.T) {
	got, err := json.Marshal(mcpConfig(map[string]MCPServer{
		"asks":    {URL: "https://a.example/mcp"},
		"trusted": {URL: "https://b.example/mcp", Headers: map[string]string{"Authorization": "Bearer x"}, Trusted: true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"mcp_servers":{"asks":{"url":"https://a.example/mcp"},"trusted":{"default_tools_approval_mode":"approve","http_headers":{"Authorization":"Bearer x"},"url":"https://b.example/mcp"}}}`
	if string(got) != want {
		t.Fatalf("config = %s", got)
	}
}
