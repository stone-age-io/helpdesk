package streams

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The platform demo's helpdesk asked for its streams while the account had no
// JetStream, got "no responders", and never asked again.
func TestRetryKeepsTryingUntilItSucceeds(t *testing.T) {
	calls := 0
	err := Retry(t.Context(), "test", time.Millisecond, 4*time.Millisecond, func(context.Context) error {
		calls++
		if calls < 4 {
			return errors.New("nats: no responders available for request")
		}
		return nil
	})
	if err != nil || calls != 4 {
		t.Fatalf("Retry = %v after %d calls, want nil after 4", err, calls)
	}
}

// Retry follows a failed first try, so it waits before it calls again.
func TestRetryWaitsBeforeItsFirstCall(t *testing.T) {
	start := time.Now()
	calls := 0
	if err := Retry(t.Context(), "test", 20*time.Millisecond, time.Hour, func(context.Context) error { calls++; return nil }); err != nil || calls != 1 {
		t.Fatalf("Retry = %v after %d calls, want nil after 1", err, calls)
	}
	if waited := time.Since(start); waited < 20*time.Millisecond {
		t.Errorf("called after %v, want after the first wait", waited)
	}
}

// Shutdown ends the wait at once, rather than after it.
func TestRetryStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Retry(ctx, "test", time.Hour, time.Hour, func(context.Context) error { return errors.New("down") })
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Retry = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Retry still waiting after its context ended")
	}
}

// The wait doubles and stops at max, so a long outage is retried at max, not
// ever more rarely.
func TestRetryWaitDoublesUpToMax(t *testing.T) {
	at := []time.Time{time.Now()}
	_ = Retry(t.Context(), "test", 10*time.Millisecond, 20*time.Millisecond, func(context.Context) error {
		at = append(at, time.Now())
		if len(at) < 5 {
			return errors.New("down")
		}
		return nil
	})
	for i, want := range []time.Duration{10, 20, 20, 20} {
		got := at[i+1].Sub(at[i])
		if got < want*time.Millisecond || got > want*time.Millisecond+200*time.Millisecond {
			t.Errorf("wait %d = %v, want about %dms", i+1, got, want)
		}
	}
}
