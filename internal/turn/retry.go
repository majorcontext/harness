package turn

import (
	"context"
	"errors"
	"time"

	"go.majorcontext.com/harness/internal/backoff"
)

// advice is what a provider error says about its retry.
type advice interface {
	RetryAfter() (time.Duration, bool)
	AdviceOnly() bool
}

// retryable reports whether a model call runs again after err. An error that
// the provider retries only on advice is not retryable without it.
func retryable(err error) bool {
	if !errors.Is(err, ErrRetryable) {
		return false
	}
	var a advice
	if errors.As(err, &a) {
		_, advised := a.RetryAfter()
		return advised || !a.AdviceOnly()
	}
	return true
}

// retryDelay is the wait before retry number n: the advice of the provider, else backoff.Delay.
func retryDelay(n int, cause error) time.Duration {
	var a advice
	if errors.As(cause, &a) {
		if after, ok := a.RetryAfter(); ok {
			return after
		}
	}
	return backoff.Delay(n)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
