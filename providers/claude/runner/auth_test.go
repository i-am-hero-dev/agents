package runner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

func TestRunStreamStopsOnAuthRetry(t *testing.T) {
	// The real CLI retries a 401 ten times over minutes; the run must end at
	// the first api_retry for 401.
	bin := shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":401,"error":"authentication_failed","session_id":"sess-x"}'`+
		"\nsleep 20\n"+`echo '{"type":"result","result":"late"}'`)
	r := New(WithBinary(bin), WithTimeout(30*time.Second))
	start := time.Now()
	res, err := r.RunStream(context.Background(), Input{Prompt: "x"}, nil)
	assert.Less(t, time.Since(start), 10*time.Second, "waited out the retries")
	ae, ok := claudecli.IsAuthError(err)
	require.True(t, ok, "err = %v", err)
	assert.Equal(t, 401, ae.Status)
	assert.Equal(t, "sess-x", ae.SessionID)
	require.NotNil(t, res)
	assert.False(t, DefaultRetryable(res, err))
}

func TestRunStreamKeepsTransientRetries(t *testing.T) {
	bin := shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":529}'`+"\n"+
		`echo '{"type":"result","subtype":"success","result":"ok","session_id":"sess-x"}'`)
	res, err := New(WithBinary(bin)).RunStream(context.Background(), Input{Prompt: "x"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "ok", res.ResultText)
}

const authResult = `{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"Invalid API key","session_id":"sess-x"}`

func TestWithAPIRetriesSetsEnv(t *testing.T) {
	bin := shFake(t, `echo "retries=$CLAUDE_CODE_MAX_RETRIES"`)
	res, err := New(WithBinary(bin), WithAPIRetries(0)).Run(context.Background(), Input{Prompt: "x"})
	require.NoError(t, err)
	assert.Equal(t, "retries=0", res.Response)
	res, err = New(WithBinary(bin)).Run(context.Background(), Input{Prompt: "x"})
	require.NoError(t, err)
	assert.Equal(t, "retries=", res.Response, "unset by default: the CLI keeps its own retries")
	assert.Equal(t, 3, *New(WithAPIRetries(3)).Effective(Input{}).APIRetries)
}

func TestRunJSONAuthError(t *testing.T) {
	for name, exit := range map[string]string{"exit1": "exit 1", "exit0": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			bin := shFake(t, "echo '"+authResult+"'\n"+exit)
			_, err := New(WithBinary(bin)).RunJSON(context.Background(), Input{Prompt: "x"})
			ae, ok := claudecli.IsAuthError(err)
			require.True(t, ok, "err = %v", err)
			assert.Equal(t, 401, ae.Status)
			assert.Equal(t, "sess-x", ae.SessionID)
		})
	}
	// A non-auth failure stays a ProcessError.
	bin := shFake(t, `echo '{"type":"result","is_error":true,"api_error_status":500}'`+"\nexit 1")
	_, err := New(WithBinary(bin)).RunJSON(context.Background(), Input{Prompt: "x"})
	_, isPE := IsProcessError(err)
	assert.True(t, isPE, "err = %v", err)
}

func TestRunStreamResultAuthError(t *testing.T) {
	bin := shFake(t, initLine+"\necho '"+authResult+"'")
	_, err := New(WithBinary(bin)).RunStream(context.Background(), Input{Prompt: "x"}, nil)
	ae, ok := claudecli.IsAuthError(err)
	require.True(t, ok, "err = %v", err)
	assert.Equal(t, 401, ae.Status)
}

func TestAuthEventsReachProgressAndCost(t *testing.T) {
	bin := shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":401}'`+"\nsleep 20\n")
	var sawRetry bool
	_, err := New(WithBinary(bin)).RunStream(context.Background(), Input{Prompt: "x"}, func(ev claudecli.StreamEvent, _ int) {
		if ev.Subtype == "api_retry" {
			sawRetry = true
		}
	})
	_, ok := claudecli.IsAuthError(err)
	require.True(t, ok, "err = %v", err)
	assert.True(t, sawRetry, "progress did not see the api_retry event")

	// A final 401 result keeps its cost; a 403 api_retry is left to the CLI.
	bin = shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":403}'`+"\n"+
		`echo '{"type":"result","is_error":true,"api_error_status":401,"total_cost_usd":0.02,"session_id":"sess-x"}'`)
	res, err := New(WithBinary(bin)).RunStream(context.Background(), Input{Prompt: "x"}, nil)
	_, ok = claudecli.IsAuthError(err)
	require.True(t, ok, "err = %v", err)
	require.NotNil(t, res)
	assert.InDelta(t, 0.02, res.TotalCostUSD, 1e-9)
}
