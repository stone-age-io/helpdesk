package streams

import (
	"context"
	"log/slog"
	"time"
)

// Retry is for a setup that has just failed once: it waits, calls attempt,
// and keeps on until attempt succeeds or ctx ends. The first wait is first,
// and each after it twice as long, up to max. It returns nil once attempt
// succeeds, or ctx's error. Its log counts the failed first try as attempt 1.
//
// Stream setup fails for reasons that clear without a restart: the account's
// JetStream is not enabled yet, or nats-server refused it storage until an
// operator makes room. Trying once at startup left the helpdesk serving, and
// reporting ready, with no machine-filed tickets arriving until a restart.
func Retry(ctx context.Context, what string, first, max time.Duration, attempt func(context.Context) error) error {
	wait := first
	for n := 2; ; n++ {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		err := attempt(ctx)
		if err == nil {
			slog.Info(what+": succeeded", "attempt", n)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wait = min(wait*2, max)
		slog.Warn(what+": failed, trying again", "error", err, "attempt", n, "in", wait)
	}
}
