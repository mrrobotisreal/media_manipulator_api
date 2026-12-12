package assistant

import (
	"context"
	"testing"
	"time"
)

// MM237: a copilot turn the API cut off while shutting down, before anything
// reached the user, gives its turn back. One that already streamed text keeps
// its charge (the user got part of an answer), as a client disconnect does.
func TestEngineShutdownBeforeContentRefundsTheTurn(t *testing.T) {
	v := newEnv(t, round{blockOn: make(chan struct{})})
	shutdown := make(chan struct{})
	v.e.Shutdown = shutdown
	go func() { time.Sleep(50 * time.Millisecond); close(shutdown) }()
	v.e.Run(context.Background(), v.turn(photoMsg("hi"), "user-1"), v.em, nil)
	if v.ch.count() != 1 {
		t.Fatalf("refunds = %d, want 1 (nothing was delivered before the restart)", v.ch.count())
	}
	if got := v.ch.refunded[0]; got != "assistant_interrupted_by_restart" {
		t.Errorf("reason = %q", got)
	}
}

func TestEngineShutdownAfterContentKeepsTheTurn(t *testing.T) {
	v := newEnv(t, round{deltas: []string{"part"}, blockOn: make(chan struct{}), afterOne: true})
	shutdown := make(chan struct{})
	v.e.Shutdown = shutdown
	go func() { time.Sleep(50 * time.Millisecond); close(shutdown) }()
	v.e.Run(context.Background(), v.turn(photoMsg("hi"), "user-1"), v.em, nil)
	if v.ch.count() != 0 {
		t.Fatal("part of the answer reached the user: the turn stays counted")
	}
}

func TestEngineClientGoneKeepsTheTurn(t *testing.T) {
	v := newEnv(t, round{blockOn: make(chan struct{})})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	v.e.Run(ctx, v.turn(photoMsg("hi"), "user-1"), v.em, nil)
	if v.ch.count() != 0 {
		t.Fatal("a client that left is not a restart: unchanged behaviour, no refund")
	}
}
