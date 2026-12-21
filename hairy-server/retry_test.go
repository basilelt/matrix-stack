package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"maunium.net/go/mautrix"
)

func TestTemporaryStatus(t *testing.T) {
	for code, want := range map[int]bool{200: false, 400: false, 404: false, 429: true, 500: true, 502: true, 503: true} {
		if temporaryStatus(code) != want {
			t.Errorf("status %d", code)
		}
	}
}

func TestClassifyDownload(t *testing.T) {
	http5xx := mautrix.HTTPError{Response: &http.Response{StatusCode: 503}}
	http404 := mautrix.HTTPError{Response: &http.Response{StatusCode: 404}}
	http403 := mautrix.HTTPError{Response: &http.Response{StatusCode: 403}}
	cases := []struct {
		name string
		err  error
		code string
		temp bool
	}{
		{"network", errors.New("connection reset"), "failed", true},
		{"timeout", context.DeadlineExceeded, "failed", true},
		{"5xx", http5xx, "failed", true},
		{"404", http404, "not_found", false},
		{"forbidden", http403, "failed", false},
		{"matrix not found", mautrix.MNotFound, "not_found", false},
	}
	for _, c := range cases {
		o := asOpError(classifyDownload(c.err))
		if o.code != c.code || o.temporary != c.temp {
			t.Errorf("%s: got %+v", c.name, o)
		}
	}
	if o := asOpError(errors.New("plain")); o.temporary || o.code != "failed" {
		t.Errorf("unclassified errors are permanent: %+v", o)
	}
}

func TestWithRetries(t *testing.T) {
	delays := []time.Duration{time.Millisecond, time.Millisecond}
	ctx := context.Background()

	calls := 0
	n, err := withRetries(ctx, delays, func(int) error {
		calls++
		if calls < 3 {
			return temporaryErr(errors.New("down"))
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("succeeds on the third attempt: n=%d err=%v", n, err)
	}

	n, err = withRetries(ctx, delays, func(int) error { return temporaryErr(errors.New("down")) })
	if err == nil || n != 3 {
		t.Fatalf("gives up after 3 attempts: n=%d err=%v", n, err)
	}

	n, err = withRetries(ctx, delays, func(int) error { return permanentErr("unreadable_audio", errors.New("bad")) })
	if n != 1 || asOpError(err).code != "unreadable_audio" {
		t.Fatalf("permanent errors are not retried: n=%d err=%v", n, err)
	}

	cctx, cancel := context.WithCancel(ctx)
	n, err = withRetries(cctx, []time.Duration{time.Hour}, func(int) error {
		cancel()
		return temporaryErr(errors.New("down"))
	})
	if n != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: n=%d err=%v", n, err)
	}
}

func TestDefaultBackoff(t *testing.T) {
	if len(defaultTranscribeDelays) != 2 || defaultTranscribeDelays[0] != 5*time.Second || defaultTranscribeDelays[1] != 20*time.Second {
		t.Fatal(defaultTranscribeDelays)
	}
	if len(defaultTranslateDelays) != 2 || defaultTranslateDelays[0] != time.Second || defaultTranslateDelays[1] != 4*time.Second {
		t.Fatal(defaultTranslateDelays)
	}
}

func TestTranslatorTemporary(t *testing.T) {
	for status, temp := range map[int]bool{503: true, 500: true, 400: false} {
		srv := newStatusServer(status)
		tr := NewTranslator(srv.URL)
		_, _, err := tr.Translate(context.Background(), "x", "fr", "text")
		srv.Close()
		if err == nil || asOpError(err).temporary != temp {
			t.Errorf("status %d: %v", status, err)
		}
	}
	tr := NewTranslator("http://127.0.0.1:1")
	if _, _, err := tr.Translate(context.Background(), "x", "fr", "text"); !asOpError(err).temporary {
		t.Errorf("connection error must be temporary: %v", err)
	}
}
