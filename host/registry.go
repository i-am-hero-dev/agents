package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// Record is what the registry keeps per session.
type Record struct {
	Spec       Spec      `json:"spec"`
	State      State     `json:"state"` // as last seen; after a restart every agent is stopped
	Created    time.Time `json:"created"`
	LastActive time.Time `json:"last_active"`
	// NextSeq is the seq the session's next event gets, so a UI's cursor
	// from before a restart is never matched by a new event.
	NextSeq int64 `json:"next_seq"`
	// Pending are the approvals that waited for an answer when the record
	// was written. A host that starts from this record closes them with a
	// reason: the agent that asked is gone, and its tool did not run.
	Pending []Approval `json:"pending,omitempty"`
	// SpentUSD is what the session's turns cost so far, over every process.
	SpentUSD float64 `json:"spent_usd,omitempty"`
	// Kept: the agent outlives the host (Capabilities.Keep). The next host
	// takes it over and leaves Pending open instead of cancelling them.
	Kept bool `json:"kept,omitempty"`
	// Recovery is the current turn's state, saved before the host resumes
	// a lost turn (see Retry), so its decisions survive a restart.
	Recovery *agent.Recovery `json:"recovery,omitempty"`
}

// Registry keeps one JSON file per session in a directory, written
// atomically (temp file + rename), so a host restart finds its sessions.
type Registry struct {
	dir string
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// OpenRegistry uses dir (created 0700 if missing).
func OpenRegistry(dir string) (*Registry, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Registry{dir: dir}, nil
}

func (r *Registry) path(id string) (string, error) {
	if !safeID.MatchString(id) {
		return "", fmt.Errorf("host: session id %q cannot name a registry file", id)
	}
	return filepath.Join(r.dir, id+".json"), nil
}

// Save writes rec, replacing the previous record of the session at once.
func (r *Registry) Save(rec Record) error {
	p, err := r.path(rec.Spec.ID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return r.writeFile(p, append(b, '\n'))
}

// writeFile replaces p with b at once (temp file, sync, rename).
func (r *Registry) writeFile(p string, b []byte) error {
	f, err := os.CreateTemp(r.dir, ".tmp-"+filepath.Base(p)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Delete removes a session's record and its seq reservation; a missing one
// is not an error.
func (r *Registry) Delete(id string) error {
	p, err := r.path(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return r.ClearSeq(id)
}

// seqPath is the file that holds a session's reserved seq bound.
func (r *Registry) seqPath(id string) (string, error) {
	p, err := r.path(id)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(p, ".json") + ".seq", nil
}

// ReserveSeq records that the session's events up to next-1 may have been
// handed out (EventLog.Reserve): Load then resumes the session at next or
// later. Written atomically like a record.
func (r *Registry) ReserveSeq(id string, next int64) error {
	p, err := r.seqPath(id)
	if err != nil {
		return err
	}
	return r.writeFile(p, []byte(strconv.FormatInt(next, 10)+"\n"))
}

// ClearSeq drops the reservation, so Load resumes at the record's NextSeq
// (after a clean stop, when that is exact). A missing one is not an error.
func (r *Registry) ClearSeq(id string) error {
	p, err := r.seqPath(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Load reads every record, oldest first. A file that cannot be read or
// parsed is reported in the errors and skipped; it never stops the others.
func (r *Registry) Load() ([]Record, []error) {
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, []error{err}
	}
	var recs []Record
	var errs []error
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.dir, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var rec Record
		if err := json.Unmarshal(b, &rec); err != nil {
			errs = append(errs, fmt.Errorf("host: registry %s: %w", name, err))
			continue
		}
		if rec.Spec.ID+".json" != name {
			errs = append(errs, fmt.Errorf("host: registry %s holds session %q", name, rec.Spec.ID))
			continue
		}
		if sp, err := r.seqPath(rec.Spec.ID); err == nil {
			if b, err := os.ReadFile(sp); err == nil {
				if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n > rec.NextSeq {
					rec.NextSeq = n // events past the record were handed out
				}
			}
		}
		recs = append(recs, rec)
	}
	slices.SortFunc(recs, func(a, b Record) int { return a.Created.Compare(b.Created) })
	return recs, errs
}
