package ratelimit

import (
	"strconv"
	"testing"
	"time"
)

func TestBurstRefillAndIsolation(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &Limiter{Rate: 1, Burst: 2, MaxKeys: 10, Now: func() time.Time { return now }}
	if !l.Allow("a") || !l.Allow("a") || l.Allow("a") {
		t.Fatal("burst of 2 expected")
	}
	if !l.Allow("b") {
		t.Fatal("keys must not share tokens")
	}
	now = now.Add(1500 * time.Millisecond)
	if !l.Allow("a") || l.Allow("a") {
		t.Fatal("one token should have refilled")
	}
}

func TestKeyTableIsBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &Limiter{Rate: 0.001, Burst: 1, MaxKeys: 5, Now: func() time.Time { return now }}
	for i := 0; i < 5; i++ {
		l.Allow(strconv.Itoa(i)) // each spends its only token, so none has refilled
	}
	if l.Allow("new") {
		t.Fatal("a full table of active keys must refuse new keys, not grow")
	}
	now = now.Add(24 * time.Hour)
	if !l.Allow("new") {
		t.Fatal("refilled buckets should be evicted to make room")
	}
	if len(l.m) > 5 {
		t.Fatalf("table grew to %d", len(l.m))
	}
}
