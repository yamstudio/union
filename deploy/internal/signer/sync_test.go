package signer

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type rig struct {
	t    *testing.T
	root string
	log  *bytes.Buffer
	now  time.Time
	s    *Syncer
}

func newRig(t *testing.T, labels ...string) *rig {
	t.Helper()
	r := &rig{t: t, root: t.TempDir(), log: &bytes.Buffer{}, now: testNow}
	for _, l := range labels {
		r.dir(l)
	}
	r.s = &Syncer{
		Root: r.root, Signer: NewRSASigner(testKey(t)), Issuer: testIssuer, Lifetime: time.Hour, Refresh: 20 * time.Minute,
		Now: func() time.Time { return r.now }, Log: slog.New(slog.NewTextHandler(r.log, nil)),
	}
	return r
}

// dir makes an app's token directory the way the helper does: owned by the signer, closed to others.
func (r *rig) dir(label string) string {
	r.t.Helper()
	p := filepath.Join(r.root, label)
	if err := os.Mkdir(p, 0o750); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) token(label string) string {
	b, err := os.ReadFile(filepath.Join(r.root, label, TokenFile))
	if err != nil {
		return ""
	}
	return string(b)
}

func (r *rig) subject(label string) string {
	r.t.Helper()
	tok := r.token(label)
	if tok == "" {
		r.t.Fatalf("%s has no token", label)
	}
	parsed, err := verify(r.t, tok, &testKey(r.t).PublicKey, r.now)
	if err != nil {
		r.t.Fatalf("%s: %v", label, err)
	}
	sub, _ := parsed.Claims.(jwt.MapClaims).GetSubject()
	return sub
}

func TestSyncWritesEachListedAppItsOwnVerifiableToken(t *testing.T) {
	r := newRig(t, "alpha", "beta", "unlisted")
	if err := r.s.Sync([]App{{"alpha", testOID}, {"beta", testOID2}}); err != nil {
		t.Fatal(err)
	}
	if got := r.subject("alpha"); got != "union:"+testOID {
		t.Errorf("alpha: %s", got)
	}
	if got := r.subject("beta"); got != "union:"+testOID2 {
		t.Errorf("beta: %s", got)
	}
	if r.token("unlisted") != "" {
		t.Error("an app that is not listed got a token")
	}
	fi, err := os.Stat(filepath.Join(r.root, "alpha", TokenFile))
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v %v", fi.Mode().Perm(), err)
	}
	// Nothing but the token is left in the directory.
	if got := mustReadDir(t, filepath.Join(r.root, "alpha")); len(got) != 1 || got[0] != TokenFile {
		t.Errorf("directory holds %v", got)
	}
}

func TestATokenIsReplacedAfterTheRefreshIntervalNotBefore(t *testing.T) {
	r := newRig(t, "alpha")
	apps := []App{{"alpha", testOID}}
	if err := r.s.Sync(apps); err != nil {
		t.Fatal(err)
	}
	first := r.token("alpha")
	r.now = r.now.Add(19 * time.Minute)
	if err := r.s.Sync(apps); err != nil || r.token("alpha") != first {
		t.Fatalf("rewritten too early: %v", err)
	}
	r.now = r.now.Add(2 * time.Minute)
	if err := r.s.Sync(apps); err != nil || r.token("alpha") == first {
		t.Fatalf("not refreshed after 21 minutes: %v", err)
	}
	// It is valid for the whole time it can be in use: written at 21 minutes, still good at 80.
	if _, err := verify(t, r.token("alpha"), &testKey(t).PublicKey, r.now.Add(59*time.Minute)); err != nil {
		t.Error(err)
	}
}

func TestATokenIsWrittenAgainWhenItsInputsChangeOrTheFileIsGone(t *testing.T) {
	r := newRig(t, "alpha")
	if err := r.s.Sync([]App{{"alpha", testOID}}); err != nil {
		t.Fatal(err)
	}
	first := r.token("alpha")
	// The same app under another deploying identity gets a token for that one at once.
	if err := r.s.Sync([]App{{"alpha", testOID2}}); err != nil {
		t.Fatal(err)
	}
	if got := r.subject("alpha"); got != "union:"+testOID2 || r.token("alpha") == first {
		t.Errorf("subject %s", got)
	}
	// A new signing key re-signs at the next pass.
	before := r.token("alpha")
	r.s.Signer = NewRSASigner(testKeyOther(t))
	if err := r.s.Sync([]App{{"alpha", testOID2}}); err != nil || r.token("alpha") == before {
		t.Fatalf("not re-signed with the new key: %v", err)
	}
	// A file that disappears (a reboot clears the directory) comes back without waiting.
	if err := os.Remove(filepath.Join(r.root, "alpha", TokenFile)); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Sync([]App{{"alpha", testOID2}}); err != nil || r.token("alpha") == "" {
		t.Fatalf("not written again: %v", err)
	}
}

func TestAnAppLeavingTheListLosesItsTokenAndOthersKeepTheirs(t *testing.T) {
	r := newRig(t, "alpha", "beta")
	both := []App{{"alpha", testOID}, {"beta", testOID2}}
	if err := r.s.Sync(both); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Sync(both[1:]); err != nil {
		t.Fatal(err)
	}
	if r.token("alpha") != "" {
		t.Error("alpha still has a token")
	}
	if r.token("beta") == "" {
		t.Error("beta lost its token")
	}
	if _, err := os.Stat(filepath.Join(r.root, "alpha")); err != nil {
		t.Error("the directory was removed; it belongs to the helper")
	}
	if !strings.Contains(r.log.String(), "token-removed") {
		t.Error("the removal was not audited")
	}
	// Back on the list, it gets a token again.
	if err := r.s.Sync(both); err != nil || r.token("alpha") == "" {
		t.Fatalf("not restored: %v", err)
	}
}

func TestOneAppsProblemDoesNotStopTheOthers(t *testing.T) {
	r := newRig(t, "beta")
	err := r.s.Sync([]App{{"alpha", testOID}, {"beta", testOID2}}) // alpha has no directory yet
	if err == nil || !strings.Contains(err.Error(), "alpha") {
		t.Fatalf("the missing directory was not reported: %v", err)
	}
	if r.token("beta") == "" {
		t.Error("beta got no token because alpha has none")
	}
}

func TestADirectoryThatIsNotTheHelpersIsRefused(t *testing.T) {
	r := newRig(t, "open")
	if err := os.Chmod(filepath.Join(r.root, "open"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(r.root, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.root, "plain"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := r.s.Sync([]App{{"open", testOID}, {"linked", testOID2}, {"plain", "33333333-3333-4333-8333-333333333333"}})
	if err == nil {
		t.Fatal("no error")
	}
	for _, l := range []string{"open", "plain"} {
		if r.token(l) != "" {
			t.Errorf("%s got a token", l)
		}
	}
	if es := mustReadDir(t, other); len(es) != 0 {
		t.Errorf("wrote through a link: %v", es)
	}
}

func TestAStandingProblemIsLoggedOnceNotAtEveryPass(t *testing.T) {
	r := newRig(t)
	apps := []App{{"alpha", testOID}}
	for range 5 {
		_ = r.s.Sync(apps)
	}
	if n := strings.Count(r.log.String(), "outcome=failed"); n != 1 {
		t.Fatalf("%d failure lines for one standing problem:\n%s", n, r.log)
	}
	r.dir("alpha")
	if err := r.s.Sync(apps); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.root, "alpha")); err == nil {
		t.Fatal("removed a non-empty directory")
	}
}

func TestNoTokenOrKeyReachesTheLog(t *testing.T) {
	r := newRig(t, "alpha")
	if err := r.s.Sync([]App{{"alpha", testOID}}); err != nil {
		t.Fatal(err)
	}
	tok := r.token("alpha")
	for _, secret := range []string{tok, strings.Split(tok, ".")[1], strings.Split(tok, ".")[2], "PRIVATE"} {
		if strings.Contains(r.log.String(), secret) {
			t.Fatalf("the log holds %.20q...", secret)
		}
	}
	if !strings.Contains(r.log.String(), "token-written") || !strings.Contains(r.log.String(), testOID) {
		t.Errorf("the write was not audited by namespace:\n%s", r.log)
	}
}

func TestAListThatCannotBeTrustedWritesNothingNew(t *testing.T) {
	r := newRig(t, "alpha")
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	read := func() ([]App, error) {
		calls++
		cancel() // one pass is enough
		return nil, errors.New("app list has the wrong owner")
	}
	r.s.Run(ctx, read, time.Hour)
	if calls != 1 || r.token("alpha") != "" {
		t.Fatalf("calls %d, token %q", calls, r.token("alpha"))
	}
	if !strings.Contains(r.log.String(), "app list refused") {
		t.Errorf("the refusal was not logged:\n%s", r.log)
	}
}

func TestRunWritesTheFirstTokenOfANewAppWithinOnePoll(t *testing.T) {
	r := newRig(t, "alpha")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	apps := make(chan []App, 1)
	apps <- nil
	read := func() ([]App, error) {
		select {
		case a := <-apps:
			return a, nil
		default:
			return []App{{"alpha", testOID}}, nil
		}
	}
	done := make(chan struct{})
	go func() { r.s.Run(ctx, read, 20*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for r.token("alpha") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if r.token("alpha") == "" {
		t.Fatal("no token after several polls")
	}
}

var _ = rsa.PublicKey{}
