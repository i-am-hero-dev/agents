package transport

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/i-am-hero-dev/agents/mcp"
)

// MCPServer is one HTTP MCP server a sandboxed agent may use. Nothing is
// read from the local Claude Code config: name, URL and credential are given
// explicitly, and a sandbox has no MCP server that is not listed here.
type MCPServer struct {
	// Name is the server name the agent sees (tools are mcp__<Name>__*):
	// lowercase letters, digits and '-', at most 36 characters.
	Name string
	// URL is the server's endpoint, reached by the gateway (not the agent).
	URL string
	// Header carries the credential; default "Authorization".
	Header string
	// Value is the header's full value, e.g. "Bearer <token>". Required.
	Value string
}

// mcpName is the gateway's route-name rule ([a-z0-9-], at most 40 bytes)
// minus the "mcp-" prefix. One rule for both helpers also keeps sbx's derived
// env names (CAG_MCP_<NAME>) distinct: '-' is the only separator.
var mcpName = regexp.MustCompile(`^[a-z0-9-]{1,36}$`)

// MCPRoutes turns servers into gateway routes, which hold the credentials,
// and the --mcp-config JSON for the agent, which points each server at its
// route and holds none. Pass the routes to DockerSandbox/AppleSandbox.Routes
// and the config as runner.Input.MCPConfigPath; add the names to
// runner.WithToolLockdown to let the agent use only those tools.
func MCPRoutes(servers ...MCPServer) ([]GatewayRoute, string, error) {
	var routes []GatewayRoute
	cfg := map[string]mcp.ServerConfig{}
	for _, s := range servers {
		if !mcpName.MatchString(s.Name) {
			return nil, "", fmt.Errorf("mcp: bad server name %q", s.Name)
		}
		if _, dup := cfg[s.Name]; dup {
			return nil, "", fmt.Errorf("mcp: duplicate server %q", s.Name)
		}
		if s.URL == "" || s.Value == "" {
			return nil, "", fmt.Errorf("mcp: server %q needs a URL and a credential value", s.Name)
		}
		h := s.Header
		if h == "" {
			h = "Authorization"
		}
		routes = append(routes, GatewayRoute{Name: "mcp-" + s.Name, Upstream: s.URL, Header: h, Value: s.Value})
		cfg[s.Name] = mcp.ServerConfig{Type: "http", URL: GatewayURL("mcp-"+s.Name) + "/"} // "/" maps to URL itself
	}
	js, err := mcp.ConfigJSON(cfg)
	if err != nil {
		return nil, "", err
	}
	return routes, js, nil
}

// strictMCP makes MCP deny-by-default for a sandboxed claude: with
// --strict-mcp-config the CLI loads only servers given by --mcp-config, never
// a .mcp.json from the workspace. Other binaries are left alone.
func strictMCP(binary string, args []string) []string {
	if filepath.Base(binary) != "claude" || slices.Contains(args, "--strict-mcp-config") {
		return args
	}
	return append(append([]string(nil), args...), "--strict-mcp-config")
}

// SbxMCPServer is one HTTP MCP server for an SbxSandbox. There is no gateway
// in sbx: the agent talks to URL directly and the sbx proxy swaps the
// credential in. ValueEnv names the host environment variable that holds the
// header's full value (e.g. "Bearer <token>"); it is read by SbxSandbox.Up
// and never enters the VM.
type SbxMCPServer struct {
	Name     string
	URL      string
	Header   string // default "Authorization"
	ValueEnv string
}

// SbxMCP turns servers into sbx secrets (put them in SbxSandbox.Secrets),
// the host:port entries the sandbox must allow (add them to Network.Allow),
// and the --mcp-config JSON for the agent. In that config each header is
// ${CAG_MCP_<NAME>}, which the CLI expands from the VM's environment, where it
// holds only a placeholder; the sbx proxy replaces the placeholder with the
// real value on requests to that server's host.
func SbxMCP(servers ...SbxMCPServer) (secrets []SbxSecret, allow []string, config string, err error) {
	cfg := map[string]mcp.ServerConfig{}
	for _, s := range servers {
		if !mcpName.MatchString(s.Name) {
			return nil, nil, "", fmt.Errorf("mcp: bad server name %q", s.Name)
		}
		if _, dup := cfg[s.Name]; dup {
			return nil, nil, "", fmt.Errorf("mcp: duplicate server %q", s.Name)
		}
		u, perr := url.Parse(s.URL)
		if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || s.ValueEnv == "" {
			return nil, nil, "", fmt.Errorf("mcp: server %q needs an http(s) URL and a ValueEnv", s.Name)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		h := s.Header
		if h == "" {
			h = "Authorization"
		}
		env := "CAG_MCP_" + strings.ToUpper(strings.ReplaceAll(s.Name, "-", "_"))
		secrets = append(secrets, SbxSecret{Env: env, Hosts: []string{u.Hostname()}, ValueEnv: s.ValueEnv,
			Placeholder: "cag-mcp-placeholder-" + strings.ToLower(s.Name)})
		allow = append(allow, net.JoinHostPort(u.Hostname(), port))
		cfg[s.Name] = mcp.ServerConfig{Type: "http", URL: s.URL, Headers: map[string]string{h: "${" + env + "}"}}
	}
	config, err = mcp.ConfigJSON(cfg)
	if err != nil {
		return nil, nil, "", err
	}
	return secrets, allow, config, nil
}
