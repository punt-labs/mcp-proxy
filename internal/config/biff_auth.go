package config

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	daemonNonceShape = regexp.MustCompile(`^[0-9a-f]{32}$`)
	bindingShape     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

func randomHex() string {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

// biff.wire.frame_proof.Handshake uses the ASCII token and nonce strings
// directly, without base64 or hex decoding.
func (b Biff) mac(label, first, second string) string {
	h := hmac.New(sha256.New, []byte(b.token))
	_, _ = h.Write([]byte(label + first + second))
	return hex.EncodeToString(h.Sum(nil))
}

const biffAuthTimeout = 5 * time.Second

var biffClient = http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Health verifies the listener before probing liveness. No client proof,
// bearer or session is needed for the daemon's public health endpoint.
func (b Biff) Health(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, biffAuthTimeout)
	defer cancel()
	if _, _, err := b.challenge(ctx); err != nil {
		return fmt.Errorf("verifying Biff daemon: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", b.port), nil)
	if err != nil {
		return fmt.Errorf("building health request: %w", err)
	}
	req.Header.Set("X-Request-ID", randomHex())
	resp, err := biffClient.Do(req)
	if err != nil {
		return fmt.Errorf("checking Biff health: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("checking Biff health: HTTP status %d", resp.StatusCode)
	}
	return nil
}

func (b Biff) challenge(ctx context.Context) (string, string, error) {
	client := randomHex()
	proof, err := b.authPost(ctx, "challenge", map[string]string{"client_nonce": client})
	if err != nil {
		return "", "", fmt.Errorf("challenging daemon: %w", err)
	}
	daemon := proof["daemon_nonce"]
	// The daemon takes the port from its socket, not from the HTTP Host header.
	scoped := fmt.Sprintf("127.0.0.1:%d:%s", b.port, client)
	if !daemonNonceShape.MatchString(daemon) || !hmac.Equal([]byte(proof["mac"]), []byte(b.mac("biffd-daemon-v1", scoped, daemon))) {
		return "", "", errors.New("invalid Biff daemon proof")
	}
	return client, daemon, nil
}

func (b Biff) bind(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, biffAuthTimeout)
	defer cancel()
	client, daemon, err := b.challenge(ctx)
	if err != nil {
		return "", fmt.Errorf("verifying Biff daemon: %w", err)
	}
	result, err := b.authPost(ctx, "bind", map[string]string{"daemon_nonce": daemon, "mac": b.mac("biffd-client-v1", daemon, client)})
	if err != nil {
		return "", fmt.Errorf("obtaining binding: %w", err)
	}
	binding := result["binding"]
	if !bindingShape.MatchString(binding) || strings.Contains(binding, b.token) {
		return "", errors.New("invalid Biff binding")
	}
	return binding, nil
}

func (b Biff) authPost(ctx context.Context, action string, fields map[string]string) (map[string]string, error) {
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encoding auth request: %w", err)
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/auth/%s", b.port, action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building auth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", randomHex())
	resp, err := biffClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("posting auth request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("auth request: HTTP status %d", resp.StatusCode)
	}
	const maxResponse = 4096
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("reading auth response: %w", err)
	}
	var result map[string]string
	if len(data) > maxResponse || json.Unmarshal(data, &result) != nil {
		return nil, errors.New("invalid Biff auth response")
	}
	return result, nil
}
