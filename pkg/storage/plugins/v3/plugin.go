package v3

import (
	"context"

	"get.porter.sh/porter/pkg/portercontext"
	"get.porter.sh/porter/pkg/storage/plugins/v3/proto"
	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
)

var _ plugin.GRPCPlugin = Plugin{}

// Plugin is the shared implementation of a storage plugin wrapper.
type Plugin struct {
	plugin.Plugin
	impl    StorageProtocol
	context *portercontext.Context
}

// NewPlugin creates an instance of a storage plugin.
func NewPlugin(c *portercontext.Context, impl StorageProtocol) Plugin {
	return Plugin{
		context: c,
		impl:    impl,
	}
}

func (p Plugin) GRPCServer(broker *plugin.GRPCBroker, s *grpc.Server) error {
	impl := &GServer{c: p.context, impl: p.impl}
	proto.RegisterStorageProtocolServer(s, impl)
	return nil
}

func (p Plugin) GRPCClient(ctx context.Context, broker *plugin.GRPCBroker, conn *grpc.ClientConn) (interface{}, error) {
	return &GClient{client: proto.NewStorageProtocolClient(conn)}, nil
}
