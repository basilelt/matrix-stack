package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type job struct {
	roomID   id.RoomID
	eventID  id.EventID
	content  *event.MessageEventContent
	ttl      time.Duration
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	claimed  bool
	finished sync.Once
}

func (j *job) finish() { j.finished.Do(func() { close(j.done) }) }

type trJob struct {
	req    requestContent
	reqEvt id.EventID
}

type Server struct {
	cfg    Config
	log    zerolog.Logger
	cli    *mautrix.Client
	helper *cryptohelper.CryptoHelper
	mach   *crypto.OlmMachine
	db     *dbutil.Database
	userID id.UserID
	root   context.Context

	wy *Wyoming
	tr *Translator

	claims      *ClaimBook
	transcripts *TranscriptBook

	mu       sync.Mutex
	syncRoom id.RoomID
	ready    bool
	inflight map[id.EventID]*job
	seenReq  map[id.EventID]bool
	echoes   map[string]chan struct{}

	txDelays  []time.Duration
	trDelays  []time.Duration
	heartbeat time.Duration
	txq       chan *job
	trq       chan *trJob
	wg        sync.WaitGroup

	backupMu      sync.Mutex
	backupKey     *backup.MegolmBackupKey
	backupVersion id.KeyBackupVersion

	advMu     sync.Mutex
	lastAdv   string
	updatedAt int64
}

func NewServer(cfg Config, log zerolog.Logger) *Server {
	return &Server{
		cfg: cfg, log: log, userID: id.UserID(cfg.UserID),
		wy:          &Wyoming{Addr: cfg.WyomingAddr},
		tr:          NewTranslator(cfg.TranslateURL),
		claims:      NewClaimBook(),
		transcripts: NewTranscriptBook(),
		inflight:    map[id.EventID]*job{},
		seenReq:     map[id.EventID]bool{},
		echoes:      map[string]chan struct{}{},
		txDelays:    defaultTranscribeDelays,
		trDelays:    defaultTranslateDelays,
		heartbeat:   time.Minute,
		txq:         make(chan *job, 4096),
		trq:         make(chan *trJob, 4096),
	}
}

func (s *Server) Run(ctx context.Context) error {
	s.root = ctx
	if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "tmp"), 0o700); err != nil {
		return err
	}
	cli, err := mautrix.NewClient(s.cfg.Homeserver, s.userID, s.cfg.AccessToken)
	if err != nil {
		return err
	}
	cli.DeviceID = id.DeviceID(s.cfg.DeviceID)
	cli.Log = s.log
	s.cli = cli
	who, err := cli.Whoami(ctx)
	if err != nil {
		return fmt.Errorf("whoami: %w", err)
	}
	if who.UserID != s.userID || (who.DeviceID != "" && who.DeviceID != cli.DeviceID) {
		return fmt.Errorf("token belongs to %s/%s, config says %s/%s", who.UserID, who.DeviceID, s.userID, cli.DeviceID)
	}

	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.FilterJSON = &mautrix.Filter{
		Presence: &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		Room: &mautrix.RoomFilter{
			Ephemeral: &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
			State:     &mautrix.FilterPart{LazyLoadMembers: true},
			Timeline:  &mautrix.FilterPart{Limit: 20},
		},
	}

	pickle, err := loadPickleKey(s.cfg.DataDir)
	if err != nil {
		return err
	}
	s.db, err = openDB(s.cfg.DataDir)
	if err != nil {
		return err
	}
	s.helper, err = cryptohelper.NewCryptoHelper(cli, pickle, s.db)
	if err != nil {
		return err
	}
	s.helper.DecryptErrorCallback = func(evt *event.Event, err error) {
		s.log.Warn().Err(err).Str("event_id", evt.ID.String()).Str("room_id", evt.RoomID.String()).Msg("cannot decrypt event")
	}
	if err := s.helper.Init(ctx); err != nil {
		return fmt.Errorf("crypto init: %w", err)
	}
	cli.Crypto = s.helper
	s.mach = s.helper.Machine()
	defer s.helper.Close()

	s.verifyAndLoadBackup(ctx)

	syncer.OnEvent(s.onEvent)

	syncCtx, stopSync := context.WithCancel(ctx)
	syncDone := make(chan error, 1)
	go func() { syncDone <- cli.SyncWithContext(syncCtx) }()

	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.transcribeWorker(ctx) }()
	go func() { defer s.wg.Done(); s.translateWorker(ctx) }()

	if err := s.startSyncRoom(ctx); err != nil {
		stopSync()
		<-syncDone
		return fmt.Errorf("sync room: %w", err)
	}
	s.advertise(ctx)
	go s.advertiseLoop(ctx)
	s.log.Info().Str("user_id", s.userID.String()).Str("device_id", s.cfg.DeviceID).Msg("hairy-server running")

	var syncErr error
	select {
	case <-ctx.Done():
	case syncErr = <-syncDone:
		if syncErr != nil && !errors.Is(syncErr, context.Canceled) {
			s.log.Error().Err(syncErr).Msg("sync stopped")
		}
	}
	stopSync()
	s.shutdown()
	if syncErr != nil && !errors.Is(syncErr, context.Canceled) {
		return syncErr
	}
	return nil
}

func (s *Server) shutdown() {
	s.log.Info().Msg("shutting down")
	s.mu.Lock()
	var held []*job
	for _, j := range s.inflight {
		j.cancel()
		if j.claimed {
			held = append(held, j)
		}
	}
	s.mu.Unlock()
	rctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, j := range held {
		s.release(rctx, j.eventID)
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.log.Warn().Msg("workers did not stop in time")
	}
}

func (s *Server) currentRoom() id.RoomID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.syncRoom
}

func (s *Server) onEvent(ctx context.Context, evt *event.Event) {
	if evt.Type.Type == pointerType && evt.RoomID == "" {
		s.mu.Lock()
		ready := s.ready
		s.mu.Unlock()
		if ready {
			go s.followPointer(ctx)
		}
		return
	}
	since, _ := ctx.Value(mautrix.SyncTokenContextKey).(string)
	live := since != ""
	syncRoom := s.currentRoom()
	if evt.RoomID != "" && evt.RoomID == syncRoom {
		s.onSyncRoomEvent(ctx, evt, live)
		return
	}
	switch evt.Type {
	case event.EventMessage:
		if !live || time.Since(time.UnixMilli(evt.Timestamp)) > maxEventAge {
			return
		}
		c := evt.Content.AsMessage()
		if c == nil || c.MsgType != event.MsgAudio {
			return
		}
		s.consider(evt.RoomID, evt.ID, c, true)
	case event.EventRedaction:
		s.onSourceRedaction(ctx, evt)
	}
}
