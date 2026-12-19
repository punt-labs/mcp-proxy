package config

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

type fileFacts struct {
	os.FileInfo
	uid  uint32
	mode os.FileMode
}

func (f fileFacts) Sys() any          { return &syscall.Stat_t{Uid: f.uid} }
func (f fileFacts) Mode() os.FileMode { return f.mode }

func TestRunDirectoryOwner(t *testing.T) {
	me := uint32(os.Getuid())
	for _, mode := range []os.FileMode{0o600, 0o700} {
		assert.True(t, private(fileFacts{uid: me, mode: mode}, mode))
		assert.False(t, private(fileFacts{uid: me + 1, mode: mode}, mode))
		assert.False(t, private(fileFacts{uid: me, mode: mode | 0o040}, mode))
	}
}
