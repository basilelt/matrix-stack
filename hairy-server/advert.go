package main

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

func (s *Server) advertise(ctx context.Context) {
	langs, err := s.tr.Languages(ctx)
	if err != nil {
		s.log.Warn().Err(err).Msg("translation API unavailable, translation not advertised")
	}
	slices.Sort(langs)
	if langs == nil {
		langs = []string{}
	}
	content := map[string]any{
		"device_id":  s.cfg.DeviceID,
		"transcribe": s.wy.Reachable(ctx),
		"translate":  err == nil && len(langs) > 0,
		"languages":  langs,
		"model":      s.cfg.Model,
	}
	key, _ := json.Marshal(content)
	s.advMu.Lock()
	defer s.advMu.Unlock()
	now := time.Now().UnixMilli()
	changed := string(key) != s.lastAdv
	if changed {
		s.updatedAt = now
	}
	content["updated_at"] = s.updatedAt
	content["alive_at"] = now
	if err := s.cli.SetAccountData(ctx, serverType, content); err != nil {
		s.log.Warn().Err(err).Msg("cannot write server account data")
		return
	}
	s.lastAdv = string(key)
	if !changed {
		return
	}
	s.log.Info().Bool("transcribe", content["transcribe"].(bool)).Bool("translate", content["translate"].(bool)).Int("languages", len(langs)).Msg("server capabilities advertised")
}

func (s *Server) advertiseLoop(ctx context.Context) {
	t := time.NewTicker(s.heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.advertise(ctx)
		}
	}
}
