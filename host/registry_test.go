package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegistry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reg")
	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	a := Record{Spec: Spec{ID: "a", WorkDir: "/w", Model: "m", Options: map[string]string{"k": "v"}, Existing: true}, State: StateLive, Created: now, LastActive: now, NextSeq: 41}
	b := Record{Spec: Spec{ID: "b"}, State: StateIdle, Created: now.Add(-time.Hour)}
	for _, rec := range []Record{a, b} {
		if err := r.Save(rec); err != nil {
			t.Fatal(err)
		}
	}
	a.NextSeq = 42
	if err := r.Save(a); err != nil { // replace
		t.Fatal(err)
	}
	// Broken entries are reported, the rest still load.
	_ = os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{not json"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "wrong.json"), []byte(`{"spec":{"id":"other"}}`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, ".tmp-x-1"), []byte("junk"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	_ = os.Mkdir(filepath.Join(dir, "sub.json"), 0o700)
	recs, errs := r.Load()
	if len(recs) != 2 || recs[0].Spec.ID != "b" || recs[1].Spec.ID != "a" || recs[1].NextSeq != 42 || recs[1].Spec.Options["k"] != "v" || !recs[1].Spec.Existing {
		t.Fatalf("records = %+v", recs)
	}
	if len(errs) != 2 || !strings.Contains(errs[0].Error()+errs[1].Error(), "broken.json") || !strings.Contains(errs[0].Error()+errs[1].Error(), `holds session "other"`) {
		t.Fatalf("errors = %v", errs)
	}
	if err := r.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("a"); err != nil {
		t.Fatal("deleting a missing record:", err)
	}
	for _, bad := range []string{"", "../x", "a/b", ".hidden"} {
		if err := r.Save(Record{Spec: Spec{ID: bad}}); err == nil {
			t.Errorf("Save(%q) accepted", bad)
		}
		if err := r.Delete(bad); err == nil {
			t.Errorf("Delete(%q) accepted", bad)
		}
	}
	// A save into a directory that is gone fails and leaves nothing behind.
	_ = os.RemoveAll(dir)
	if err := r.Save(a); err == nil {
		t.Fatal("save into a missing dir")
	}
	if _, errs := r.Load(); len(errs) != 1 {
		t.Fatalf("load of a missing dir: %v", errs)
	}
	if _, err := OpenRegistry(filepath.Join(t.TempDir(), "f", "\x00")); err == nil {
		t.Fatal("OpenRegistry of a bad path")
	}
}
