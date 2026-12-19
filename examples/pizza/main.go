// Command pizza is a pizza-ordering agent on top of Claude Code. The outside
// world (menu, delivery, payment) is simulated by in-memory mocks exposed to
// the model as in-process Go tools:
//
//	order ──▶ confirm ──yes──▶ place ──▶ end
//	  ▲          └──change──┘
//
// The model can read the menu, quote delivery and propose a priced draft; it
// cannot place or pay. Placing is a plain Go step that runs only after a human
// confirmed the exact draft the mock stored.
//
// The model is reached through whatever ANTHROPIC_* variables are set; the
// .env in the working directory (else the repo root's; override with -env) is
// loaded, allowlisted keys only (it is gitignored):
//
//	ANTHROPIC_BASE_URL=https://llm-proxy.example
//	ANTHROPIC_API_KEY=...
//	PIZZA_MODEL=claude-haiku-5-5
//
// Every agent run is shown live and recorded; play a run back with
//
//	go run ./examples/pizza -replay <runs dir> [-speed 4]
//
// Usage:
//
//	go run ./examples/pizza -order "two large pepperoni to Khreshchatyk 22, Kyiv"
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/i-am-hero-dev/agents/flow/graph"
)

func main() {
	order := flag.String("order", "", "what you want (asked interactively if empty)")
	out := flag.String("out", "", "runs dir (default: a new temp dir)")
	replay := flag.String("replay", "", "play back a runs dir instead of ordering")
	speed := flag.Float64("speed", 1, "replay speed multiplier (0 = no pauses)")
	outOfStock := flag.String("out-of-stock", "", "comma-separated menu ids to mark unavailable")
	envFile := flag.String("env", "", "env file to load (default: .env in cwd, else the repo root)")
	store := flag.String("store", "", "make the run durable: commit every node to this checkpoint dir (and keep the mock shop's state there)")
	recoverID := flag.String("recover", "", "continue the run with this id (or \"last\") from -store after a crash; see `go run ./cmd/cag runs <store>`")
	flag.Parse()

	if *replay != "" {
		if err := Replay(os.Stdout, *replay, *speed); err != nil {
			log.Fatal(err)
		}
		return
	}

	if path, err := LoadDotEnv(*envFile); err != nil {
		log.Fatal(err)
	} else if path != "" {
		fmt.Printf("env: %s\n", path)
	}
	model := os.Getenv("PIZZA_MODEL")
	if model == "" {
		model = "haiku"
	}

	in := bufio.NewReader(os.Stdin)
	ask := func(prompt string) string {
		fmt.Print(prompt)
		s, _ := in.ReadString('\n')
		return strings.TrimSpace(s)
	}
	if *recoverID != "" && *store == "" {
		log.Fatal("-recover needs -store")
	}
	if *order == "" && *recoverID == "" {
		*order = ask("What would you like? > ")
	}

	dir := *out
	if dir == "" {
		var err error
		if dir, err = os.MkdirTemp("", "pizza-"); err != nil {
			log.Fatal(err)
		}
	}
	runs := filepath.Join(dir, "runs")

	pr := NewPrinter(os.Stdout)
	opts := Options{Model: model, RunsDir: runs, Progress: pr.Progress()}
	var cps graph.CheckpointStore
	if *store != "" {
		var err error
		if cps, err = graph.FileStore(*store); err != nil {
			log.Fatal(err)
		}
		opts.Store, opts.ShopFile = cps, filepath.Join(*store, "shop.json")
		fmt.Printf("durable: %s   (after a crash: -store %s -recover last)\n", *store, *store)
	}
	a, err := Build(opts)
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()
	for _, id := range strings.Split(*outOfStock, ",") {
		if id = strings.TrimSpace(id); id != "" {
			a.Shop.SetOutOfStock(id)
		}
	}
	j, err := OpenJournal(runs)
	if err != nil {
		log.Fatal(err)
	}
	defer j.Close()

	ctx := context.Background()
	if *recoverID == "" {
		j.Note(pr, "customer: %s  (model %s)", *order, model)
	}
	init := State{Request: *order, CartID: newCartID()}
	var (
		st   State
		rep  *graph.Report
		cost float64
		path []string
	)
	if *recoverID != "" {
		id := *recoverID
		if id == "last" {
			if id, err = lastRun(ctx, cps); err != nil {
				log.Fatal(err)
			}
		}
		j.Note(pr, "recovering run %s", id)
		st, rep, err = a.Graph.Recover(ctx, id)
		if rep != nil {
			cost, path = rep.TotalCostUSD, rep.Path
		}
		st, rep, err = answerPauses(ctx, a, pr, j, ask, st, rep, err)
		if rep != nil {
			cost, path = rep.TotalCostUSD, rep.Path
		}
	} else {
		st, rep, err = a.Graph.Run(ctx, init)
		if rep != nil {
			cost, path = rep.TotalCostUSD, rep.Path
		}
		// Resume returns a cumulative report, so the last one is the total.
		st, rep, err = answerPauses(ctx, a, pr, j, ask, st, rep, err)
		if rep != nil {
			cost, path = rep.TotalCostUSD, rep.Path
		}
	}
	if err != nil {
		if *store != "" {
			fmt.Printf("durable run not finished: continue with  go run ./examples/pizza -store %s -recover last\n", *store)
		}
		log.Fatalf("pizza failed: %v", err)
	}

	switch {
	case st.OrderID != "":
		j.Note(pr, "order %s: %s", st.OrderID, st.Status)
	case st.Cancelled:
		j.Note(pr, "cancelled")
	default:
		j.Note(pr, "gave up after %d rounds", st.Rounds)
	}
	fmt.Printf("\npath: %s   total $%.4f\n", strings.Join(path, " → "), cost)
	fmt.Printf("replay: go run ./examples/pizza -replay %s -speed 4\n", runs)
	fmt.Printf("trace:  go run ./cmd/cag trace %s --open\n", runs)
}

// answerPauses asks the human each question the run pauses on and resumes it,
// until the run finishes or fails.
func answerPauses(ctx context.Context, a *Agent, pr *Printer, j *Journal, ask func(string) string,
	st State, rep *graph.Report, err error) (State, *graph.Report, error) {
	for {
		var intr *graph.Interrupted[State]
		if !errors.As(err, &intr) {
			return st, rep, err
		}
		j.Note(pr, "⏸ %s", intr.Question)
		answer := ask("> ")
		j.Note(pr, "customer: %s", answer)
		st, rep, err = a.Graph.Resume(ctx, intr.Checkpoint, answer)
	}
}

// lastRun is the most recently updated run of the store that has not finished.
func lastRun(ctx context.Context, store graph.CheckpointStore) (string, error) {
	runs, err := store.List(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.Status != graph.StatusDone {
			return r.RunID, nil
		}
	}
	return "", errors.New("no unfinished run in the store")
}

func newCartID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "cart-" + hex.EncodeToString(b[:])
}
