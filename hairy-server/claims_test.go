package main

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestClaimFirstUnexpiredWins(t *testing.T) {
	b := NewClaimBook()
	b.Apply("$e", "A", t0, time.Minute)
	b.Apply("$e", "B", t0.Add(time.Second), 5*time.Minute)
	if w, _ := b.Winner("$e", t0.Add(2*time.Second)); w != "A" {
		t.Fatalf("winner %q", w)
	}
	if w, _ := b.Winner("$e", t0.Add(90*time.Second)); w != "B" {
		t.Fatalf("after A expires, winner %q", w)
	}
	if _, ok := b.Winner("$e", t0.Add(10*time.Minute)); ok {
		t.Fatal("everything expired")
	}
}

func TestClaimRenewalKeepsPlace(t *testing.T) {
	b := NewClaimBook()
	b.Apply("$e", "A", t0, time.Minute)
	b.Apply("$e", "B", t0.Add(time.Second), time.Minute)
	b.Apply("$e", "A", t0.Add(30*time.Second), time.Minute)
	if w, _ := b.Winner("$e", t0.Add(80*time.Second)); w != "A" {
		t.Fatalf("renewed claim lost its place: %q", w)
	}
}

func TestClaimRenewalAfterExpiryGoesLast(t *testing.T) {
	b := NewClaimBook()
	b.Apply("$e", "A", t0, time.Minute)
	b.Apply("$e", "B", t0.Add(time.Minute), 10*time.Minute)
	b.Apply("$e", "A", t0.Add(2*time.Minute), time.Minute)
	if w, _ := b.Winner("$e", t0.Add(150*time.Second)); w != "B" {
		t.Fatalf("winner %q", w)
	}
}

func TestClaimRelease(t *testing.T) {
	b := NewClaimBook()
	b.Apply("$e", "A", t0, time.Minute)
	b.Apply("$e", "B", t0, time.Minute)
	b.Apply("$e", "A", t0.Add(time.Second), 0)
	if w, _ := b.Winner("$e", t0.Add(2*time.Second)); w != "B" {
		t.Fatalf("winner %q", w)
	}
	b.Clear("$e")
	if _, ok := b.Winner("$e", t0); ok {
		t.Fatal("clear")
	}
}

func TestTranscriptBook(t *testing.T) {
	b := NewTranscriptBook()
	if b.Seen("$v") || b.Has("$v") {
		t.Fatal("empty")
	}
	b.Apply("$v", "$s1", 100, false)
	b.Apply("$v", "$s2", 200, false)
	b.Apply("$v", "$s0", 50, false)
	if !b.Has("$v") || len(b.SyncIDs("$v")) != 3 {
		t.Fatal("transcripts")
	}
	b.Apply("$v", "$t", 150, true)
	if !b.Has("$v") {
		t.Fatal("newer transcript survives older tombstone")
	}
	b.Apply("$v", "$t2", 300, true)
	if b.Has("$v") || !b.Seen("$v") {
		t.Fatal("tombstone removes transcripts")
	}
	b.Apply("$v", "$s3", 250, false)
	if b.Has("$v") {
		t.Fatal("transcript older than tombstone stays dead")
	}
	b.Apply("$v", "$s4", 400, false)
	if !b.Has("$v") {
		t.Fatal("transcript after tombstone is live")
	}
	b.RemoveSyncEvent("$s4")
	if b.Has("$v") {
		t.Fatal("redacted")
	}
}
