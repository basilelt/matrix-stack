package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func (s *Server) fetchEvent(ctx context.Context, room id.RoomID, eventID id.EventID) (*event.Event, error) {
	evt, err := s.cli.GetEvent(ctx, room, eventID)
	if err != nil {
		return nil, err
	}
	evt.RoomID = room
	dec, err := s.decryptEvent(ctx, evt)
	if err != nil {
		return nil, permanentErr("not_found", err)
	}
	_ = dec.Content.ParseRaw(dec.Type)
	return dec, nil
}

func (s *Server) onTranscriptRequest(ctx context.Context, evt *event.Event) {
	var rc requestContent
	if decodeContent(evt, &rc) != nil || rc.RoomID == "" || rc.EventID == "" {
		return
	}
	if time.Since(time.UnixMilli(evt.Timestamp)) > maxRequestAge {
		return
	}
	eid := id.EventID(rc.EventID)
	if !s.canAccept(eid, false) {
		return
	}
	src, err := s.fetchEvent(ctx, id.RoomID(rc.RoomID), eid)
	if err != nil {
		s.log.Warn().Err(err).Str("event_id", rc.EventID).Msg("transcription request: cannot read the message")
		s.sendTranscriptFailure(ctx, id.RoomID(rc.RoomID), eid, "not_found", 1)
		return
	}
	c := src.Content.AsMessage()
	if c == nil || c.MsgType != event.MsgAudio {
		return
	}
	s.consider(id.RoomID(rc.RoomID), eid, c, false)
}

func (s *Server) canAccept(eid id.EventID, auto bool) bool {
	s.mu.Lock()
	_, busy := s.inflight[eid]
	s.mu.Unlock()
	if busy {
		return false
	}
	if auto && s.transcripts.Seen(string(eid)) || !auto && s.transcripts.Has(string(eid)) {
		return false
	}
	if w, ok := s.claims.Winner(string(eid), time.Now()); ok && w != s.cfg.DeviceID {
		return false
	}
	return true
}

func (s *Server) consider(room id.RoomID, eid id.EventID, c *event.MessageEventContent, auto bool) {
	if !s.canAccept(eid, auto) {
		return
	}
	var dur time.Duration
	if c.Info != nil {
		dur = time.Duration(c.Info.Duration) * time.Millisecond
	}
	if dur > maxAudio {
		s.log.Info().Str("event_id", eid.String()).Dur("duration", dur).Msg("audio too long, skipped")
		return
	}
	ttl := max(minClaim, 3*dur)
	ctx, cancel := context.WithCancel(s.root)
	j := &job{roomID: room, eventID: eid, content: c, ttl: ttl, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	if _, busy := s.inflight[eid]; busy {
		s.mu.Unlock()
		cancel()
		return
	}
	s.inflight[eid] = j
	s.mu.Unlock()
	s.wg.Add(1)
	go s.accept(j)
}

func (s *Server) drop(j *job) {
	j.finish()
	j.cancel()
	s.mu.Lock()
	delete(s.inflight, j.eventID)
	s.mu.Unlock()
}

func (s *Server) accept(j *job) {
	defer s.wg.Done()
	if !s.claim(j) {
		s.drop(j)
		return
	}
	s.mu.Lock()
	j.claimed = true
	s.mu.Unlock()
	go s.renew(j)
	select {
	case s.txq <- j:
		s.log.Info().Str("event_id", j.eventID.String()).Str("room_id", j.roomID.String()).Msg("transcription queued")
	default:
		s.release(context.Background(), j.eventID)
		s.drop(j)
	}
}

func (s *Server) sendClaim(ctx context.Context, j *job, nonce string) error {
	_, err := s.sendSync(ctx, claimType, map[string]any{
		"room_id": j.roomID, "event_id": j.eventID, "device_id": s.cfg.DeviceID,
		"ttl_ms": j.ttl.Milliseconds(), "nonce": nonce,
	})
	return err
}

func (s *Server) claim(j *job) bool {
	nonce := randomNonce()
	ch := make(chan struct{})
	s.mu.Lock()
	s.echoes[nonce] = ch
	s.mu.Unlock()
	if err := s.sendClaim(j.ctx, j, nonce); err != nil {
		s.log.Warn().Err(err).Str("event_id", j.eventID.String()).Msg("cannot claim")
		s.mu.Lock()
		delete(s.echoes, nonce)
		s.mu.Unlock()
		return false
	}
	select {
	case <-ch:
	case <-time.After(echoTimeout):
		s.mu.Lock()
		delete(s.echoes, nonce)
		s.mu.Unlock()
	case <-j.ctx.Done():
		return false
	}
	if w, ok := s.claims.Winner(string(j.eventID), time.Now()); ok && w != s.cfg.DeviceID {
		s.log.Info().Str("event_id", j.eventID.String()).Str("winner", w).Msg("lost the claim")
		s.release(j.ctx, j.eventID)
		return false
	}
	return true
}

func (s *Server) renew(j *job) {
	t := time.NewTicker(j.ttl / 2)
	defer t.Stop()
	for {
		select {
		case <-j.done:
			return
		case <-j.ctx.Done():
			return
		case <-t.C:
			if err := s.sendClaim(j.ctx, j, randomNonce()); err != nil {
				s.log.Warn().Err(err).Str("event_id", j.eventID.String()).Msg("cannot renew claim")
			}
		}
	}
}

func (s *Server) release(ctx context.Context, eid id.EventID) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if _, err := s.sendSync(ctx, claimType, map[string]any{
		"event_id": eid, "device_id": s.cfg.DeviceID, "ttl_ms": 0,
	}); err != nil {
		s.log.Warn().Err(err).Str("event_id", eid.String()).Msg("cannot release claim")
	}
}

func (s *Server) transcribeWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.txq:
			s.runTranscription(j)
		}
	}
}

func (s *Server) runTranscription(j *job) {
	defer func() {
		j.finish()
		j.cancel()
		s.mu.Lock()
		delete(s.inflight, j.eventID)
		s.mu.Unlock()
	}()
	log := s.log.With().Str("event_id", j.eventID.String()).Str("room_id", j.roomID.String()).Logger()
	if s.transcripts.Has(string(j.eventID)) {
		return
	}
	if j.ctx.Err() != nil {
		s.release(j.ctx, j.eventID)
		return
	}
	start := time.Now()
	var text, lang string
	attempts, err := withRetries(j.ctx, s.txDelays, func(attempt int) error {
		var err error
		text, lang, err = s.transcribe(j)
		if err != nil && j.ctx.Err() == nil {
			log.Warn().Err(err).Int("attempt", attempt).Msg("transcription attempt failed")
		}
		return err
	})
	if err != nil {
		if j.ctx.Err() != nil {
			s.release(j.ctx, j.eventID)
			return
		}
		code := asOpError(err).code
		log.Warn().Err(err).Str("error", code).Int("attempts", attempts).Msg("transcription failed")
		s.sendTranscriptFailure(s.root, j.roomID, j.eventID, code, attempts)
		s.release(j.ctx, j.eventID)
		return
	}
	created := time.Now().UnixMilli()
	pctx, cancel := context.WithTimeout(s.root, 30*time.Second)
	defer cancel()
	syncID, err := s.sendSync(pctx, transcriptType, map[string]any{
		"room_id": j.roomID, "event_id": j.eventID, "device_id": s.cfg.DeviceID,
		"text": text, "language": lang, "model": s.cfg.Model, "created_at": created,
	})
	if err != nil {
		log.Warn().Err(err).Msg("cannot publish transcript")
		s.release(j.ctx, j.eventID)
		return
	}
	s.transcripts.Apply(string(j.eventID), string(syncID), created, false)
	s.claims.Clear(string(j.eventID))
	log.Info().Str("language", lang).Int("chars", len(text)).Dur("took", time.Since(start)).Msg("transcript published")
}

func (s *Server) sendTranscriptFailure(ctx context.Context, room id.RoomID, eid id.EventID, code string, attempts int) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := s.sendSync(ctx, transcriptType, map[string]any{
		"room_id": room, "event_id": eid, "device_id": s.cfg.DeviceID,
		"error": code, "attempts": attempts, "created_at": time.Now().UnixMilli(),
	}); err != nil {
		s.log.Warn().Err(err).Str("event_id", eid.String()).Msg("cannot publish transcription failure")
	}
}

func (s *Server) transcribe(j *job) (string, string, error) {
	data, err := downloadAudio(j.ctx, s.cli, j.content)
	if err != nil {
		if errors.As(err, new(*opError)) {
			return "", "", err
		}
		return "", "", classifyDownload(err)
	}
	pcm, err := decodePCM(j.ctx, filepath.Join(s.cfg.DataDir, "tmp"), data)
	if err != nil {
		return "", "", err
	}
	var parts []string
	lang := ""
	for _, sp := range splitPCM(pcm) {
		chunk := pcm[sp.start:sp.end]
		text, l, err := s.wy.Transcribe(j.ctx, chunk, lang)
		if err != nil {
			return "", "", temporaryErr(err)
		}
		t := strings.TrimSpace(text)
		if lang == "" {
			lang = l
		}
		if lang == "" && t != "" {
			dctx, cancel := context.WithTimeout(j.ctx, 20*time.Second)
			if d, err := s.tr.Detect(dctx, t); err == nil {
				lang = d
			}
			cancel()
		}
		if t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " "), lang, nil
}

func (s *Server) onSourceRedaction(ctx context.Context, evt *event.Event) {
	target := evt.Redacts
	if target == "" {
		if r := evt.Content.AsRedaction(); r != nil {
			target = r.Redacts
		}
	}
	if target == "" {
		return
	}
	s.mu.Lock()
	if j := s.inflight[target]; j != nil {
		j.cancel()
	}
	s.mu.Unlock()
	room := s.currentRoom()
	ids := s.transcripts.SyncIDs(string(target))
	s.transcripts.Forget(string(target))
	for _, sid := range ids {
		if _, err := s.cli.RedactEvent(ctx, room, id.EventID(sid)); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Warn().Err(err).Str("event_id", sid).Msg("cannot redact transcript")
		}
	}
}
