package v3_test

import (
	"net"
	"testing"

	"get.porter.sh/porter/pkg/portercontext"
	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/plugintest"
	"get.porter.sh/porter/pkg/storage/plugins/testplugin"
	"get.porter.sh/porter/pkg/storage/plugins/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// A storage plugin built for the deprecated protocol v3 must keep working. This
// runs the conformance suite through the compatibility layer, against a plugin
// that speaks v3 over gRPC, like an existing plugin would, backed by a real
// MongoDB.
func TestV3Backend_Conformance(t *testing.T) {
	plugintest.RunConformance(t, func(t *testing.T) plugins.StorageBackend {
		tc := portercontext.NewTestContext(t)
		testPlugin := testplugin.NewTestStoragePlugin(tc)
		t.Cleanup(func() { testPlugin.Close() })

		// The v3 plugin is the mongodb store, which implements the v3 protocol
		store, err := testPlugin.Store(t.Context())
		require.NoError(t, err)

		lis, err := net.Listen("tcp", "localhost:")
		require.NoError(t, err)
		srv := grpc.NewServer()
		require.NoError(t, v3.NewPlugin(tc.Context, store).GRPCServer(nil, srv))
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)

		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })

		client, err := v3.Plugin{}.GRPCClient(t.Context(), nil, conn)
		require.NoError(t, err)
		return v3.NewBackend(client.(v3.StorageProtocol))
	})
}
