// Package keeper keeps an agent process running while the program that
// drives it (the controller) stops, restarts or crashes, and lets a new
// controller attach to it without losing or repeating anything.
//
// A keeper is a small process of its own (Main, or Run in-process for
// tests). It starts the agent with pipes, writes everything into a journal
// in a private directory, and serves one controller at a time over a unix
// socket in that directory. The library never decides how the keeper process
// outlives its parent: a host app starts it as a launchd job, a systemd unit
// or a plain detached process.
//
// # Directory
//
// The keeper's directory is created 0700 and must belong to the controller's
// user. It holds:
//
//	keeper.json   version, keeper and agent pids, agent argv; written once the
//	              socket listens (its presence means "ready")
//	journal.jsonl one Record per line, seq 1, 2, 3...
//	stderr.log    the agent's stderr, cut at Config.MaxStderr bytes
//	epoch         the epoch of the last attach
//	sock          the controller socket (0600)
//	exit.json     how the agent ended (Exit); the terminal status
//
// Never put the directory inside the agent's work dir or mount it into its
// sandbox: whoever can reach the socket can drive the agent.
//
// # Journal
//
// Every line the agent writes to stdout is a Record of kind "out", in order.
// A last line without a newline is kept as "partial" when the agent exits.
// Every command a controller sends is journaled ("in", "eof", "signal")
// before it reaches the agent, with the controller's command id (an "in"
// may carry the controller's Note, never sent to the agent), and its outcome
// after it as a "done" record (Ref = the command's seq, Code empty when it
// was carried out): a written line is known to have reached the agent only
// from its "done". "exit" closes the journal. Seq numbers are the keeper's own, gapless and never
// reused, so a consumer deduplicates by seq.
//
// # Protocol v1
//
// JSON lines in both directions over the socket. The controller opens with
//
//	{"op":"attach","v":1,"after":N}
//
// The keeper raises the epoch (persisted in the epoch file), fences the
// previous controller (it gets {"t":"fenced"} and its connection closes) and
// answers, in this order and atomically with respect to new output:
//
//	{"t":"hello","v":1,"epoch":E,"snapshot":{...}}
//	{"t":"rec","rec":{...}}  every Record with seq > N, then new ones live
//
// The snapshot holds the agent's state (running or exited), the last seq at
// the moment of attach, the pending control requests the Tracker sees (the
// agent asked, nobody answered yet) and the outcome of recent command ids.
// Records with seq <= last seq are the replay; everything after is live. No
// record is skipped or sent twice between the two.
//
// Commands carry the attach epoch and a command id chosen by the controller:
//
//	{"op":"write","epoch":E,"id":"c1","line":"{...}"}   one stdin line
//	{"op":"eof","epoch":E,"id":"c2"}                    close stdin
//	{"op":"signal","epoch":E,"id":"c3","sig":"interrupt"} interrupt | terminate | kill
//
// The keeper answers each with {"t":"ack","id":...,"seq":S,"dup":bool} once
// it is journaled and written, or {"t":"err","id":...,"code":...} with code
// "fenced" (a newer controller attached), "exited" (the agent is gone),
// "failed" (journaled but not carried out: stdin closed, a write or signal
// failed), "bad_request". A write is acknowledged once the agent's stdin took
// it; stdin is written by one goroutine in journal order, so an agent that
// stops reading blocks only the writes behind it, never signals, attaches or
// output. An id the keeper already saw gets the same outcome again with
// dup=true (an ack or the same error) and nothing is written twice: a controller that lost its
// connection before the ack resends with the same id, or reads the outcome
// from the snapshot of its next attach. Without either, the outcome of that
// write is uncertain (ErrUncertain); never retry it with a new id. The
// keeper keeps every id for its whole life (each is a journal record, so the
// journal quota bounds them): a resend is safe at any time while the keeper
// runs. A command whose context ended before any byte was sent is
// ErrCanceled, not uncertain.
//
// Attach with a cursor past the journal's last seq is refused with
// {"t":"err","code":"cursor","seq":<last>} (CursorError) and fences
// nothing. A controller holds at most AttachOptions.MaxQueue records it has
// not taken; past that it is disconnected (ErrBehind) and re-attaches from
// the last seq it took.
//
// Snapshot.Commands lists only ids carried out; an id that is absent may
// still be queued or may have failed, so the only safe move is to resend it
// with the same id. A pending control request stays in the snapshot until its
// response reached the agent's stdin: before answering one again, look for
// your own "in" record for it in the replay.
//
// Detaching is closing the connection: the agent runs on and output keeps
// going to the journal. A pending control request is answered by writing a
// control_response for its request id; the keeper replays nothing to the
// agent on attach.
//
// An agent whose controller never comes back runs until it ends by itself,
// unless Config.Unattended bounds the time without a controller.
//
// The agent's own process group may not attach (best effort: a child that
// called setsid is not recognised).
//
// When the agent exits the keeper writes exit.json, journals "exit", and
// Run returns an error if either could not be stored. A run with neither
// is in an unknown state: a supervisor must not take it as interrupted and
// replay anything into it. The keeper
// keeps serving attaches for Config.Linger so a controller can read the
// rest; then it ends. The directory stays for the controller to read and
// remove.
package keeper
