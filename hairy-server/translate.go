package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var errUnsupportedLanguage = errors.New("unsupported_language")

type Translator struct {
	BaseURL string
	HTTP    *http.Client
}

func NewTranslator(base string) *Translator {
	return &Translator{BaseURL: base, HTTP: &http.Client{Timeout: 2 * time.Minute}}
}

func (t *Translator) Languages(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.BaseURL+"/languages", nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("languages: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return parseLanguages(raw)
}

func parseLanguages(raw []byte) ([]string, error) {
	var wrapped struct {
		Languages []string `json:"languages"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Languages) > 0 {
		return wrapped.Languages, nil
	}
	var objs []struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(raw, &objs); err == nil {
		var out []string
		for _, o := range objs {
			if o.Code != "" {
				out = append(out, o.Code)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	var strs []string
	if err := json.Unmarshal(raw, &strs); err != nil {
		return nil, fmt.Errorf("unrecognised /languages response")
	}
	return strs, nil
}

func (t *Translator) Translate(ctx context.Context, text, target, format string) (string, string, error) {
	body, _ := json.Marshal(map[string]any{
		"q": []string{text}, "source": "auto", "target": target, "format": format,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.BaseURL+"/translate", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return "", "", temporaryErr(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error == "unsupported_language" {
			return "", "", errUnsupportedLanguage
		}
	}
	if resp.StatusCode != 200 {
		err := fmt.Errorf("translate: status %d", resp.StatusCode)
		if temporaryStatus(resp.StatusCode) {
			return "", "", temporaryErr(err)
		}
		return "", "", err
	}
	var out struct {
		Translations []string `json:"translations"`
		Source       string   `json:"source"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Translations) != 1 {
		return "", "", fmt.Errorf("translate: bad response")
	}
	return out.Translations[0], out.Source, nil
}

var mxReply = regexp.MustCompile(`(?is)^\s*<mx-reply>.*?</mx-reply>`)

func stripReplyHTML(s string) string { return mxReply.ReplaceAllString(s, "") }

// stripReplyText removes the leading "> " quote lines (and the blank line after
// them) that older clients prepend to replies.
func stripReplyText(s string) string {
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], "> ") {
		i++
	}
	if i == 0 || i >= len(lines) || strings.TrimSpace(lines[i]) != "" {
		return s
	}
	return strings.Join(lines[i+1:], "\n")
}

// Detect guesses the language of a text through the translation API, for
// Whisper servers that do not report the language they detected.
func (t *Translator) Detect(ctx context.Context, text string) (string, error) {
	_, src, err := t.Translate(ctx, text, "en", "text")
	if err != nil {
		return "", err
	}
	base, _, _ := strings.Cut(src, "-")
	return base, nil
}
