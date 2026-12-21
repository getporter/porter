package v3_test

import (
	"testing"

	"get.porter.sh/porter/pkg/storage/plugins/v3/proto"
	"github.com/stretchr/testify/assert"
)

// Storage plugins that were built before protocol v4 call Porter's v3 service by
// the names below, so they are part of the wire protocol. The Go package that
// the generated code lives in can move, but these must not change, or existing
// plugins stop working.
func TestProtocolV3_WireNames(t *testing.T) {
	assert.Equal(t, "plugins", string(proto.File_storage_protocol_proto.Package()), "the protobuf package is part of every message and service name")
	assert.Equal(t, "plugins.StorageProtocol", proto.StorageProtocol_ServiceDesc.ServiceName)

	var methods []string
	for _, m := range proto.StorageProtocol_ServiceDesc.Methods {
		methods = append(methods, m.MethodName)
	}
	assert.ElementsMatch(t, []string{"EnsureIndex", "Aggregate", "Count", "Find", "Insert", "Patch", "Remove", "Update"}, methods)
}
