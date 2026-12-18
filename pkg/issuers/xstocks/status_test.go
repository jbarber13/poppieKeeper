package xstocks

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWindDown(t *testing.T) {
	require.False(t, Status{HasOperations: true, AllowedOperations: []string{"Issuance", "Redemption"}}.WindDown())
	require.True(t, Status{HasOperations: true, AllowedOperations: []string{"Redemption"}}.WindDown(), "lost Issuance (KVUEx)")
	require.True(t, Status{HasOperations: true, AllowedOperations: []string{}}.WindDown())
	require.True(t, Status{Halted: true}.WindDown(), "trading halted")
	require.False(t, Status{}.WindDown(), "field missing: a schema change must not flag every name")
}
