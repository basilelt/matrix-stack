package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"maunium.net/go/mautrix/event"
)

func TestStripReply(t *testing.T) {
	in := "> <@a:x> hello\n> there\n\nthe answer"
	if got := stripReplyText(in); got != "the answer" {
		t.Fatalf("%q", got)
	}
	if got := stripReplyText("> just a quote"); got != "> just a quote" {
		t.Fatalf("%q", got)
	}
	if got := stripReplyHTML("<mx-reply><blockquote>q</blockquote></mx-reply>hi <b>x</b>"); got != "hi <b>x</b>" {
		t.Fatalf("%q", got)
	}
}

func TestParseLanguages(t *testing.T) {
	a, err := parseLanguages([]byte(`[{"code":"en","name":"English"},{"code":"fr"}]`))
	if err != nil || !reflect.DeepEqual(a, []string{"en", "fr"}) {
		t.Fatal(a, err)
	}
	b, err := parseLanguages([]byte(`["de","es"]`))
	if err != nil || !reflect.DeepEqual(b, []string{"de", "es"}) {
		t.Fatal(b, err)
	}
	c, err := parseLanguages([]byte(`{"languages":["en","zh-Hans"]}`))
	if err != nil || !reflect.DeepEqual(c, []string{"en", "zh-Hans"}) {
		t.Fatal(c, err)
	}
	if _, err := parseLanguages([]byte(`{"x":1}`)); err == nil {
		t.Fatal("want error")
	}
}

func TestEventParsing(t *testing.T) {
	raw := []byte(`{"type":"chat.hairy.transcript.claim","sender":"@a:x","content":{"room_id":"!r","event_id":"$e","device_id":"D","ttl_ms":120000,"nonce":"n1"}}`)
	var evt event.Event
	if err := json.Unmarshal(raw, &evt); err != nil {
		t.Fatal(err)
	}
	var c claimContent
	if err := decodeContent(&evt, &c); err != nil {
		t.Fatal(err)
	}
	if c.EventID != "$e" || c.TTLMs != 120000 || c.Nonce != "n1" || c.DeviceID != "D" {
		t.Fatalf("%+v", c)
	}
	raw = []byte(`{"type":"m.room.message","content":{"msgtype":"m.text","body":"* hi","m.new_content":{"body":"hi","format":"org.matrix.custom.html","formatted_body":"<b>hi</b>"},"m.relates_to":{"rel_type":"m.replace","event_id":"$o"}}}`)
	evt = event.Event{}
	_ = json.Unmarshal(raw, &evt)
	var m msgContent
	if err := decodeContent(&evt, &m); err != nil {
		t.Fatal(err)
	}
	if m.NewContent == nil || m.NewContent.FormattedBody != "<b>hi</b>" || m.RelatesTo.RelType != "m.replace" || m.RelatesTo.EventID != "$o" {
		t.Fatalf("%+v", m)
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	os.WriteFile(p, []byte(`{"homeserver":"http://h","user_id":"@a:x","access_token":"t","device_id":"D"}`), 0o600)
	t.Setenv("HAIRY_WYOMING_ADDR", "1.2.3.4:5")
	c, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.WyomingAddr != "1.2.3.4:5" || c.TranslateURL != "http://192.168.1.27:10400" || c.Model != "large-v3-turbo" {
		t.Fatalf("%+v", c)
	}
	os.WriteFile(p, []byte(`{}`), 0o600)
	if _, err := loadConfig(p); err == nil {
		t.Fatal("want missing config error")
	}
}

type wyStub struct {
	ln    net.Listener
	langs chan string
	sizes chan int
	n     atomic.Int32

	failNext   atomic.Int32
	failAlways atomic.Bool
}

func (s *wyStub) shouldFail() bool {
	if s.failAlways.Load() {
		return true
	}
	for {
		n := s.failNext.Load()
		if n <= 0 {
			return false
		}
		if s.failNext.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

func newWyStub(t *testing.T) *wyStub {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &wyStub{ln: ln, langs: make(chan string, 64), sizes: make(chan int, 64)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *wyStub) serve(c net.Conn) {
	defer c.Close()
	if s.shouldFail() {
		return
	}
	r := bufio.NewReader(c)
	lang, total := "", 0
	for {
		typ, data, payload, err := readWyoming(r)
		if err != nil {
			return
		}
		switch typ {
		case "transcribe":
			lang, _ = data["language"].(string)
		case "audio-chunk":
			total += len(payload)
		case "audio-stop":
			s.langs <- lang
			s.sizes <- total
			writeWyoming(c, "transcript", map[string]any{"text": fmt.Sprintf("part %d", s.n.Add(1)), "language": "fr"}, nil)
			return
		}
	}
}

func TestWyomingRoundTrip(t *testing.T) {
	st := newWyStub(t)
	w := &Wyoming{Addr: st.ln.Addr().String()}
	text, lang, err := w.Transcribe(context.Background(), make([]byte, 70000), "")
	if err != nil || text != "part 1" || lang != "fr" {
		t.Fatal(text, lang, err)
	}
	if <-st.langs != "" || <-st.sizes != 70000 {
		t.Fatal("stub saw wrong request")
	}
	w.Transcribe(context.Background(), make([]byte, 100), "fr")
	if <-st.langs != "fr" {
		t.Fatal("language not passed")
	}
	var buf bytes.Buffer
	writeWyoming(&buf, "audio-chunk", map[string]any{"rate": 16000}, []byte{1, 2, 3})
	typ, data, payload, err := readWyoming(bufio.NewReader(&buf))
	if err != nil || typ != "audio-chunk" || data["rate"].(float64) != 16000 || len(payload) != 3 {
		t.Fatal(typ, data, payload, err)
	}
}

func newStatusServer(status int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
}
