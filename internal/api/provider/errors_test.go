package provider

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestErrorFormatting(t *testing.T) {
	err := httpError(400, "upstream returned 100% failure")
	require.Equal(t, "upstream returned 100% failure", err.Message)

	err.WithInternalMessage("request %s after %d attempts", "failed", 3)
	require.Equal(t, "request failed after 3 attempts", err.InternalMessage)
}
