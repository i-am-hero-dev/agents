package transport

import (
	"strings"

	"github.com/i-am-hero-dev/agents/gateway"
)

// TCPForward is a plain TCP pipe through a sandbox's gateway (see
// AppleSandbox.Forwards and gateway.Forward): the agent connects to the
// gateway's IP at Port and the gateway dials Target.
type TCPForward = gateway.Forward

// ForwardEnv is the environment name that tells the agent where a forward
// is: SANDBOX_FWD_<NAME>, upper case, "-" as "_".
func ForwardEnv(name string) string {
	return "SANDBOX_FWD_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}
