package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type testClient struct {
	cli    *mautrix.Client
	mach   *crypto.OlmMachine
	events chan *event.Event
}

func newTestClient(t *testing.T, ctx context.Context, hs, user, pass, device string) *testClient {
	t.Helper()
	cli, err := mautrix.NewClient(hs, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.RegisterDummy(ctx, &mautrix.ReqRegister[any]{Username: user, Password: pass, InhibitLogin: true})
	if err != nil {
		t.Fatalf("register %s: %v", user, err)
	}
	_, err = cli.Login(ctx, &mautrix.ReqLogin{
		Type: mautrix.AuthTypePassword, Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: user},
		Password: pass, DeviceID: id.DeviceID(device), StoreCredentials: true,
	})
	if err != nil {
		t.Fatalf("login %s: %v", user, err)
	}
	db, err := openDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := cryptohelper.NewCryptoHelper(cli, []byte("test-pickle"), db)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Init(ctx); err != nil {
		t.Fatal(err)
	}
	cli.Crypto = h
	tc := &testClient{cli: cli, mach: h.Machine(), events: make(chan *event.Event, 4096)}
	cli.Syncer.(*mautrix.DefaultSyncer).OnEvent(func(_ context.Context, evt *event.Event) { tc.events <- evt })
	return tc
}

func (tc *testClient) startSync(ctx context.Context) { go tc.cli.SyncWithContext(ctx) }

func (tc *testClient) waitEvent(t *testing.T, timeout time.Duration, match func(*event.Event) bool) *event.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case e := <-tc.events:
			if match(e) {
				return e
			}
		case <-deadline:
			t.Fatal("timed out waiting for event")
		}
	}
}

func eventWith(typ, key, val string) func(*event.Event) bool {
	return func(e *event.Event) bool {
		return e.Type.Type == typ && rawContent(e) != nil && fmt.Sprint(rawContent(e)[key]) == val
	}
}

func poll(t *testing.T, timeout time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func opusFromPCM(t *testing.T, pcm []byte) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "pipe:0", "-c:a", "libopus", "-f", "ogg", "pipe:1")
	cmd.Stdin = bytes.NewReader(pcm)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func translateStub(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/languages":
			w.Write([]byte(`[{"code":"en","name":"English"},{"code":"fr","name":"French"}]`))
		case "/translate":
			var req struct {
				Q      []string `json:"q"`
				Target string   `json:"target"`
				Format string   `json:"format"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if req.Target == "xx" {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"unsupported_language"}`))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"translations": []string{"[" + req.Target + "/" + req.Format + "] " + req.Q[0]}, "source": "en",
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestE2E(t *testing.T) {
	hs := os.Getenv("HAIRY_E2E_HS")
	if hs == "" {
		t.Skip("HAIRY_E2E_HS not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	aliceName, bobName := "alice"+suffix, "bob"+suffix
	alice := id.NewUserID(aliceName, "localhost")
	const alicePass = "AliceInWonderland"

	phone := newTestClient(t, ctx, hs, aliceName, alicePass, "ALICEPHONE")
	recovery, _, err := phone.mach.GenerateAndUploadCrossSigningKeysWithPassword(ctx, alicePass, "")
	if err != nil {
		t.Fatalf("bootstrap cross-signing: %v", err)
	}
	if err := phone.mach.SignOwnDevice(ctx, phone.mach.OwnIdentity()); err != nil {
		t.Fatal(err)
	}
	if err := phone.mach.SignOwnMasterKey(ctx); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	recoveryFile := filepath.Join(dir, "recovery.key")
	os.WriteFile(recoveryFile, []byte(recovery+"\n"), 0o600)

	srvCli, _ := mautrix.NewClient(hs, "", "")
	login, err := srvCli.Login(ctx, &mautrix.ReqLogin{
		Type: mautrix.AuthTypePassword, Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: aliceName},
		Password: alicePass, DeviceID: "HAIRYSRV",
	})
	if err != nil {
		t.Fatal(err)
	}

	wy := newWyStub(t)
	tr := translateStub(t)
	cfg := Config{
		Homeserver: hs, UserID: alice.String(), AccessToken: login.AccessToken, DeviceID: "HAIRYSRV",
		RecoveryKeyFile: recoveryFile, WyomingAddr: wy.ln.Addr().String(), TranslateURL: tr.URL,
		DataDir: filepath.Join(dir, "data"), Model: "large-v3-turbo",
	}
	srvCtx, stopSrv := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- NewServer(cfg, zerolog.New(zerolog.NewTestWriter(t)).With().Timestamp().Logger()).Run(srvCtx)
	}()
	defer func() {
		stopSrv()
		select {
		case err := <-srvDone:
			if err != nil {
				t.Errorf("server exit: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("server did not shut down")
		}
	}()

	phone.startSync(ctx)
	var syncRoom id.RoomID
	poll(t, 90*time.Second, "server advertisement", func() bool {
		var adv map[string]any
		if phone.cli.GetAccountData(ctx, serverType, &adv) != nil {
			return false
		}
		if adv["device_id"] != "HAIRYSRV" || adv["transcribe"] != true || adv["translate"] != true {
			t.Fatalf("advertisement %v", adv)
		}
		var p pointer
		if phone.cli.GetAccountData(ctx, pointerType, &p) != nil {
			return false
		}
		syncRoom = p.RoomID
		return true
	})
	poll(t, 30*time.Second, "phone sees the transcript room encrypted", func() bool {
		ok, _ := phone.cli.StateStore.IsEncrypted(ctx, syncRoom)
		return ok
	})

	poll(t, 60*time.Second, "server device cross-signed", func() bool {
		if _, err := phone.mach.FetchKeys(ctx, []id.UserID{alice}, true); err != nil {
			return false
		}
		dev, err := phone.mach.GetOrFetchDevice(ctx, alice, "HAIRYSRV")
		if err != nil {
			return false
		}
		return phone.mach.ResolveTrust(dev) >= id.TrustStateCrossSignedTOFU
	})

	bobC := newTestClient(t, ctx, hs, bobName, "JoWirSchaffenDas", "BOBDEV")
	bobC.startSync(ctx)
	room, err := bobC.cli.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Preset: "trusted_private_chat", Invite: []id.UserID{alice},
		InitialState: []*event.Event{{Type: event.StateEncryption, StateKey: ptrStr(""),
			Content: event.Content{Raw: map[string]any{"algorithm": "m.megolm.v1.aes-sha2"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	poll(t, 30*time.Second, "phone joins", func() bool {
		_, err := phone.cli.JoinRoomByID(ctx, room.RoomID)
		return err == nil
	})
	poll(t, 30*time.Second, "bob sees alice", func() bool {
		m, _ := bobC.cli.StateStore.GetRoomJoinedOrInvitedMembers(ctx, room.RoomID)
		for _, u := range m {
			if u == alice {
				return true
			}
		}
		return false
	})
	time.Sleep(2 * time.Second)

	pcm := cat(tone(20, 8000), silence(0.6), tone(25, 8000), silence(0.5), tone(20, 8000))
	audio := opusFromPCM(t, pcm)
	ef := attachment.NewEncryptedFile()
	up, err := bobC.cli.UploadBytesWithName(ctx, ef.Encrypt(audio), "application/octet-stream", "voice.ogg")
	if err != nil {
		t.Fatal(err)
	}
	voice, err := bobC.cli.SendMessageEvent(ctx, room.RoomID, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgAudio, Body: "Voice message",
		File: &event.EncryptedFileInfo{EncryptedFile: *ef, URL: up.ContentURI.CUString()},
		Info: &event.FileInfo{MimeType: "audio/ogg", Size: len(audio), Duration: 65000},
	})
	if err != nil {
		t.Fatal(err)
	}

	isSync := func(typ, eid string) func(*event.Event) bool {
		m := eventWith(typ, "event_id", eid)
		return func(e *event.Event) bool { return e.RoomID == syncRoom && e.Sender == alice && m(e) }
	}
	claim := phone.waitEvent(t, 60*time.Second, isSync(claimType, voice.EventID.String()))
	if rawContent(claim)["device_id"] != "HAIRYSRV" {
		t.Fatalf("claim from %v", rawContent(claim)["device_id"])
	}
	tr1 := phone.waitEvent(t, 120*time.Second, isSync(transcriptType, voice.EventID.String()))
	c := rawContent(tr1)
	if c["text"] != "part 1 part 2 part 3" || c["language"] != "fr" || c["model"] != "large-v3-turbo" ||
		c["device_id"] != "HAIRYSRV" || c["room_id"] != room.RoomID.String() {
		t.Fatalf("transcript %v", c)
	}
	if _, ok := c["created_at"].(float64); !ok {
		t.Fatalf("created_at %v", c["created_at"])
	}
	var langs []string
	for i := 0; i < 3; i++ {
		langs = append(langs, <-wy.langs)
	}
	if strings.Join(langs, ",") != ",fr,fr" {
		t.Fatalf("languages passed to whisper: %q", langs)
	}

	orig, err := bobC.cli.SendMessageEvent(ctx, room.RoomID, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "Hello world"})
	if err != nil {
		t.Fatal(err)
	}
	edit, err := bobC.cli.SendMessageEvent(ctx, room.RoomID, event.EventMessage, map[string]any{
		"msgtype": "m.text", "body": "* Hello again",
		"m.new_content": map[string]any{"msgtype": "m.text", "body": "Hello again", "format": htmlFormat, "formatted_body": "<b>Hello again</b>"},
		"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": orig.EventID},
	})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(reqID string, extra map[string]any) map[string]any {
		content := map[string]any{"room_id": room.RoomID, "device_id": "ALICEPHONE", "request_id": reqID, "target": "fr"}
		for k, v := range extra {
			content[k] = v
		}
		if _, err := phone.cli.SendMessageEvent(ctx, syncRoom, msgEventType(translateReq), content); err != nil {
			t.Fatal(err)
		}
		e := phone.waitEvent(t, 90*time.Second, func(e *event.Event) bool {
			return e.RoomID == syncRoom && eventWith(translationType, "request_id", reqID)(e)
		})
		return rawContent(e)
	}
	r := ask("r1", map[string]any{"event_id": orig.EventID})
	if r["text"] != "[fr/text] Hello world" || r["source"] != "en" || r["device_id"] != "HAIRYSRV" || r["html"] != nil {
		t.Fatalf("plain translation %v", r)
	}
	r = ask("r2", map[string]any{"event_id": edit.EventID})
	if r["text"] != "[fr/text] Hello again" || r["html"] != "[fr/html] <b>Hello again</b>" {
		t.Fatalf("edit translation %v", r)
	}
	r = ask("r3", map[string]any{"event_id": orig.EventID, "edit_event_id": edit.EventID})
	if r["text"] != "[fr/text] Hello again" || r["edit_event_id"] != edit.EventID.String() {
		t.Fatalf("edit_event_id translation %v", r)
	}
	r = ask("r4", map[string]any{"event_id": orig.EventID, "edit_event_id": voice.EventID})
	if r["error"] != "not_found" {
		t.Fatalf("bad edit %v", r)
	}
	r = ask("r5", map[string]any{"event_id": orig.EventID, "target": "en"})
	if r["text"] != "Hello world" || r["source"] != "en" {
		t.Fatalf("same language %v", r)
	}
	r = ask("r6", map[string]any{"event_id": orig.EventID, "target": "xx"})
	if r["error"] != "unsupported_language" || r["text"] != nil {
		t.Fatalf("unsupported %v", r)
	}
	r = ask("r7", map[string]any{"event_id": "$doesnotexist"})
	if r["error"] != "not_found" && r["error"] != "failed" {
		t.Fatalf("missing event %v", r)
	}

	if _, err := phone.cli.SendMessageEvent(ctx, syncRoom, msgEventType(requestType), map[string]any{
		"room_id": room.RoomID, "event_id": voice.EventID, "device_id": "ALICEPHONE",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if n := wy.n.Load(); n != 3 {
		t.Fatalf("a request for an already transcribed message was transcribed again (%d whisper calls)", n)
	}

	if _, err := bobC.cli.RedactEvent(ctx, room.RoomID, voice.EventID); err != nil {
		t.Fatal(err)
	}
	poll(t, 30*time.Second, "transcript redacted", func() bool {
		e, err := phone.cli.GetEvent(ctx, syncRoom, tr1.ID)
		return err == nil && e.Unsigned.RedactedBecause != nil
	})
}
