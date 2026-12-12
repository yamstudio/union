// Package audit is the one place that decides what an audit line looks like. Every line of the deploy service's trail carries the
// same keys in the same order (audit=1 event ns job step sha256 outcome, then an optional reason and detail), so one query answers
// "what happened to this namespace" or "how many failures in the last quarter hour". Values that did not pass their pattern are
// replaced by "-" (a caller can never inject a key or a line), and nothing secret is ever passed in: tokens and environment values
// have no field.
package audit

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// Event is the fixed vocabulary of the trail.
type Event string

const (
	AuthRefused Event = "auth-refused"
	RateLimited Event = "rate-limited"
	BadRequest  Event = "bad-request"
	Accepted    Event = "accepted"
	Rollback    Event = "rollback-accepted"
	Step        Event = "step"
	Job         Event = "job"
	Connection  Event = "connection-refused"
	Panic       Event = "panic"
	Reconcile   Event = "reconcile"
	// The signer's trail: a token file was written for a namespace, or taken away because the app is no longer on the list. Neither
	// carries the token, which has no field.
	TokenWritten Event = "token-written"
	TokenRemoved Event = "token-removed"
)

// Outcome says how it went.
type Outcome string

const (
	OK         Outcome = "ok"
	Refused    Outcome = "refused"
	Failed     Outcome = "failed"
	RolledBack Outcome = "rolled-back"
)

// Entry is one audit line. Zero fields are written as "-".
type Entry struct {
	Event   Event
	NS      string // the namespace's object id
	Job     string
	Step    string // for example download, scan, bind, user, database, load, dump, migrate, start, probe, edge, record, prune
	SHA256  string // of the archive the entry is about
	Outcome Outcome
	Reason  string // short fixed word for a refusal
	Detail  string // operator-only error text; truncated
}

var (
	nsRE   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	shaRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	jobRE  = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	wordRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

func only(re *regexp.Regexp, s string) string {
	if re.MatchString(s) {
		return s
	}
	return "-"
}

// Log writes the entry. Failures are logged at warn level, everything else at info; a nil logger is a no-op.
func Log(l *slog.Logger, e Entry) {
	if l == nil {
		return
	}
	attrs := []any{
		"audit", 1,
		"event", only(wordRE, string(e.Event)),
		"ns", only(nsRE, e.NS),
		"job", only(jobRE, e.Job),
		"step", only(wordRE, e.Step),
		"sha256", only(shaRE, e.SHA256),
		"outcome", only(wordRE, string(e.Outcome)),
	}
	if e.Reason != "" {
		attrs = append(attrs, "reason", only(wordRE, e.Reason))
	}
	if e.Detail != "" {
		d := strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, e.Detail)
		if len(d) > 300 {
			d = d[:300]
		}
		attrs = append(attrs, "detail", d)
	}
	level := slog.LevelInfo
	if e.Outcome == Failed || e.Outcome == Refused {
		level = slog.LevelWarn
	}
	l.Log(context.Background(), level, string(e.Event), attrs...)
}

// CountFailures counts the audit lines in a journal extract (`journalctl -o cat`) whose outcome is failed or refused. The format it
// reads is the one Log writes, kept in this package so the two cannot drift apart.
func CountFailures(r io.Reader) int {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	n := 0
	for sc.Scan() {
		ln := sc.Text()
		i := strings.Index(ln, "audit=1 event=")
		if i < 0 || (i > 0 && ln[i-1] != ' ') {
			continue
		}
		head := ln[i:]
		// The free-text detail comes last; whatever it says (even a forged key) is not read.
		if j := strings.Index(head, " detail="); j >= 0 {
			head = head[:j]
		}
		if strings.Contains(head, " outcome=failed") || strings.Contains(head, " outcome=refused") {
			n++
		}
	}
	return n
}
