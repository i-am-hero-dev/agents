package client

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/i-am-hero-dev/agents/transport"
	"github.com/stretchr/testify/require"
)

// A completed journal leaves no Client after TakeOver. Exercise the session
// lifecycle against a daemon with resources left behind by a previous host.
func TestKeptDockerWithoutClient(t *testing.T) {
	for _, state := range []string{"running", "exited"} {
		t.Run(state, func(t *testing.T) {
			id := NewSessionID()
			socket := filepath.Join(t.TempDir(), "d")
			l, err := net.Listen("unix", socket)
			require.NoError(t, err)
			deleted := make(chan string, 8)
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted <- r.URL.Path
					w.WriteHeader(http.StatusNoContent)
					return
				}
				filters := r.URL.Query().Get("filters")
				if r.URL.Path != "/containers/json" || !strings.Contains(filters, "cag.sandbox=kept-"+id) {
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				if strings.Contains(filters, "cag.role=agent") {
					fmt.Fprintf(w, `[{"Id":"agent","State":%q}]`, state)
					return
				}
				fmt.Fprint(w, `[{"Id":"gateway"}]`)
			})}
			go func() { _ = srv.Serve(l) }()
			defer srv.Close()
			d := transport.DockerSandbox{Engine: transport.Engine{Socket: socket}, Sandbox: transport.Sandbox{Workspace: transport.Workspace{HostPath: t.TempDir()}}}
			cfg := SessionConfig{Config: Config{Transport: d}, ID: id, Keeper: &transport.Keeper{Dir: t.TempDir()}, LockDir: t.TempDir()}
			s, err := OpenSession(cfg)
			require.NoError(t, err)
			ctx := context.Background()
			live, err := s.TakeOver(ctx)
			require.NoError(t, err)
			require.False(t, live)
			require.NoError(t, s.Detach(ctx))
			require.Empty(t, deleted)
			lock, err := LockSession(cfg.LockDir, id, "other")
			require.NoError(t, err)
			require.ErrorIs(t, s.Stop(ctx), ErrHeldElsewhere)
			require.NoError(t, lock.Unlock())
			require.Empty(t, deleted)
			require.NoError(t, s.Close())
			if state == "running" {
				require.Empty(t, deleted)
				return
			}
			require.Len(t, deleted, 3)
			require.Equal(t, "/containers/agent", <-deleted)
			require.Equal(t, "/containers/gateway", <-deleted)
			require.Equal(t, "/networks/kept-"+id+"-net", <-deleted)
		})
	}
}
