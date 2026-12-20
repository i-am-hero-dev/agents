package host

import (
	"context"

	"github.com/i-am-hero-dev/agents/internal/commandid"
)

// WithCommandID scopes a stable ID to one Send or SendParts call. Reuse
// the ID only to retry that command against the same keeper. An empty ID
// requests a fresh command. Use a separate context for each command.
func WithCommandID(ctx context.Context, id string) context.Context {
	return commandid.With(ctx, id)
}
