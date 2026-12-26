// Package repeater implements retry functionality with different strategies.
// It provides fixed delays and various backoff strategies (constant, linear, exponential) with jitter support.
// The package allows custom retry strategies and error-specific handling. Context-aware implementation
// supports cancellation and timeouts.
package repeater

import (
	"context"
	"errors"
	"time"
)

// ErrAny is a special sentinel error that, when passed as a critical error to Do,
// makes it fail on any error from the function. It has no effect when an error classifier is set.
var ErrAny = errors.New("any error")

// ErrorClassifier determines if an error should be retried.
// Returns true if the error should trigger a retry, false to stop immediately.
type ErrorClassifier func(error) bool

// Stats holds execution statistics for a repeater run
type Stats struct {
	LastError     error         // last error returned by fun, or the context error if fun never ran (nil if succeeded)
	StartedAt     time.Time     // when the repeater started
	FinishedAt    time.Time     // when the repeater finished
	TotalDuration time.Duration // total elapsed time from start to finish
	WorkDuration  time.Duration // time spent executing the function (excluding delays)
	DelayDuration time.Duration // time spent in delays between attempts
	Attempts      int           // number of attempts made (including the successful one)
	Success       bool          // whether the operation eventually succeeded
}

// Repeater holds configuration for retry operations.
// Note: Repeater is not thread-safe, because Do records statistics on every call.
// A Repeater must not be used from several goroutines at once, even with the same
// function; create one per concurrent call.
type Repeater struct {
	strategy   Strategy
	stats      Stats
	attempts   int
	classifier ErrorClassifier
}

// NewWithStrategy creates a repeater with a custom retry strategy
func NewWithStrategy(attempts int, strategy Strategy) *Repeater {
	if attempts <= 0 {
		attempts = 1
	}
	if strategy == nil {
		strategy = NewFixedDelay(time.Second)
	}
	return &Repeater{
		attempts: attempts,
		strategy: strategy,
	}
}

// NewBackoff creates a repeater with backoff strategy
// Default settings (can be overridden with options):
//   - 30s max delay
//   - exponential backoff
//   - 10% jitter
func NewBackoff(attempts int, initial time.Duration, opts ...backoffOption) *Repeater {
	return NewWithStrategy(attempts, newBackoff(initial, opts...))
}

// NewFixed creates a repeater with fixed delay strategy
func NewFixed(attempts int, delay time.Duration) *Repeater {
	return NewWithStrategy(attempts, NewFixedDelay(delay))
}

// Do repeats fun until it succeeds or max attempts reached
// terminates immediately on context cancellation or if err matches any in termErrs.
// if termErrs contains ErrAny, terminates on any error.
// with an error classifier set, termErrs are ignored, ErrAny included.
// The context is checked before each attempt and during the delay between attempts; when it ends there,
// Do returns the context error while Stats().LastError keeps the last error returned by fun.
// A running fun is not interrupted, so it has to watch ctx itself to stop early.
func (r *Repeater) Do(ctx context.Context, fun func() error, termErrs ...error) error {
	r.stats = Stats{StartedAt: time.Now()}
	attempts, lastErr, err := r.run(ctx, fun, termErrs)
	r.stats.Attempts, r.stats.LastError = attempts, lastErr
	r.stats.FinishedAt = time.Now()
	r.stats.TotalDuration = r.stats.FinishedAt.Sub(r.stats.StartedAt)
	return err
}

// run makes the attempts and returns their count, Stats.LastError and the error for the caller.
// if ctx ends before the first attempt, both errors are the context error. between attempts, LastError keeps
// the error from fun.
func (r *Repeater) run(ctx context.Context, fun func() error, termErrs []error) (attempts int, lastErr, err error) {
	for attempts < r.attempts {
		if err = r.wait(ctx, attempts); err != nil {
			if attempts == 0 {
				lastErr = err // fun never ran, the context error is the only one
			}
			return attempts, lastErr, err
		}

		workStart := time.Now()
		lastErr = fun()
		r.stats.WorkDuration += time.Since(workStart)
		attempts++

		if lastErr == nil {
			r.stats.Success = true
			break
		}
		if !r.retryable(lastErr, termErrs) {
			break
		}
	}
	return attempts, lastErr, lastErr
}

// wait holds the next attempt back for the delay the strategy gives after that many failed ones, the first one is
// not delayed. It returns the context error when ctx is done before the attempt.
func (r *Repeater) wait(ctx context.Context, failed int) error {
	if failed > 0 {
		if delay := r.strategy.NextDelay(failed); delay > 0 {
			delayStart := time.Now()
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
			r.stats.DelayDuration += time.Since(delayStart)
		}
	}
	return ctx.Err() //nolint:wrapcheck // context errors are standard and don't need wrapping
}

// retryable reports whether another attempt may follow err: the classifier decides if there is one, otherwise
// any error is retried except those in termErrs, where ErrAny stands for all of them
func (r *Repeater) retryable(err error, termErrs []error) bool {
	if r.classifier != nil {
		return r.classifier(err)
	}
	for _, e := range termErrs {
		if errors.Is(e, ErrAny) || errors.Is(err, e) {
			return false
		}
	}
	return true
}

// SetErrorClassifier sets a function to determine if errors are retryable.
// This can be used with any repeater strategy (NewFixed, NewBackoff, NewWithStrategy).
// When a classifier is set, the errors passed to Do, ErrAny included, are ignored.
// The classifier returns true to retry, false to stop immediately.
func (r *Repeater) SetErrorClassifier(classifier ErrorClassifier) {
	r.classifier = classifier
}

// Stats returns the execution statistics from the last Do() call
func (r *Repeater) Stats() Stats {
	return r.stats
}
