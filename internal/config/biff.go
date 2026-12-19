package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/punt-labs/mcp-proxy/internal/session"
)

var biffTokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Biff holds the local daemon address and credentials together. Neither
// the TOML profile nor the command line can supply a destination here.
type Biff struct {
	port  uint64
	token string
	cwd   string
}

// LoadBiff follows biff.wire.RunDir's private directory and token contract.
func LoadBiff() (Biff, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Biff{}, fmt.Errorf("locating Biff home: %w", err)
	}
	dir, err := os.OpenRoot(filepath.Join(home, ".punt-labs", "biff", "run"))
	if err != nil {
		return Biff{}, fmt.Errorf("opening Biff run directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat(".")
	if err != nil {
		return Biff{}, fmt.Errorf("checking Biff directory: %w", err)
	}
	if !private(info, 0o700) {
		return Biff{}, errors.New("insecure Biff run directory")
	}
	token, err := readBiffFile(dir, "serve.token")
	if err != nil {
		return Biff{}, fmt.Errorf("loading Biff token: %w", err)
	}
	if !biffTokenShape.MatchString(token) {
		return Biff{}, errors.New("invalid Biff token")
	}
	text, err := readBiffFile(dir, "serve.port")
	if errors.Is(err, os.ErrNotExist) {
		text = "8424"
	} else if err != nil {
		return Biff{}, fmt.Errorf("loading Biff port: %w", err)
	}
	port, err := strconv.ParseUint(text, 10, 16)
	if err != nil || port == 0 {
		return Biff{}, errors.New("invalid Biff port")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return Biff{}, fmt.Errorf("resolving Biff working directory: %w", err)
	}
	return Biff{port: port, token: token, cwd: cwd}, nil
}

func private(info os.FileInfo, allowed os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid() && info.Mode().Perm()&^allowed == 0
}

func readBiffFile(dir *os.Root, name string) (string, error) {
	// Check the opened file so a replacement cannot change what we read.
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("opening %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", name, err)
	}
	if !info.Mode().IsRegular() || !private(info, 0o600) || info.Size() > 256 {
		return "", fmt.Errorf("insecure or invalid Biff file %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	if len(data) > 256 {
		return "", fmt.Errorf("oversized Biff file %s", name)
	}
	return strings.TrimSpace(string(data)), nil
}

// MCPURL returns the loopback upgrade endpoint.
func (b Biff) MCPURL() string { return fmt.Sprintf("ws://127.0.0.1:%d/mcp", b.port) }

// HooksURL returns the loopback hook endpoint prefix.
func (b Biff) HooksURL() string { return fmt.Sprintf("http://127.0.0.1:%d/hooks/", b.port) }

// Headers obtains a one-use bearer for a single POST or WebSocket upgrade.
func (b Biff) Headers(ctx context.Context, id session.Identity) (map[string]string, error) {
	binding, err := b.bind(ctx)
	if err != nil {
		return nil, fmt.Errorf("authenticating Biff daemon: %w", err)
	}
	h := map[string]string{
		"Authorization": "Bearer " + binding,
		"X-Biff-Cwd":    b.cwd,
		"X-Request-ID":  randomHex(),
	}
	if id.Session != "" {
		h["X-Biff-Session"] = id.Session
	}
	if id.Run != "" {
		h["X-Biff-Run"] = id.Run
	}
	return h, nil
}
