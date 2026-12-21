// Command session-host serves many Claude sessions over HTTP, with each
// session's events as Server-Sent Events: a small server to try the host
// package from curl. Not a product: one bearer secret, no users.
//
//	SESSION_HOST_SECRET=s3cret go run ./examples/session-host -state /tmp/sh
//
// Every request needs "Authorization: Bearer $SESSION_HOST_SECRET".
//
//	GET    /sessions                          list (state, spend, last seq)
//	POST   /sessions                          {"workdir","model","permission_mode","id"} → the session
//	DELETE /sessions/{id}                     close and forget
//	POST   /sessions/{id}/messages            {"text"} or {"parts":[...]} (agent.Part)
//	GET    /sessions/{id}/events?after=N      SSE: replay after seq N, then live
//	                                          (or the Last-Event-ID header; 409 when N is older than the log)
//	GET    /sessions/{id}/approvals           approvals waiting for an answer
//	POST   /sessions/{id}/approvals/{aid}     {"allow":true} or {"allow":false,"message":"why"}
//	POST   /sessions/{id}/interrupt|stop|release|reacquire|compact
//	POST   /sessions/{id}/model               {"model":"sonnet"}
//	POST   /sessions/{id}/mode                {"mode":"acceptEdits"}
//	GET    /sessions/{id}/tasks               background tasks (sub-agents) running now
//	POST   /sessions/{id}/tasks/{tid}/stop    stop one of them
//
// Sessions live in -state: stop the server and start it again, and List
// shows them; the next message resumes each with its memory. Tool calls wait
// for an answer on /approvals, for as long as it takes.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/providers/claude/claudehost"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8095", "listen address")
	state := flag.String("state", "session-host-state", "directory for the session registry")
	model := flag.String("model", "haiku", "default model of new sessions")
	maxLive := flag.Int("max-live", 4, "claude processes running at once")
	idle := flag.Duration("idle", 10*time.Minute, "stop a claude process after this long without a turn")
	flag.Parse()
	secret := os.Getenv("SESSION_HOST_SECRET")
	if secret == "" {
		log.Fatal("set SESSION_HOST_SECRET")
	}

	reg, err := host.OpenRegistry(filepath.Join(*state, "registry"))
	if err != nil {
		log.Fatal(err)
	}
	h, err := host.New(host.Config{
		Registry:  reg,
		MaxLive:   *maxLive,
		IdleAfter: *idle,
		Open: func(spec host.Spec) (agent.Session, error) {
			return claudehost.Open(claudehost.Config{SessionConfig: client.SessionConfig{
				ID: spec.ID, Existing: spec.Existing, Goal: spec.Goal,
				Config: client.Config{Model: spec.Model, PermissionMode: spec.PermissionMode, WorkDir: spec.WorkDir},
			}})
		},
		OnSaveError: func(id string, err error) { log.Printf("save %s: %v", id, err) },
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, err := range h.LoadErrors() {
		log.Printf("registry: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Requests run under ctx, so a signal ends the SSE streams at once
	// (srv.Shutdown alone would wait for them).
	srv := &http.Server{Addr: *addr, Handler: newServer(h, secret, *model), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		if err := h.Shutdown(sctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		log.Printf("stopped; sessions kept in %s", *state)
	}()
	log.Printf("session-host on http://%s, %d sessions in %s", *addr, len(h.List()), *state)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}

type server struct {
	h      *host.Host
	secret []byte
	model  string
}

func newServer(h *host.Host, secret, model string) http.Handler {
	s := &server{h: h, secret: []byte(secret), model: model}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions", s.list)
	mux.HandleFunc("POST /sessions", s.create)
	mux.HandleFunc("DELETE /sessions/{id}", s.remove)
	mux.HandleFunc("POST /sessions/{id}/messages", s.send)
	mux.HandleFunc("GET /sessions/{id}/events", s.events)
	mux.HandleFunc("GET /sessions/{id}/approvals", s.pending)
	mux.HandleFunc("POST /sessions/{id}/approvals/{aid}", s.approve)
	mux.HandleFunc("POST /sessions/{id}/model", s.setModel)
	mux.HandleFunc("POST /sessions/{id}/mode", s.setMode)
	mux.HandleFunc("GET /sessions/{id}/tasks", s.tasks)
	mux.HandleFunc("POST /sessions/{id}/tasks/{tid}/stop", s.stopTask)
	mux.HandleFunc("POST /sessions/{id}/{action}", s.action)
	return s.auth(mux)
}

func (s *server) auth(next http.Handler) http.Handler {
	want := append([]byte("Bearer "), s.secret...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) list(w http.ResponseWriter, _ *http.Request) { reply(w, s.h.List(), nil) }

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID             string `json:"id"`
		WorkDir        string `json:"workdir"`
		Model          string `json:"model"`
		PermissionMode string `json:"permission_mode"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.ID == "" {
		in.ID = client.NewSessionID()
	}
	if in.Model == "" {
		in.Model = s.model
	}
	sess, err := s.h.Create(host.Spec{ID: in.ID, WorkDir: in.WorkDir, Model: in.Model, PermissionMode: in.PermissionMode})
	if err != nil {
		reply(w, nil, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": sess.ID()})
}

func (s *server) remove(w http.ResponseWriter, r *http.Request) {
	reply(w, nil, s.h.Remove(r.PathValue("id")))
}

func (s *server) send(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text  string       `json:"text"`
		Parts []agent.Part `json:"parts"`
	}
	if !decode(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if len(in.Parts) > 0 && in.Text != "" {
		http.Error(w, "send text or parts, not both", http.StatusBadRequest)
		return
	}
	if len(in.Parts) > 0 {
		reply(w, nil, s.h.SendParts(r.Context(), id, in.Parts))
		return
	}
	reply(w, nil, s.h.Send(r.Context(), id, in.Text))
}

// events streams a session's events as SSE: "id: <seq>", "event: <kind>",
// "data: <agent.Event JSON>". A client that reconnects with Last-Event-ID
// (browsers do) or ?after= gets exactly what it missed, then live events.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	sess, err := s.h.Get(r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	after := sess.Log().Last() // default: only what happens from now
	// Last-Event-ID last: a browser reconnects to the same URL (with its
	// ?after=) and sends the newest id it got, which must win.
	for _, v := range []string{r.URL.Query().Get("after"), r.Header.Get("Last-Event-ID")} {
		if v == "" {
			continue
		}
		if after, err = strconv.ParseInt(v, 10, 64); err != nil {
			http.Error(w, "after: not a number", http.StatusBadRequest)
			return
		}
	}
	ch, err := sess.Events(r.Context(), after)
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	flush()
	beat := time.NewTicker(15 * time.Second)
	defer beat.Stop()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				// Closed log, or this reader fell behind: reconnecting from
				// the last id gets the rest (or a 409 gap).
				return
			}
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Kind, b)
			flush()
		case <-beat.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			flush()
		case <-r.Context().Done():
			return
		}
	}
}

func (s *server) pending(w http.ResponseWriter, r *http.Request) {
	sess, err := s.h.Get(r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	reply(w, sess.Pending(), nil)
}

func (s *server) approve(w http.ResponseWriter, r *http.Request) {
	var d agent.Decision
	if !decode(w, r, &d) {
		return
	}
	sess, err := s.h.Get(r.PathValue("id"))
	if err == nil {
		err = sess.Approve(r.Context(), r.PathValue("aid"), d)
	}
	reply(w, nil, err)
}

func (s *server) tasks(w http.ResponseWriter, r *http.Request) {
	sess, err := s.h.Get(r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	tasks := sess.Tasks()
	if tasks == nil {
		tasks = []agent.Task{}
	}
	reply(w, tasks, nil)
}

func (s *server) stopTask(w http.ResponseWriter, r *http.Request) {
	reply(w, nil, s.h.StopTask(r.Context(), r.PathValue("id"), r.PathValue("tid")))
}

func (s *server) setModel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model string `json:"model"`
	}
	if decode(w, r, &in) {
		reply(w, nil, s.h.SetModel(r.Context(), r.PathValue("id"), in.Model))
	}
}

func (s *server) setMode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	if decode(w, r, &in) {
		reply(w, nil, s.h.SetPermissionMode(r.Context(), r.PathValue("id"), in.Mode))
	}
}

func (s *server) action(w http.ResponseWriter, r *http.Request) {
	id, ctx := r.PathValue("id"), r.Context()
	switch r.PathValue("action") {
	case "reacquire":
		reply(w, nil, s.h.Reacquire(ctx, id))
		return
	case "compact":
		reply(w, nil, s.h.Compact(ctx, id))
		return
	}
	sess, err := s.h.Get(id)
	if err != nil {
		reply(w, nil, err)
		return
	}
	switch r.PathValue("action") {
	case "interrupt":
		err = s.h.Interrupt(ctx, id)
	case "stop":
		err = sess.Stop(ctx)
	case "release":
		err = sess.Release(ctx)
	default:
		http.NotFound(w, r)
		return
	}
	reply(w, nil, err)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 40<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	// One JSON value and nothing after it, or nothing is done.
	if _, err := dec.Token(); err != io.EOF {
		http.Error(w, "bad JSON: data after the object", http.StatusBadRequest)
		return false
	}
	return true
}

// reply writes v as JSON, or err with the status that fits it.
func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, host.ErrNotFound), errors.Is(err, agent.ErrUnknownApproval):
			code = http.StatusNotFound
		case errors.Is(err, host.ErrExists), errors.Is(err, agent.ErrHeld), errors.Is(err, agent.ErrGap):
			code = http.StatusConflict
		case errors.Is(err, agent.ErrInvalidInput):
			code = http.StatusBadRequest
		case errors.Is(err, host.ErrSpendCap):
			code = http.StatusPaymentRequired
		case errors.Is(err, host.ErrTooManyLive), errors.Is(err, host.ErrShutdown):
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	if v == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
