package config

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

var localTokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Local binds the validated private directory to one discovered listener.
type Local struct {
	port  uint64
	token string
	spec  RunDirectory
}

// CredentialID lets the proxy remember denied tokens without retaining them.
// A port change alone does not authorize reuse of a refused token.
func (b Local) CredentialID() [sha256.Size]byte {
	return sha256.Sum256([]byte(b.token))
}

// RunDirectory describes a loopback-only mutual proof exchange.
type RunDirectory struct {
	Directory     string `toml:"run_directory"`
	TokenFile     string `toml:"token_file"`
	PortFile      string `toml:"port_file"`
	Namespace     string `toml:"proof_namespace"`
	ChallengePath string `toml:"challenge_path"`
	BindPath      string `toml:"bind_path"`
	HealthPath    string `toml:"health_path"`
}

var (
	segment      = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
	endpointPath = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9_.-]*)+$`)
)

func (m manifest) validateLocal() error {
	r := m.RunDirectory
	if m.Auth != "challenge-response" || m.CACert != "" || m.Hooks == "websocket" {
		return &ProfileError{Problem: "incompatible local capabilities"}
	}
	if !filepath.IsLocal(r.Directory) || filepath.Clean(r.Directory) != r.Directory || r.Directory == "." || !segment.MatchString(r.TokenFile) || !segment.MatchString(r.PortFile) || r.TokenFile == r.PortFile {
		return &ProfileError{Problem: "invalid private run-directory layout"}
	}
	if !segment.MatchString(r.Namespace) || len(r.Namespace) > 64 {
		return &ProfileError{Problem: "invalid proof namespace"}
	}
	seen := map[string]bool{}
	for _, path := range []string{m.URL, r.HealthPath, r.ChallengePath, r.BindPath} {
		if !endpointPath.MatchString(path) || seen[path] {
			return &ProfileError{Problem: "invalid or repeated local endpoint path"}
		}
		seen[path] = true
	}
	return nil
}

// Discover rereads both files for every connection, including reconnects.
func (spec RunDirectory) Discover() (Local, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Local{}, fmt.Errorf("locating home: %w", err)
	}
	dir, err := openRunRoot(home, spec.Directory)
	if err != nil {
		return Local{}, fmt.Errorf("opening run directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat(".")
	if err != nil {
		return Local{}, fmt.Errorf("checking directory: %w", err)
	}
	if !private(info, 0o700) {
		return Local{}, errors.New("insecure run directory")
	}
	token, err := readPrivateFile(dir, spec.TokenFile)
	if err != nil {
		return Local{}, fmt.Errorf("loading token: %w", err)
	}
	if !localTokenShape.MatchString(token) {
		return Local{}, errors.New("invalid token")
	}
	text, err := readPrivateFile(dir, spec.PortFile)
	if err != nil {
		return Local{}, fmt.Errorf("loading port: %w", err)
	}
	port, err := strconv.ParseUint(text, 10, 16)
	if err != nil || port == 0 {
		return Local{}, errors.New("invalid port")
	}
	return Local{port: port, token: token, spec: spec}, nil
}

func private(info os.FileInfo, allowed os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid() && info.Mode().Perm()&^allowed == 0
}

func readPrivateFile(dir *os.Root, name string) (string, error) {
	// Root.OpenFile resolves links within the root even with O_NOFOLLOW.
	entry, err := dir.Lstat(name)
	if err != nil {
		return "", fmt.Errorf("checking private file %s: %w", name, err)
	}
	if !entry.Mode().IsRegular() {
		return "", fmt.Errorf("invalid private file %s", name)
	}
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
	if !os.SameFile(entry, info) || !info.Mode().IsRegular() || !private(info, 0o600) || info.Size() > 256 {
		return "", fmt.Errorf("insecure or invalid file %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	if len(data) > 256 {
		return "", fmt.Errorf("oversized file %s", name)
	}
	return strings.TrimSpace(string(data)), nil
}

func openRunRoot(home, path string) (*os.Root, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, fmt.Errorf("opening home: %w", err)
	}
	defer func() { _ = root.Close() }()
	dir, err := root.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("opening run directory: %w", err)
	}
	return dir, nil
}

// URL always uses the listener whose port is covered by the proof.
func (b Local) URL(scheme, path string) string {
	return fmt.Sprintf("%s://127.0.0.1:%d%s", scheme, b.port, path)
}

// Authorize issues a fresh one-use binding without mutating the caller's headers.
func (b Local) Authorize(ctx context.Context, headers map[string]string) (map[string]string, error) {
	binding, err := b.bind(ctx)
	if err != nil {
		return nil, fmt.Errorf("authorizing local request: %w", err)
	}
	h := map[string]string{}
	maps.Copy(h, headers)
	h["Authorization"] = "Bearer " + binding
	h["X-Request-ID"] = randomHex()
	return h, nil
}
