package ratelimit

import (
	"testing"
	"time"
)

func TestAllowBurstThenDeny(t *testing.T) {
	start := time.Unix(0, 0)
	now := start
	l := New(60, 3, func() time.Time { return now }) // 1/sec refill

	for i := 0; i < 3; i++ {
		if !l.Allow("ip-1") {
			t.Fatalf("request %d within burst must pass", i+1)
		}
	}
	if l.Allow("ip-1") {
		t.Fatal("burst exceeded: must deny")
	}

	// One second later: exactly one token refilled.
	now = start.Add(time.Second)
	if !l.Allow("ip-1") {
		t.Fatal("refilled token must allow one request")
	}
	if l.Allow("ip-1") {
		t.Fatal("still over burst after refill")
	}

	// Other keys are independent.
	if !l.Allow("ip-2") {
		t.Fatal("a fresh key must have its own full bucket")
	}
}

func TestRefillAccrues(t *testing.T) {
	now := time.Unix(0, 0)
	l := New(60, 2, func() time.Time { return now }) // 1/sec
	// Drain.
	l.Allow("k")
	l.Allow("k")
	if l.Allow("k") {
		t.Fatal("bucket must be empty")
	}
	// 2.5 seconds → 2.5 tokens accrued, capped at burst 2 → two allowed.
	now = now.Add(2500 * time.Millisecond)
	first := l.Allow("k")
	second := l.Allow("k")
	if !first || !second {
		t.Fatalf("accrued tokens must allow two requests (got %v, %v)", first, second)
	}
	if l.Allow("k") {
		t.Fatal("no third request after accrual cap")
	}
}

func TestPrune(t *testing.T) {
	now := time.Unix(0, 0)
	l := New(60, 1, func() time.Time { return now })
	l.Allow("old")
	now = now.Add(2 * time.Hour)
	l.Allow("new")
	if got := l.Prune(time.Hour); got != 1 {
		t.Fatalf("prune removed %d, want 1 (only the idle bucket)", got)
	}
	if l.Len() != 1 {
		t.Fatalf("len %d, want 1", l.Len())
	}
}

func TestDisabledIsNotCreated(t *testing.T) {
	// A disabled limiter is simply not wired by the caller; New with
	// burst 0 would deny everything, so guard the construction.
	l := New(0, 0, nil)
	if l.Allow("k") {
		t.Fatal("zero-config limiter must not allow")
	}
}
