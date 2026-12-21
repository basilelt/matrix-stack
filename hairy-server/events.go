package main

import (
	"encoding/json"
	"time"

	"maunium.net/go/mautrix/event"
)

const (
	roomType        = "chat.hairy.transcripts"
	pointerType     = "chat.hairy.transcripts_room"
	serverType      = "chat.hairy.server"
	transcriptType  = "chat.hairy.transcript"
	claimType       = "chat.hairy.transcript.claim"
	requestType     = "chat.hairy.transcript.request"
	translationType = "chat.hairy.translation"
	translateReq    = "chat.hairy.translation.request"

	minClaim      = 2 * time.Minute
	echoTimeout   = 10 * time.Second
	maxAudio      = 30 * time.Minute
	maxRequestAge = 10 * time.Minute
	maxEventAge   = 2 * time.Hour
	retention     = 90 * 24 * time.Hour
)

func msgEventType(t string) event.Type { return event.Type{Type: t, Class: event.MessageEventType} }

type claimContent struct {
	RoomID   string `json:"room_id"`
	EventID  string `json:"event_id"`
	DeviceID string `json:"device_id"`
	TTLMs    int64  `json:"ttl_ms"`
	Nonce    string `json:"nonce"`
}

type transcriptContent struct {
	RoomID    string `json:"room_id"`
	EventID   string `json:"event_id"`
	DeviceID  string `json:"device_id"`
	Text      string `json:"text"`
	Language  string `json:"language"`
	Deleted   bool   `json:"deleted"`
	Error     string `json:"error"`
	CreatedAt int64  `json:"created_at"`
}

type requestContent struct {
	RoomID      string `json:"room_id"`
	EventID     string `json:"event_id"`
	EditEventID string `json:"edit_event_id"`
	DeviceID    string `json:"device_id"`
	Target      string `json:"target"`
	RequestID   string `json:"request_id"`
}

type msgContent struct {
	MsgType       string `json:"msgtype"`
	Body          string `json:"body"`
	Format        string `json:"format"`
	FormattedBody string `json:"formatted_body"`
	NewContent    *struct {
		Body          string `json:"body"`
		Format        string `json:"format"`
		FormattedBody string `json:"formatted_body"`
	} `json:"m.new_content"`
	RelatesTo struct {
		RelType   string `json:"rel_type"`
		EventID   string `json:"event_id"`
		InReplyTo *struct {
			EventID string `json:"event_id"`
		} `json:"m.in_reply_to"`
	} `json:"m.relates_to"`
}

const htmlFormat = "org.matrix.custom.html"

func rawContent(evt *event.Event) map[string]any {
	if evt.Content.Raw != nil {
		return evt.Content.Raw
	}
	b, err := json.Marshal(evt.Content.Parsed)
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func decodeContent(evt *event.Event, v any) error {
	b, err := json.Marshal(rawContent(evt))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
