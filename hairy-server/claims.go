package main

import (
	"sync"
	"time"
)

type claimEntry struct {
	device  string
	expires time.Time
}

type ClaimBook struct {
	mu sync.Mutex
	m  map[string][]claimEntry
}

func NewClaimBook() *ClaimBook { return &ClaimBook{m: map[string][]claimEntry{}} }

// Apply records a claim event sent at ts. A renewal by a device whose previous
// claim was still unexpired at ts keeps its place in the order; ttl <= 0 releases.
func (b *ClaimBook) Apply(eventID, device string, ts time.Time, ttl time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.m[eventID]
	idx := -1
	for i, c := range list {
		if c.device == device {
			idx = i
			break
		}
	}
	if ttl <= 0 {
		if idx >= 0 {
			list = append(list[:idx], list[idx+1:]...)
		}
	} else if idx >= 0 && list[idx].expires.After(ts) {
		list[idx].expires = ts.Add(ttl)
	} else {
		if idx >= 0 {
			list = append(list[:idx], list[idx+1:]...)
		}
		list = append(list, claimEntry{device, ts.Add(ttl)})
	}
	if len(list) == 0 {
		delete(b.m, eventID)
	} else {
		b.m[eventID] = list
	}
}

// Winner is the first unexpired claim in timeline order.
func (b *ClaimBook) Winner(eventID string, now time.Time) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.m[eventID] {
		if c.expires.After(now) {
			return c.device, true
		}
	}
	return "", false
}

func (b *ClaimBook) Clear(eventID string) {
	b.mu.Lock()
	delete(b.m, eventID)
	b.mu.Unlock()
}

func (b *ClaimBook) Prune(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, list := range b.m {
		kept := list[:0]
		for _, c := range list {
			if c.expires.After(now) {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			delete(b.m, id)
		} else {
			b.m[id] = kept
		}
	}
}

type transcriptRec struct {
	createdAt int64
	syncID    string
}

type transcriptState struct {
	live  *transcriptRec
	tomb  int64
	hasTb bool
	ids   map[string]bool
}

type TranscriptBook struct {
	mu sync.Mutex
	m  map[string]*transcriptState
}

func NewTranscriptBook() *TranscriptBook { return &TranscriptBook{m: map[string]*transcriptState{}} }

func (b *TranscriptBook) state(eventID string) *transcriptState {
	s := b.m[eventID]
	if s == nil {
		s = &transcriptState{ids: map[string]bool{}}
		b.m[eventID] = s
	}
	return s
}

// Apply registers a transcript (or tombstone) event. The newest created_at
// wins and a tombstone removes every transcript not newer than it.
func (b *TranscriptBook) Apply(eventID, syncID string, createdAt int64, deleted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.state(eventID)
	if deleted {
		if !s.hasTb || createdAt > s.tomb {
			s.tomb, s.hasTb = createdAt, true
		}
		if s.live != nil && s.live.createdAt <= s.tomb {
			s.live = nil
		}
		return
	}
	if syncID != "" {
		s.ids[syncID] = true
	}
	if s.hasTb && createdAt <= s.tomb {
		return
	}
	if s.live == nil || createdAt >= s.live.createdAt {
		s.live = &transcriptRec{createdAt, syncID}
	}
}

// Has reports a live (not tombstoned) transcript.
func (b *TranscriptBook) Has(eventID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[eventID]
	return s != nil && s.live != nil
}

// Seen reports any transcript or tombstone, live or not.
func (b *TranscriptBook) Seen(eventID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[eventID]
	return s != nil && (s.live != nil || s.hasTb || len(s.ids) > 0)
}

func (b *TranscriptBook) SyncIDs(eventID string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	if s := b.m[eventID]; s != nil {
		for id := range s.ids {
			out = append(out, id)
		}
	}
	return out
}

func (b *TranscriptBook) Forget(eventID string) {
	b.mu.Lock()
	delete(b.m, eventID)
	b.mu.Unlock()
}

// RemoveSyncEvent drops a transcript event that was redacted.
func (b *TranscriptBook) RemoveSyncEvent(syncID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.m {
		if s.ids[syncID] {
			delete(s.ids, syncID)
			if s.live != nil && s.live.syncID == syncID {
				s.live = nil
			}
		}
	}
}
