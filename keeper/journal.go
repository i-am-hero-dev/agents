package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// File names in the keeper directory.
const (
	fileInfo    = "keeper.json"
	fileJournal = "journal.jsonl"
	fileStderr  = "stderr.log"
	fileEpoch   = "epoch"
	fileSock    = "sock"
	fileExit    = "exit.json"
)

// errQuota: the journal reached Config.MaxJournal.
var errQuota = errors.New("keeper: journal quota reached")

// journal appends Records to journal.jsonl and remembers where each starts,
// so a replay seeks instead of scanning. Not safe for concurrent use: the
// keeper calls it under its own lock.
type journal struct {
	f    *os.File
	offs []int64 // offs[i] = file offset of seq i+1
	size int64
	max  int64 // 0 = no limit
	sync bool
}

func createJournal(dir string, max int64, sync bool) (*journal, error) {
	f, err := os.OpenFile(filepath.Join(dir, fileJournal), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	return &journal{f: f, max: max, sync: sync}, nil
}

// last is the seq of the newest record (0 when empty).
func (j *journal) last() int64 { return int64(len(j.offs)) }

// append numbers r, writes it and returns it with its seq. Past the quota it
// refuses everything but the exit and done records, which always fit.
func (j *journal) append(r Record) (Record, error) {
	r.Seq = j.last() + 1
	b, err := json.Marshal(r)
	if err != nil {
		return r, err
	}
	b = append(b, '\n')
	if j.max > 0 && j.size+int64(len(b)) > j.max && r.Kind != KindExit && r.Kind != KindDone {
		return r, errQuota
	}
	if _, err := j.f.WriteAt(b, j.size); err != nil {
		return r, err
	}
	if j.sync {
		if err := j.f.Sync(); err != nil {
			return r, err
		}
	}
	j.offs = append(j.offs, j.size)
	j.size += int64(len(b))
	return r, nil
}

func (j *journal) close() error { return j.f.Close() }

func decode(r io.Reader) ([]Record, error) {
	var out []Record
	br := bufio.NewReader(r) // no line cap: the keeper journals lines of any size
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var rec Record
			if jerr := json.Unmarshal(line, &rec); jerr != nil {
				return out, fmt.Errorf("keeper: journal line after seq %d: %w", len(out), jerr)
			}
			out = append(out, rec)
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

// ReadJournal reads a keeper directory's journal without a keeper, e.g. to
// close a run whose keeper is gone. A half-written last line (the keeper
// died mid-write) is dropped, not reported.
func ReadJournal(dir string) ([]Record, error) {
	b, err := os.ReadFile(filepath.Join(dir, fileJournal))
	if err != nil {
		return nil, err
	}
	if i := lastNewline(b); i < len(b)-1 {
		b = b[:i+1]
	}
	return decode(bytesReader(b))
}

// ReadExit reads exit.json; os.ErrNotExist while the agent still runs (or
// the keeper died before it could write it).
func ReadExit(dir string) (*Exit, error) {
	b, err := os.ReadFile(filepath.Join(dir, fileExit))
	if err != nil {
		return nil, err
	}
	var e Exit
	if err := json.Unmarshal(b, &e); err != nil {
		return nil, fmt.Errorf("keeper: exit.json: %w", err)
	}
	return &e, nil
}

// ReadInfo reads keeper.json; os.ErrNotExist until the keeper is ready.
func ReadInfo(dir string) (*Info, error) {
	b, err := os.ReadFile(filepath.Join(dir, fileInfo))
	if err != nil {
		return nil, err
	}
	var in Info
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("keeper: keeper.json: %w", err)
	}
	return &in, nil
}

// writeFileAtomic writes b to dir/name through a temp file and a rename.
func writeFileAtomic(dir, name string, b []byte) error {
	tmp, err := os.CreateTemp(dir, name+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

func lastNewline(b []byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == '\n' {
			return i
		}
	}
	return -1
}
