package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type pointer struct {
	RoomID id.RoomID `json:"room_id"`
}

func (s *Server) startSyncRoom(ctx context.Context) error {
	room, err := s.resolveRoom(ctx)
	if err != nil {
		return err
	}
	if err := s.waitEncrypted(ctx, room); err != nil {
		return err
	}
	s.useRoom(ctx, room)
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	return nil
}

func (s *Server) resolveRoom(ctx context.Context) (id.RoomID, error) {
	var ptr pointer
	err := s.cli.GetAccountData(ctx, pointerType, &ptr)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		return "", fmt.Errorf("read pointer: %w", err)
	}
	if ptr.RoomID != "" {
		joined, err := s.cli.JoinedRooms(ctx)
		if err != nil {
			return "", err
		}
		if slices.Contains(joined.JoinedRooms, ptr.RoomID) {
			return ptr.RoomID, nil
		}
		if _, err := s.cli.JoinRoomByID(ctx, ptr.RoomID); err == nil {
			return ptr.RoomID, nil
		}
		s.log.Info().Str("room_id", ptr.RoomID.String()).Msg("transcript room is gone, creating a new one")
	}
	return s.createRoom(ctx)
}

func (s *Server) createRoom(ctx context.Context) (id.RoomID, error) {
	resp, err := s.cli.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Preset: "private_chat",
		Name:   "HairyChat transcripts",
		Topic: "Voice message transcripts shared between your HairyChat devices, end-to-end encrypted. " +
			"Turn sync off in the transcription settings instead of leaving: HairyChat creates a new room otherwise.",
		CreationContent: map[string]any{"type": roomType},
		InitialState: []*event.Event{
			{Type: event.StateEncryption, StateKey: ptrStr(""), Content: event.Content{Raw: map[string]any{"algorithm": "m.megolm.v1.aes-sha2"}}},
			{Type: event.Type{Type: "m.room.retention", Class: event.StateEventType}, StateKey: ptrStr(""),
				Content: event.Content{Raw: map[string]any{"max_lifetime": retention.Milliseconds()}}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create room: %w", err)
	}
	if err := s.cli.SetAccountData(ctx, pointerType, pointer{RoomID: resp.RoomID}); err != nil {
		return "", fmt.Errorf("write pointer: %w", err)
	}
	s.log.Info().Str("room_id", resp.RoomID.String()).Msg("created transcript room")
	return resp.RoomID, nil
}

func ptrStr(s string) *string { return &s }

func (s *Server) waitEncrypted(ctx context.Context, room id.RoomID) error {
	deadline := time.After(10 * time.Minute)
	for {
		ok, _ := s.cli.StateStore.IsEncrypted(ctx, room)
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return errors.New("timed out waiting for the transcript room in sync")
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (s *Server) useRoom(ctx context.Context, room id.RoomID) {
	s.mu.Lock()
	s.syncRoom = room
	s.mu.Unlock()
	s.log.Info().Str("room_id", room.String()).Msg("using transcript room")
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.backfill(ctx, room) }()
}

func (s *Server) followPointer(ctx context.Context) {
	var ptr pointer
	if err := s.cli.GetAccountData(ctx, pointerType, &ptr); err != nil || ptr.RoomID == "" || ptr.RoomID == s.currentRoom() {
		return
	}
	if _, err := s.cli.JoinRoomByID(ctx, ptr.RoomID); err != nil {
		s.log.Warn().Err(err).Msg("cannot join the new transcript room")
		return
	}
	if err := s.waitEncrypted(ctx, ptr.RoomID); err != nil {
		s.log.Warn().Err(err).Msg("new transcript room not usable")
		return
	}
	s.useRoom(ctx, ptr.RoomID)
}

// backfill learns existing transcripts and tombstones from the room history.
func (s *Server) backfill(ctx context.Context, room id.RoomID) {
	cutoff := time.Now().Add(-retention).UnixMilli()
	from := ""
	count := 0
	for page := 0; page < 50; page++ {
		resp, err := s.cli.Messages(ctx, room, from, "", mautrix.DirectionBackward, nil, 100)
		if err != nil {
			s.log.Warn().Err(err).Msg("transcript room backfill failed")
			return
		}
		old := false
		for _, e := range resp.Chunk {
			if e.Timestamp < cutoff {
				old = true
				continue
			}
			e.RoomID = room
			if e.Type == event.EventEncrypted {
				dec, err := s.decryptEvent(ctx, e)
				if err != nil {
					continue
				}
				e = dec
			}
			if e.Sender != s.userID {
				continue
			}
			if e.Type.Type == transcriptType {
				s.applyTranscript(e)
				count++
			}
		}
		if old || resp.End == "" || len(resp.Chunk) == 0 {
			break
		}
		from = resp.End
	}
	s.log.Info().Int("events", count).Msg("transcript room backfill done")
}

func (s *Server) applyTranscript(evt *event.Event) {
	var c transcriptContent
	if decodeContent(evt, &c) != nil || c.EventID == "" {
		return
	}
	at := c.CreatedAt
	if at == 0 {
		at = evt.Timestamp
	}
	if c.Error != "" {
		s.claims.Apply(c.EventID, c.DeviceID, time.UnixMilli(evt.Timestamp), 0)
		return
	}
	if !c.Deleted && c.Text == "" && rawContent(evt)["text"] == nil {
		return
	}
	s.transcripts.Apply(c.EventID, string(evt.ID), at, c.Deleted)
	s.claims.Clear(c.EventID)
}

func (s *Server) sendSync(ctx context.Context, typ string, content map[string]any) (id.EventID, error) {
	room := s.currentRoom()
	if room == "" {
		return "", errors.New("no transcript room")
	}
	resp, err := s.cli.SendMessageEvent(ctx, room, msgEventType(typ), content)
	if err != nil {
		return "", err
	}
	return resp.EventID, nil
}

func (s *Server) onSyncRoomEvent(ctx context.Context, evt *event.Event, live bool) {
	if evt.Type == event.EventRedaction {
		target := evt.Redacts
		if target == "" {
			if r := evt.Content.AsRedaction(); r != nil {
				target = r.Redacts
			}
		}
		s.transcripts.RemoveSyncEvent(string(target))
		return
	}
	if evt.Sender != s.userID {
		return
	}
	switch evt.Type.Type {
	case transcriptType:
		s.applyTranscript(evt)
	case claimType:
		if !live {
			return
		}
		var c claimContent
		if decodeContent(evt, &c) != nil || c.EventID == "" {
			return
		}
		s.claims.Apply(c.EventID, c.DeviceID, time.UnixMilli(evt.Timestamp), time.Duration(c.TTLMs)*time.Millisecond)
		if c.Nonce != "" {
			s.mu.Lock()
			ch := s.echoes[c.Nonce]
			delete(s.echoes, c.Nonce)
			s.mu.Unlock()
			if ch != nil {
				close(ch)
			}
		}
	case requestType:
		if live {
			go s.onTranscriptRequest(ctx, evt)
		}
	case translateReq:
		if live {
			s.onTranslationRequest(evt)
		}
	}
}

func randomNonce() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b[i] = alphabet[n.Int64()]
	}
	return string(b)
}
