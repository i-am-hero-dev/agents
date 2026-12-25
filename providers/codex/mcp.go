package codex

import (
	"errors"
	"net/url"
	"regexp"
)

// MCPServer is a streamable HTTP MCP server of one thread.
type MCPServer struct {
	URL string
	// Headers go with every request, such as Authorization. Codex keeps them in
	// memory only: they are in no event, config file or saved rollout.
	Headers map[string]string
	// Trusted runs the server's tools without asking. A call of any other server
	// fails when Codex wants an approval for it: Session cannot answer that kind
	// of request yet.
	Trusted bool
}

var mcpName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func checkMCPServers(servers map[string]MCPServer) error {
	for name, s := range servers {
		if !mcpName.MatchString(name) {
			return errors.New("codex: MCP server name: use letters, digits, - and _")
		}
		// The URL can hold a secret, so it is not in the error.
		if u, err := url.Parse(s.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("codex: MCP server " + name + " needs an http or https URL")
		}
	}
	return nil
}

// mcpConfig is the servers as config overrides of thread/start.
func mcpConfig(servers map[string]MCPServer) map[string]any {
	out := make(map[string]any, len(servers))
	for name, s := range servers {
		c := map[string]any{"url": s.URL}
		if len(s.Headers) > 0 {
			c["http_headers"] = s.Headers
		}
		if s.Trusted {
			c["default_tools_approval_mode"] = "approve"
		}
		out[name] = c
	}
	return map[string]any{"mcp_servers": out}
}
