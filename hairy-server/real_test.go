package main

import (
	"context"
	"os"
	"testing"
)

func TestRealBackends(t *testing.T) {
	if os.Getenv("HAIRY_REAL") == "" {
		t.Skip("HAIRY_REAL not set")
	}
	ctx := context.Background()
	w := &Wyoming{Addr: "192.168.1.27:10300"}
	if !w.Reachable(ctx) {
		t.Fatal("whisper unreachable")
	}
	text, lang, err := w.Transcribe(ctx, cat(silence(1), tone(2, 6000), silence(1)), "")
	t.Logf("whisper: %q lang=%q err=%v", text, lang, err)
	if err != nil {
		t.Fatal(err)
	}
	tr := NewTranslator("http://192.168.1.27:10400")
	langs, err := tr.Languages(ctx)
	t.Logf("languages: %d err=%v", len(langs), err)
	out, src, err := tr.Translate(ctx, "<p>Bonjour <b>le</b> monde</p>", "en", "html")
	t.Logf("translate: %q source=%q err=%v", out, src, err)
	if err != nil {
		t.Fatal(err)
	}
}
