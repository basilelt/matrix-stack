package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

type Config struct {
	Homeserver      string `json:"homeserver"`
	UserID          string `json:"user_id"`
	AccessToken     string `json:"access_token"`
	DeviceID        string `json:"device_id"`
	RecoveryKeyFile string `json:"recovery_key_file"`
	WyomingAddr     string `json:"wyoming_addr"`
	TranslateURL    string `json:"translate_url"`
	DataDir         string `json:"data_dir"`
	Model           string `json:"model"`
	LogLevel        string `json:"log_level"`
}

func defaultConfig() Config {
	return Config{
		WyomingAddr:  "192.168.1.27:10300",
		TranslateURL: "http://192.168.1.27:10400",
		DataDir:      "/app/data",
		Model:        "large-v3-turbo",
		LogLevel:     "info",
	}
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
		if err == nil {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return cfg, fmt.Errorf("parse %s: %w", path, err)
			}
		}
	}
	env := map[string]*string{
		"HAIRY_HOMESERVER":        &cfg.Homeserver,
		"HAIRY_USER_ID":           &cfg.UserID,
		"HAIRY_ACCESS_TOKEN":      &cfg.AccessToken,
		"HAIRY_DEVICE_ID":         &cfg.DeviceID,
		"HAIRY_RECOVERY_KEY_FILE": &cfg.RecoveryKeyFile,
		"HAIRY_WYOMING_ADDR":      &cfg.WyomingAddr,
		"HAIRY_TRANSLATE_URL":     &cfg.TranslateURL,
		"HAIRY_DATA_DIR":          &cfg.DataDir,
		"HAIRY_MODEL":             &cfg.Model,
		"HAIRY_LOG_LEVEL":         &cfg.LogLevel,
	}
	for k, dst := range env {
		if v := os.Getenv(k); v != "" {
			*dst = v
		}
	}
	cfg.TranslateURL = strings.TrimRight(cfg.TranslateURL, "/")
	return cfg, cfg.validate()
}

func (c Config) validate() error {
	var missing []string
	for name, v := range map[string]string{
		"homeserver": c.Homeserver, "user_id": c.UserID,
		"access_token": c.AccessToken, "device_id": c.DeviceID,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing config: %s", strings.Join(missing, ", "))
	}
	return nil
}
