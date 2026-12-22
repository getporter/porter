//go:build integration && !windows

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"get.porter.sh/porter/pkg/config"
	"get.porter.sh/porter/pkg/portercontext"
	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/plugintest"
	"get.porter.sh/porter/pkg/storage/plugins/testplugin"
	"get.porter.sh/porter/pkg/storage/pluginstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Storage plugins that were released before the storage protocol v4 only speak
// protocol v3. Porter must still use them. This builds a plugin that only
// speaks v3, installs it like any other external plugin, and runs the storage
// conformance suite through Porter's plugin loader and the real go-plugin
// handshake.
func TestStorage_DeprecatedProtocolV3Plugin(t *testing.T) {
	repoRoot := portercontext.NewTestContext(t).FindRepoRoot()

	// Build the plugin once, and install it into each test's PORTER_HOME below
	pluginBin := filepath.Join(t.TempDir(), "v3plugin")
	build := exec.Command("go", "build", "-o", pluginBin, "./pkg/storage/plugins/v3/testdata/v3plugin")
	build.Dir = repoRoot
	out, err := build.CombinedOutput()
	require.NoError(t, err, "could not build the v3 plugin: %s", out)
	pluginData, err := os.ReadFile(pluginBin)
	require.NoError(t, err)

	plugintest.RunConformance(t, func(t *testing.T) plugins.StorageBackend {
		ctx := context.Background()
		c := config.NewTestConfig(t)
		t.Cleanup(c.Close)
		_, _, homeDir := c.SetupIntegrationTest()

		// Install the plugin where Porter looks for external plugins
		pluginPath, err := c.GetPluginPath("v3plugin")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(pluginPath), 0o770))
		require.NoError(t, os.WriteFile(pluginPath, pluginData, 0o770))
		require.DirExists(t, homeDir)

		// The plugin connects to a database that is created for this test
		db := testplugin.NewTestStoragePlugin(c.TestContext)
		t.Cleanup(func() { db.Close() })
		url, err := db.URL(ctx)
		require.NoError(t, err)

		// Configure Porter to use the plugin for storage
		c.Data.DefaultStorage = "v3test"
		c.Data.StoragePlugins = []config.StoragePlugin{{PluginConfig: config.PluginConfig{
			Name:         "v3test",
			PluginSubKey: "v3plugin.v3impl",
			Config:       map[string]interface{}{"url": url},
		}}}

		store := pluginstore.NewStore(c.Config)
		t.Cleanup(func() { store.Close() })

		// Prove that Porter talked to the plugin with the old protocol
		assert.Equal(t, "storage protocol v3 plugin", infoBackend(t, store))
		return store
	})
}

func infoBackend(t *testing.T, backend plugins.StorageBackend) string {
	info, err := backend.Info(context.Background(), nil)
	require.NoError(t, err)
	return info.Backend
}
