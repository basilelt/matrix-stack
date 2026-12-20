package main

import (
	"context"
	"errors"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func (s *Server) onTranslationRequest(evt *event.Event) {
	var rc requestContent
	if decodeContent(evt, &rc) != nil || rc.RoomID == "" || rc.EventID == "" || rc.Target == "" {
		return
	}
	if time.Since(time.UnixMilli(evt.Timestamp)) > maxRequestAge {
		return
	}
	s.mu.Lock()
	dup := s.seenReq[evt.ID]
	s.seenReq[evt.ID] = true
	s.mu.Unlock()
	if dup {
		return
	}
	select {
	case s.trq <- &trJob{req: rc, reqEvt: evt.ID}:
	default:
		s.log.Warn().Msg("translation queue full, request dropped")
	}
}

func (s *Server) translateWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.trq:
			s.runTranslation(ctx, j)
		}
	}
}

func (s *Server) runTranslation(ctx context.Context, j *trJob) {
	rc := j.req
	out := map[string]any{
		"room_id": rc.RoomID, "event_id": rc.EventID, "target": rc.Target,
		"device_id": s.cfg.DeviceID, "request_id": rc.RequestID,
	}
	if rc.EditEventID != "" {
		out["edit_event_id"] = rc.EditEventID
	}
	log := s.log.With().Str("event_id", rc.EventID).Str("target", rc.Target).Logger()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	res, code := s.translate(ctx, rc)
	if code != "" {
		log.Info().Str("error", code).Msg("translation failed")
		out["error"] = code
	} else {
		for k, v := range res {
			out[k] = v
		}
	}
	out["created_at"] = time.Now().UnixMilli()
	if _, err := s.sendSync(ctx, translationType, out); err != nil {
		log.Warn().Err(err).Msg("cannot publish translation")
		return
	}
	if code == "" {
		log.Info().Msg("translation published")
	}
}

func (s *Server) translate(ctx context.Context, rc requestContent) (map[string]any, string) {
	room, eid := id.RoomID(rc.RoomID), id.EventID(rc.EventID)
	src, err := s.fetchEvent(ctx, room, eid)
	if err != nil {
		if errors.Is(err, mautrix.MNotFound) {
			return nil, "not_found"
		}
		s.log.Warn().Err(err).Str("event_id", rc.EventID).Msg("cannot read the message to translate")
		return nil, "failed"
	}
	var sc msgContent
	if decodeContent(src, &sc) != nil {
		return nil, "failed"
	}
	body, format, formatted := sc.Body, sc.Format, sc.FormattedBody
	isReply := sc.RelatesTo.InReplyTo != nil
	if sc.RelatesTo.RelType == "m.replace" && sc.NewContent != nil {
		body, format, formatted = sc.NewContent.Body, sc.NewContent.Format, sc.NewContent.FormattedBody
		isReply = false
	}
	if rc.EditEventID != "" {
		edit, err := s.fetchEvent(ctx, room, id.EventID(rc.EditEventID))
		if err != nil {
			if errors.Is(err, mautrix.MNotFound) {
				return nil, "not_found"
			}
			return nil, "failed"
		}
		var ec msgContent
		if decodeContent(edit, &ec) != nil || ec.NewContent == nil ||
			ec.RelatesTo.RelType != "m.replace" || ec.RelatesTo.EventID != rc.EventID || edit.Sender != src.Sender {
			return nil, "not_found"
		}
		body, format, formatted = ec.NewContent.Body, ec.NewContent.Format, ec.NewContent.FormattedBody
		isReply = false
	}
	if isReply {
		body = stripReplyText(body)
	}
	hasHTML := format == htmlFormat && formatted != ""
	if hasHTML {
		formatted = stripReplyHTML(formatted)
	}
	if body == "" && !hasHTML {
		return nil, "failed"
	}
	var text, html, source string
	if body != "" {
		text, source, err = s.tr.Translate(ctx, body, rc.Target, "text")
		if err != nil {
			return nil, s.translateError(err)
		}
	}
	if hasHTML {
		var src string
		html, src, err = s.tr.Translate(ctx, formatted, rc.Target, "html")
		if err != nil {
			return nil, s.translateError(err)
		}
		if source == "" {
			source = src
		}
	}
	if source == rc.Target {
		text, html = body, formatted
		if !hasHTML {
			html = ""
		}
	}
	res := map[string]any{"source": source, "text": text}
	if hasHTML {
		res["html"] = html
	}
	return res, ""
}

func (s *Server) translateError(err error) string {
	if errors.Is(err, errUnsupportedLanguage) {
		return "unsupported_language"
	}
	s.log.Warn().Err(err).Msg("translation backend error")
	return "failed"
}
