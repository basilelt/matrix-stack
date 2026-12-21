package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"maunium.net/go/mautrix"
)

var (
	defaultTranscribeDelays = []time.Duration{5 * time.Second, 20 * time.Second}
	defaultTranslateDelays  = []time.Duration{time.Second, 4 * time.Second}
)

type opError struct {
	code      string
	temporary bool
	err       error
}

func (e *opError) Error() string { return e.code + ": " + e.err.Error() }
func (e *opError) Unwrap() error { return e.err }

func permanentErr(code string, err error) error { return &opError{code, false, err} }
func temporaryErr(err error) error              { return &opError{"failed", true, err} }

func asOpError(err error) *opError {
	var o *opError
	if errors.As(err, &o) {
		return o
	}
	return &opError{"failed", false, err}
}

func temporaryStatus(code int) bool { return code >= 500 || code == http.StatusTooManyRequests }

// classifyDownload separates media download errors worth retrying (network
// errors, 5xx, 429) from the ones that will not change.
func classifyDownload(err error) error {
	if errors.Is(err, mautrix.MNotFound) {
		return permanentErr("not_found", err)
	}
	var he mautrix.HTTPError
	if errors.As(err, &he) && he.Response != nil {
		if temporaryStatus(he.Response.StatusCode) {
			return temporaryErr(err)
		}
		if he.Response.StatusCode == http.StatusNotFound {
			return permanentErr("not_found", err)
		}
		return permanentErr("failed", err)
	}
	return temporaryErr(err)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// withRetries runs op up to len(delays)+1 times, waiting the given delays
// between attempts while the error is temporary. It returns the attempts used.
func withRetries(ctx context.Context, delays []time.Duration, op func(attempt int) error) (int, error) {
	for attempt := 1; ; attempt++ {
		err := op(attempt)
		if err == nil {
			return attempt, nil
		}
		if ctx.Err() != nil {
			return attempt, ctx.Err()
		}
		if !asOpError(err).temporary || attempt > len(delays) {
			return attempt, err
		}
		if !sleepCtx(ctx, delays[attempt-1]) {
			return attempt, ctx.Err()
		}
	}
}
