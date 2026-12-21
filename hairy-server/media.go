package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

func downloadAudio(ctx context.Context, cli *mautrix.Client, c *event.MessageEventContent) ([]byte, error) {
	if c.File != nil {
		uri, err := c.File.URL.Parse()
		if err != nil {
			return nil, permanentErr("failed", err)
		}
		data, err := cli.DownloadBytes(ctx, uri)
		if err != nil {
			return nil, err
		}
		if err := c.File.PrepareForDecryption(); err != nil {
			return nil, permanentErr("failed", err)
		}
		if err := c.File.DecryptInPlace(data); err != nil {
			return nil, permanentErr("failed", fmt.Errorf("decrypt attachment: %w", err))
		}
		return data, nil
	}
	uri, err := c.URL.Parse()
	if err != nil {
		return nil, permanentErr("failed", err)
	}
	return cli.DownloadBytes(ctx, uri)
}

// decodePCM converts any audio to 16 kHz mono s16le. A temp file is used since
// some containers cannot be demuxed from a pipe.
const decodeTimeout = 2 * time.Minute

var errTooLong = errors.New("audio too long")

func decodePCM(ctx context.Context, dir string, data []byte) ([]byte, error) {
	f, err := os.CreateTemp(dir, "audio-*")
	if err != nil {
		return nil, temporaryErr(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, temporaryErr(err)
	}
	f.Close()
	limit := int(maxAudio.Seconds()) + 10
	ctx, cancel := context.WithTimeout(ctx, decodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-i", f.Name(), "-vn",
		"-t", fmt.Sprint(limit), "-f", "s16le", "-ac", "1", "-ar", "16000", "pipe:1")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, permanentErr("unreadable_audio", fmt.Errorf("ffmpeg: %w: %s", err, stderr.String()))
	}
	if out.Len() > int(maxAudio.Seconds())*sampleRate*2 {
		return nil, permanentErr("too_long", fmt.Errorf("%w: longer than %s", errTooLong, maxAudio))
	}
	return out.Bytes(), nil
}
