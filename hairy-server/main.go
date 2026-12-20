package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/rs/zerolog"
)

func main() {
	path := flag.String("config", "/app/config.json", "path to config.json")
	flag.Parse()
	cfg, err := loadConfig(*path)
	if err != nil {
		l := zerolog.New(os.Stderr)
		l.Fatal().Err(err).Msg("invalid configuration")
	}
	lvl, err := zerolog.ParseLevel(cfg.LogLevel)
	if err != nil {
		lvl = zerolog.InfoLevel
	}
	log := zerolog.New(os.Stdout).Level(lvl).With().Timestamp().Str("svc", "hairy-server").Logger()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := NewServer(cfg, log).Run(ctx); err != nil {
		log.Fatal().Err(err).Msg("fatal")
	}
}
