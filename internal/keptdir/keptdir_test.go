package keptdir

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// base has directories 1 (keeper 11), 2 (none started), 10 (keeper 20) and
// things that are not keeper directories.
func base(t *testing.T) string {
	t.Helper()
	b := t.TempDir()
	for name, pid := range map[string]int{"1": 11, "2": 0, "10": 20, "x": 0} {
		if err := os.Mkdir(filepath.Join(b, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if pid == 0 {
			continue
		}
		info := fmt.Sprintf(`{"version":1,"keeper_pid":%d,"started":"2026-01-02T03:04:05Z"}`, pid)
		if err := os.WriteFile(filepath.Join(b, name, "keeper.json"), []byte(info), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b, "3"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func numbers(t *testing.T, b string) []int {
	t.Helper()
	_, ns, err := List(b)
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

func TestRetireAndNext(t *testing.T) {
	b := base(t)
	if ns := numbers(t, b); !slices.Equal(ns, []int{1, 2, 10}) {
		t.Fatalf("listed %v", ns)
	}
	rest, err := Retire(b, "") // nothing committed: only the empty one goes
	if err != nil || len(rest) != 2 || !slices.Equal(numbers(t, b), []int{1, 10}) {
		t.Fatalf("rest %v %v", rest, err)
	}
	next, err := Next(b, true, ID(filepath.Join(b, "10")))
	if err != nil || filepath.Base(next) != "11" || !slices.Equal(numbers(t, b), []int{10}) {
		t.Fatalf("next %s %v, left %v", next, err, numbers(t, b))
	}
	next, err = Next(b, false, "") // nobody commits: all go
	if err != nil || filepath.Base(next) != "1" || len(numbers(t, b)) != 0 {
		t.Fatalf("next %s %v", next, err)
	}
	if dirs, _, err := List(filepath.Join(b, "missing")); dirs != nil || err != nil {
		t.Fatalf("a missing base: %v %v", dirs, err)
	}
}

func TestGone(t *testing.T) {
	if !Gone(fmt.Errorf("dial: %w", syscall.ECONNREFUSED)) || Gone(syscall.EPERM) {
		t.Fatal("Gone")
	}
}
