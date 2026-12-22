// Package keptdir manages the keeper directories of one session: under a base
// directory, one numbered directory per agent process, oldest first.
package keptdir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"

	"github.com/i-am-hero-dev/agents/keeper"
)

// ID names the keeper serving dir: its pid and start time. Journal seqs are
// the keeper's own, so (ID, seq) names a line for good; a new keeper in the
// same directory starts its seqs over under a new ID. Empty when dir holds no
// keeper.json.
func ID(dir string) string {
	in, err := keeper.ReadInfo(dir)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", in.KeeperPID, in.Started.UnixNano())
}

// Gone: nothing serves the keeper directory any more (the socket is gone or
// refuses), or its keeper refuses for good (a broken journal; it ended its
// agent).
func Gone(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) || errors.Is(err, keeper.ErrBroken)
}

// List lists the numbered keeper directories under base, oldest first.
func List(base string) ([]string, []int, error) {
	ents, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var ns []int
	for _, e := range ents {
		if n, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() && n > 0 {
			ns = append(ns, n)
		}
	}
	sort.Ints(ns)
	dirs := make([]string, len(ns))
	for i, n := range ns {
		dirs[i] = filepath.Join(base, strconv.Itoa(n))
	}
	return dirs, ns, nil
}

// Retire deletes the journals the consumer is done with: every directory older
// than the one of keeper committed (events go in order, so it handled them
// all), and directories where no keeper ever started. It returns the rest,
// oldest first. An empty committed retires no journal.
func Retire(base, committed string) ([]string, error) {
	dirs, _, err := List(base)
	if err != nil {
		return nil, err
	}
	from := 0
	if committed != "" {
		for i, d := range dirs {
			if ID(d) == committed {
				from = i
			}
		}
	}
	var rest []string
	for i, d := range dirs {
		if i < from || ID(d) == "" && i < len(dirs)-1 {
			if err := os.RemoveAll(d); err != nil {
				return nil, err
			}
			continue
		}
		rest = append(rest, d)
	}
	return rest, nil
}

// Next retires what it can and names the directory for a new keeper: one past
// the newest. With commits false nobody commits, and every journal goes: the
// caller delivered them.
func Next(base string, commits bool, committed string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	if !commits {
		dirs, _, err := List(base)
		if err != nil {
			return "", err
		}
		for _, d := range dirs {
			if err := os.RemoveAll(d); err != nil {
				return "", err
			}
		}
	} else if _, err := Retire(base, committed); err != nil {
		return "", err
	}
	_, ns, err := List(base)
	if err != nil {
		return "", err
	}
	next := 1
	if len(ns) > 0 {
		next = ns[len(ns)-1] + 1
	}
	return filepath.Join(base, strconv.Itoa(next)), nil
}
