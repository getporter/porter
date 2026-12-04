package pluginstore

import (
	"testing"

	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackendFor(t *testing.T) {
	t.Run("protocol v4", func(t *testing.T) {
		client := &ClientV4{}
		got, err := backendFor(client)
		require.NoError(t, err)
		assert.Same(t, client, got, "a v4 plugin should be used as is")
	})

	t.Run("deprecated protocol v3", func(t *testing.T) {
		got, err := backendFor(v3.NewClient(nil))
		require.NoError(t, err)
		require.NotNil(t, got)
	})

	t.Run("unknown protocol", func(t *testing.T) {
		_, err := backendFor("not a plugin")
		require.ErrorContains(t, err, "was not plugins.StorageBackend")
	})
}

func TestNewStoragePluginConfig_SupportsDeprecatedProtocolV3(t *testing.T) {
	cfg := NewStoragePluginConfig()

	assert.Equal(t, uint(plugins.PluginProtocolVersion), cfg.ProtocolVersion, "the newest protocol should be preferred")
	assert.Contains(t, cfg.PreviousVersions, uint(3), "plugins built for protocol v3 should still be offered")
	assert.IsType(t, &v3.Plugin{}, cfg.PreviousVersions[3])
}
