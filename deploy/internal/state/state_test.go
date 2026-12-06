package state

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

const (
	a = "12345678-1234-1234-1234-1234567890ab"
	b = "abcdefab-1234-1234-1234-1234567890ab"
)

func open(t *testing.T) *Table {
	t.Helper()
	tb, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestBindTrustOnFirstUse(t *testing.T) {
	tb := open(t)
	if err := tb.Bind(a, "tasks"); err != nil {
		t.Fatal(err)
	}
	if err := tb.Bind(a, "tasks"); err != nil {
		t.Fatal("same pair must succeed again")
	}
	if err := tb.Bind(b, "tasks"); !errors.Is(err, ErrTaken) {
		t.Fatalf("another namespace took the label: %v", err)
	}
	if err := tb.Bind(a, "other"); !errors.Is(err, ErrChanged) {
		t.Fatalf("a namespace changed its label: %v", err)
	}
	if err := tb.Bind(b, "budget"); err != nil {
		t.Fatal(err)
	}
}

func TestNamesNeverReachThePath(t *testing.T) {
	tb := open(t)
	for _, l := range []string{"../x", "a/b", "", "deploy", "A", "a\x00b", ".."} {
		if err := tb.Bind(a, l); !errors.Is(err, ErrName) {
			t.Errorf("label %q: %v", l, err)
		}
	}
	for _, o := range []string{"../../etc/passwd", "x", "", a + "/x", "12345678-1234-1234-1234-1234567890AB"} {
		if err := tb.Bind(o, "tasks"); !errors.Is(err, ErrName) {
			t.Errorf("oid %q: %v", o, err)
		}
		if _, _, err := tb.Load(o); !errors.Is(err, ErrName) {
			t.Errorf("load %q: %v", o, err)
		}
	}
}

func TestRacingFirstClaimsHaveOneWinner(t *testing.T) {
	tb := open(t)
	var wg sync.WaitGroup
	res := make([]error, 20)
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			oid := a
			if i%2 == 1 {
				oid = b
			}
			res[i] = tb.Bind(oid, "tasks")
		}()
	}
	wg.Wait()
	var okA, okB int
	for i, e := range res {
		if e == nil && i%2 == 0 {
			okA++
		}
		if e == nil && i%2 == 1 {
			okB++
		}
	}
	if (okA > 0) == (okB > 0) {
		t.Fatalf("both or neither namespace won: %d %d", okA, okB)
	}
}

func TestRecordRoundTripAndModes(t *testing.T) {
	tb := open(t)
	r := Record{Label: "tasks", Current: "sha256:x", Previous: "sha256:y", Env: map[string]string{"APP_A": "1"}}
	if err := tb.Save(a, r); err != nil {
		t.Fatal(err)
	}
	got, ok, err := tb.Load(a)
	if err != nil || !ok || got.Current != "sha256:x" || got.Env["APP_A"] != "1" {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
	if _, ok, _ := tb.Load(b); ok {
		t.Fatal("absent record reported present")
	}
	st, _ := os.Stat(filepath.Join(tb.dir, "ns"))
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", st.Mode())
	}
	m, err := tb.Labels()
	if err != nil || len(m) != 0 {
		t.Fatalf("%v %v", m, err)
	}
}
