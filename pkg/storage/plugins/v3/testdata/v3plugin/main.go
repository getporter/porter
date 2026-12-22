// v3plugin is a storage plugin that only speaks the deprecated storage protocol
// v3, like a plugin that was released before protocol v4. It is built by the
// integration tests to check that Porter still works with such a plugin.
//
// It reads its configuration from stdin, like every plugin: {"url": "mongodb://..."}.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"get.porter.sh/porter/pkg/plugins"
	"get.porter.sh/porter/pkg/portercontext"
	"get.porter.sh/porter/pkg/storage/plugins/mongodb"
	"get.porter.sh/porter/pkg/storage/plugins/v3"
	"github.com/hashicorp/go-plugin"
)

func main() {
	// Porter runs a plugin as: <plugin> run <plugin key>
	if len(os.Args) < 2 || os.Args[1] != "run" {
		fmt.Fprintln(os.Stderr, "usage: v3plugin run KEY")
		os.Exit(1)
	}

	var cfg struct {
		URL     string `json:"url"`
		Timeout int    `json:"timeout"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
		fmt.Fprintf(os.Stderr, "could not read the plugin configuration from stdin: %s\n", err)
		os.Exit(1)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10
	}

	c := portercontext.New()
	store := mongodb.NewStore(c, mongodb.PluginConfig{URL: cfg.URL, Timeout: cfg.Timeout})

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: plugin.HandshakeConfig{
			ProtocolVersion:  3, // the only version that this plugin knows
			MagicCookieKey:   plugins.HandshakeConfig.MagicCookieKey,
			MagicCookieValue: plugins.HandshakeConfig.MagicCookieValue,
		},
		Plugins:    plugin.PluginSet{"storage": v3.NewPlugin(c, store)},
		GRPCServer: plugin.DefaultGRPCServer,
	})
}
