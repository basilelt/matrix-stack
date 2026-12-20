package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

type wyomingEvent struct {
	Type          string          `json:"type"`
	Data          json.RawMessage `json:"data,omitempty"`
	DataLength    int             `json:"data_length,omitempty"`
	PayloadLength int             `json:"payload_length,omitempty"`
}

func writeWyoming(w io.Writer, typ string, data any, payload []byte) error {
	ev := wyomingEvent{Type: typ}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		ev.Data = raw
	}
	if len(payload) > 0 {
		ev.PayloadLength = len(payload)
	}
	head, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(head, '\n')); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err = w.Write(payload)
	}
	return err
}

func readWyoming(r *bufio.Reader) (typ string, data map[string]any, payload []byte, err error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return "", nil, nil, err
	}
	var ev wyomingEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return "", nil, nil, fmt.Errorf("bad wyoming header: %w", err)
	}
	data = map[string]any{}
	if len(ev.Data) > 0 {
		_ = json.Unmarshal(ev.Data, &data)
	}
	if ev.DataLength > 0 {
		extra := make([]byte, ev.DataLength)
		if _, err := io.ReadFull(r, extra); err != nil {
			return "", nil, nil, err
		}
		var more map[string]any
		if json.Unmarshal(extra, &more) == nil {
			for k, v := range more {
				data[k] = v
			}
		}
	}
	if ev.PayloadLength > 0 {
		payload = make([]byte, ev.PayloadLength)
		if _, err := io.ReadFull(r, payload); err != nil {
			return "", nil, nil, err
		}
	}
	return ev.Type, data, payload, nil
}

type Wyoming struct {
	Addr    string
	Timeout time.Duration
}

func (w *Wyoming) Reachable(ctx context.Context) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", w.Addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Transcribe sends one chunk of s16le 16 kHz mono audio and returns the text
// and the language reported by the server.
func (w *Wyoming) Transcribe(ctx context.Context, pcm []byte, language string) (string, string, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", w.Addr)
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	timeout := w.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	audio := map[string]any{"rate": sampleRate, "width": 2, "channels": 1}
	tr := map[string]any{}
	if language != "" {
		tr["language"] = language
	}
	bw := bufio.NewWriter(conn)
	if err := writeWyoming(bw, "transcribe", tr, nil); err != nil {
		return "", "", err
	}
	if err := writeWyoming(bw, "audio-start", audio, nil); err != nil {
		return "", "", err
	}
	const step = sampleRate * 2
	for off := 0; off < len(pcm); off += step {
		end := min(off+step, len(pcm))
		if err := writeWyoming(bw, "audio-chunk", audio, pcm[off:end]); err != nil {
			return "", "", err
		}
	}
	if err := writeWyoming(bw, "audio-stop", nil, nil); err != nil {
		return "", "", err
	}
	if err := bw.Flush(); err != nil {
		return "", "", err
	}
	br := bufio.NewReader(conn)
	for {
		typ, data, _, err := readWyoming(br)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			return "", "", fmt.Errorf("wyoming read: %w", err)
		}
		if typ == "transcript" {
			text, _ := data["text"].(string)
			lang, _ := data["language"].(string)
			return text, lang, nil
		}
		if typ == "error" {
			return "", "", fmt.Errorf("wyoming error: %v", data["text"])
		}
	}
}
