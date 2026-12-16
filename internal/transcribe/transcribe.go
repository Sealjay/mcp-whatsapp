// Package transcribe talks to a speech-to-text service that exposes the
// OpenAI-compatible POST /v1/audio/transcriptions endpoint (a local
// whisper.cpp or faster-whisper server, LocalAI, or a hosted API).
//
// The feature is opt-in: it is disabled unless WHATSAPP_MCP_TRANSCRIBE_URL is
// set. To keep audio from leaving the machine by accident, a URL whose host is
// not loopback is refused unless WHATSAPP_MCP_TRANSCRIBE_ALLOW_REMOTE=1.
package transcribe

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMaxSeconds = 600
	defaultTimeout    = 5 * time.Minute
	maxAudioBytes     = 40 << 20 // refuse to upload more than 40 MiB
	maxResponseBytes  = 1 << 20  // a transcript larger than 1 MiB is not plausible
)

// Config is the transcription configuration, read from the environment.
type Config struct {
	URL         string // base URL of the service, e.g. http://127.0.0.1:9000
	Model       string // optional model name sent to the service
	Language    string // optional default language (ISO 639-1); empty = autodetect
	Token       string // optional bearer token for the service
	MaxSeconds  int    // refuse audio longer than this (default 600)
	AllowRemote bool   // permit a non-loopback URL
	Timeout     time.Duration
}

// ConfigFromEnv reads the WHATSAPP_MCP_TRANSCRIBE_* variables.
func ConfigFromEnv() Config {
	c := Config{
		URL:         strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TRANSCRIBE_URL")),
		Model:       strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TRANSCRIBE_MODEL")),
		Language:    strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TRANSCRIBE_LANGUAGE")),
		Token:       os.Getenv("WHATSAPP_MCP_TRANSCRIBE_TOKEN"),
		MaxSeconds:  defaultMaxSeconds,
		AllowRemote: os.Getenv("WHATSAPP_MCP_TRANSCRIBE_ALLOW_REMOTE") == "1",
		Timeout:     defaultTimeout,
	}
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TRANSCRIBE_MAX_SECONDS"))); err == nil && v > 0 {
		c.MaxSeconds = v
	}
	return c
}

// Enabled reports whether a service URL is configured.
func (c Config) Enabled() bool { return c.URL != "" }

// endpoint validates the configuration and returns the full request URL.
func (c Config) endpoint() (string, error) {
	if !c.Enabled() {
		return "", ErrNotConfigured
	}
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("transcription: WHATSAPP_MCP_TRANSCRIBE_URL must be an http(s) URL, got %q", c.URL)
	}
	if !c.AllowRemote && !security.IsLoopbackHost(u.Hostname()) {
		return "", fmt.Errorf("transcription: refusing %q: audio would leave this machine; set WHATSAPP_MCP_TRANSCRIBE_ALLOW_REMOTE=1 to allow a non-loopback service", u.Hostname())
	}
	if u.Scheme != "https" && !security.IsLoopbackHost(u.Hostname()) {
		return "", errors.New("transcription: non-loopback services require HTTPS to protect audio and credentials")
	}
	base := strings.TrimRight(u.String(), "/")
	if !strings.HasSuffix(base, "/audio/transcriptions") {
		base = strings.TrimSuffix(base, "/v1") + "/v1/audio/transcriptions"
	}
	return base, nil
}

// ErrNotConfigured is returned when no service URL is set.
var ErrNotConfigured = errors.New("transcription is not configured: set WHATSAPP_MCP_TRANSCRIBE_URL to an OpenAI-compatible speech-to-text service")

// Result is a transcription.
type Result struct {
	Text     string  `json:"text"`
	Language string  `json:"language,omitempty"`
	Duration float64 `json:"duration_seconds,omitempty"`
}

// ReadAudio reads at most the configured maximum payload plus one byte.
func ReadAudio(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxAudioBytes {
		return nil, errors.New("transcription requires a regular audio file of at most 40 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAudioBytes+1))
	if len(data) > maxAudioBytes {
		return nil, errors.New("transcription audio exceeds 40 MiB")
	}
	return data, err
}

// Transcribe uploads the already measured audio bytes to the service. language overrides
// the configured default when non-empty.
func Transcribe(ctx context.Context, cfg Config, name string, data []byte, language string) (Result, error) {
	endpoint, err := cfg.endpoint()
	if err != nil {
		return Result{}, err
	}
	if len(data) > maxAudioBytes {
		return Result{}, errors.New("transcription audio exceeds 40 MiB")
	}
	if len(data) == 0 {
		return Result{}, errors.New("transcription: audio file is empty")
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filepath.Base(name))
	if err != nil {
		return Result{}, err
	}
	if _, err := fw.Write(data); err != nil {
		return Result{}, err
	}
	fields := map[string]string{"response_format": "verbose_json"}
	if cfg.Model != "" {
		fields["model"] = cfg.Model
	}
	if lang := firstNonEmpty(language, cfg.Language); lang != "" {
		fields["language"] = lang
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return Result{}, err
		}
	}
	if err := mw.Close(); err != nil {
		return Result{}, err
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}

	httpClient := transcriptionClient(req.URL, cfg.AllowRemote)
	defer httpClient.CloseIdleConnections()
	return sendRequest(httpClient, req)
}

func transcriptionClient(u *url.URL, allowRemote bool) *http.Client {
	// An operator can opt into a private LAN transcription service over TLS.
	// Even with that opt-in a URL declared local must actually dial loopback.
	remote := allowRemote && u.Scheme == "https" && !security.IsLoopbackHost(u.Hostname())
	return &http.Client{CheckRedirect: security.RejectRedirect, Transport: security.NewSafeHTTPTransport(func(ip netip.Addr) bool {
		if remote {
			return ip.IsPrivate() || security.IsPublicAddr(ip)
		}
		return ip.IsLoopback()
	})}
}

func sendRequest(httpClient *http.Client, req *http.Request) (Result, error) {
	resp, err := httpClient.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("transcription: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return Result{}, fmt.Errorf("transcription: service returned %s; redirects are not allowed; configure the endpoint directly", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("transcription: read response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return Result{}, errors.New("transcription: response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("transcription: service returned %s: %s", resp.Status, snippet(raw))
	}
	var out struct {
		Text     *string `json:"text"`
		Language string  `json:"language"`
		Duration float64 `json:"duration"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Result{}, fmt.Errorf("transcription: unexpected response: %w", err)
	}
	if out.Text == nil {
		return Result{}, errors.New("transcription: unexpected response: missing text")
	}
	return Result{Text: strings.TrimSpace(*out.Text), Language: out.Language, Duration: out.Duration}, nil
}

// MaxSecondsOrDefault returns the configured limit.
func (c Config) MaxSecondsOrDefault() int {
	if c.MaxSeconds > 0 {
		return c.MaxSeconds
	}
	return defaultMaxSeconds
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
