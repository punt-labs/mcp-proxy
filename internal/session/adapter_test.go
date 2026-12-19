package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidHookSession(t *testing.T) {
	_, err := HookIdentity(Identity{Session: "outer"}, []byte(`{"session_id":123}`))
	var bad *json.UnmarshalTypeError
	require.ErrorAs(t, err, &bad)
}
