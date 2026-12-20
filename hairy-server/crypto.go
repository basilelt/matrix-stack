package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/util/dbutil"
	_ "modernc.org/sqlite"

	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func openDB(dir string) (*dbutil.Database, error) {
	path := filepath.Join(dir, "hairy-server.db")
	dsn := "file:" + path + "?_txlock=immediate&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)"
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	return dbutil.NewWithDB(raw, "sqlite3")
}

func loadPickleKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, "pickle.key")
	if b, err := os.ReadFile(path); err == nil {
		return []byte(strings.TrimSpace(string(b))), nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	key := hex.EncodeToString(raw)
	return []byte(key), os.WriteFile(path, []byte(key), 0o600)
}

func readRecoveryKey(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", errors.New("recovery key file is empty")
	}
	return k, nil
}

// verifyAndLoadBackup cross-signs this device with the self-signing key from
// SSSS and keeps the key backup decryption key for on-demand session fetches.
func (s *Server) verifyAndLoadBackup(ctx context.Context) {
	if s.cfg.RecoveryKeyFile == "" {
		s.log.Warn().Msg("no recovery key configured: this device stays unverified, other clients will not share room keys with it and old messages cannot be decrypted from the key backup")
		return
	}
	rk, err := readRecoveryKey(s.cfg.RecoveryKeyFile)
	if err != nil {
		s.log.Warn().Err(err).Msg("cannot read the recovery key: running unverified")
		return
	}
	if err := s.mach.VerifyWithRecoveryKey(ctx, rk); err != nil {
		s.log.Warn().Err(err).Msg("verification with the recovery key failed: running unverified")
	} else {
		s.log.Info().Msg("device cross-signed with the recovery key")
	}
	keyID, keyData, err := s.mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		s.log.Warn().Err(err).Msg("no secret storage: key backup unavailable")
		return
	}
	key, err := keyData.VerifyRecoveryKey(keyID, rk)
	if err != nil {
		s.log.Warn().Err(err).Msg("recovery key does not match secret storage: key backup unavailable")
		return
	}
	raw, err := s.mach.SSSS.GetDecryptedAccountData(ctx, event.AccountDataMegolmBackupKey, key)
	if err != nil {
		s.log.Warn().Err(err).Msg("no key backup secret in secret storage")
		return
	}
	bk, err := backup.MegolmBackupKeyFromBytes(raw)
	if err != nil {
		s.log.Warn().Err(err).Msg("invalid key backup secret")
		return
	}
	s.backupMu.Lock()
	s.backupKey = bk
	s.backupMu.Unlock()
	go func() {
		version, err := s.mach.DownloadAndStoreLatestKeyBackup(ctx, bk)
		if err != nil {
			s.log.Warn().Err(err).Msg("loading the key backup failed")
			return
		}
		s.backupMu.Lock()
		s.backupVersion = version
		s.backupMu.Unlock()
		s.log.Info().Str("version", string(version)).Msg("key backup loaded")
	}()
}

func (s *Server) fetchBackupSession(ctx context.Context, roomID id.RoomID, sessionID id.SessionID) bool {
	s.backupMu.Lock()
	bk := s.backupKey
	s.backupMu.Unlock()
	if bk == nil {
		return false
	}
	info, err := s.mach.GetAndVerifyLatestKeyBackupVersion(ctx, bk)
	if err != nil || info == nil {
		return false
	}
	resp, err := s.cli.GetKeyBackupForRoomAndSession(ctx, info.Version, roomID, sessionID)
	if err != nil {
		return false
	}
	data, err := resp.SessionData.Decrypt(bk)
	if err != nil {
		return false
	}
	_, err = s.mach.ImportRoomKeyFromBackup(ctx, info.Version, roomID, sessionID, data)
	return err == nil
}

// decryptEvent decrypts an encrypted room event, trying the key backup once
// when the session is missing.
func (s *Server) decryptEvent(ctx context.Context, evt *event.Event) (*event.Event, error) {
	if evt.Type != event.EventEncrypted {
		return evt, nil
	}
	if err := evt.Content.ParseRaw(evt.Type); err != nil && evt.Content.AsEncrypted() == nil {
		return nil, err
	}
	dec, err := s.mach.DecryptMegolmEvent(ctx, evt)
	if err == nil {
		return dec, nil
	}
	enc := evt.Content.AsEncrypted()
	if enc != nil && s.fetchBackupSession(ctx, evt.RoomID, enc.SessionID) {
		return s.mach.DecryptMegolmEvent(ctx, evt)
	}
	return nil, fmt.Errorf("decrypt: %w", err)
}
