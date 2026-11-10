package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJetstreamAPIKeyFromEnv(t *testing.T) {
	t.Setenv("ARABICA_JETSTREAM_API_KEY", "")
	t.Setenv("ARABICA_JETSTREAM_API_KEY_FILE", "")

	key, err := jetstreamAPIKeyFromEnv()
	require.NoError(t, err)
	assert.Empty(t, key, "unset means archive replay disabled")

	t.Setenv("ARABICA_JETSTREAM_API_KEY", " literal-key ")
	key, err = jetstreamAPIKeyFromEnv()
	require.NoError(t, err)
	assert.Equal(t, "literal-key", key)

	t.Setenv("ARABICA_JETSTREAM_API_KEY", "")
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, []byte("file-key\n"), 0o600))
	t.Setenv("ARABICA_JETSTREAM_API_KEY_FILE", path)
	key, err = jetstreamAPIKeyFromEnv()
	require.NoError(t, err)
	assert.Equal(t, "file-key", key)

	emptyPath := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
	t.Setenv("ARABICA_JETSTREAM_API_KEY_FILE", emptyPath)
	_, err = jetstreamAPIKeyFromEnv()
	assert.Error(t, err, "an explicitly configured empty key file fails startup")
}
