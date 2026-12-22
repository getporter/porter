package v3

import (
	"context"
	"fmt"
	"strings"

	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/mongodb/backend"
	"go.mongodb.org/mongo-driver/bson"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ backend.DocStore = docStore{}

// NewBackend adapts a storage plugin that speaks the deprecated protocol v3,
// so that Porter can use it as a plugins.StorageBackend.
//
// The adapter runs the same MongoDB-style queries that Porter used to send to
// v3 plugins, so a v3 plugin keeps seeing the same calls, collections and
// documents that it did before the domain-level protocol v4.
//
// Deprecated: Storage protocol v3 will be removed in a future release. Storage
// plugins should implement plugins.StorageBackend.
func NewBackend(plugin StorageProtocol) plugins.StorageBackend {
	return backend.New(docStore{plugin: plugin}, "storage protocol v3 plugin")
}

// docStore is a backend.DocStore that sends each operation to a v3 plugin.
type docStore struct {
	plugin StorageProtocol
}

func (d docStore) Find(ctx context.Context, collection string, filter bson.M, opts backend.FindOptions) ([]bson.Raw, error) {
	results, err := d.plugin.Find(ctx, FindOptions{
		Collection: collection,
		Filter:     toWireTypes(filter).(bson.M),
		Sort:       opts.Sort,
		Skip:       opts.Skip,
		Limit:      opts.Limit,
	})
	return results, mapError(err)
}

func (d docStore) Aggregate(ctx context.Context, collection string, pipeline []bson.D) ([]bson.Raw, error) {
	results, err := d.plugin.Aggregate(ctx, AggregateOptions{Collection: collection, Pipeline: toWireTypes(pipeline).([]bson.D)})
	return results, mapError(err)
}

func (d docStore) Insert(ctx context.Context, collection string, docs []any) error {
	converted := make([]bson.M, len(docs))
	for i, doc := range docs {
		m, err := toBsonM(doc)
		if err != nil {
			return err
		}
		converted[i] = m
	}
	return mapError(d.plugin.Insert(ctx, InsertOptions{Collection: collection, Documents: converted}))
}

func (d docStore) Replace(ctx context.Context, collection string, filter bson.M, doc any, upsert bool) (bool, error) {
	m, err := toBsonM(doc)
	if err != nil {
		return false, err
	}

	// v3 doesn't report if a document was replaced, so check first. A v3
	// replace without an upsert silently did nothing when there was no match.
	if !upsert {
		existing, err := d.plugin.Find(ctx, FindOptions{Collection: collection, Filter: toWireTypes(filter).(bson.M), Limit: 1})
		if err != nil {
			return false, mapError(err)
		}
		if len(existing) == 0 {
			return false, nil
		}
	}

	err = d.plugin.Update(ctx, UpdateOptions{Collection: collection, Filter: toWireTypes(filter).(bson.M), Upsert: upsert, Document: m})
	return err == nil, mapError(err)
}

func (d docStore) Delete(ctx context.Context, collection string, filter bson.M, all bool) error {
	return mapError(d.plugin.Remove(ctx, RemoveOptions{Collection: collection, Filter: toWireTypes(filter).(bson.M), All: all}))
}

func (d docStore) EnsureIndexes(ctx context.Context, indexes []backend.Index) error {
	indices := make([]Index, len(indexes))
	for i, idx := range indexes {
		indices[i] = Index{Collection: idx.Collection, Keys: idx.Keys, Unique: idx.Unique}
	}
	return mapError(d.plugin.EnsureIndex(ctx, EnsureIndexOptions{Indices: indices}))
}

// toWireTypes converts the values in a query so that the v3 gRPC client can send
// them. The protobuf struct that carries a query can't hold a []string.
//
// A list of plain values still can't be used in a pipeline: a v3 plugin decodes
// every list in a pipeline as an ordered document. Write the query so that it
// doesn't need one.
func toWireTypes(v any) any {
	switch t := v.(type) {
	case []string:
		list := make([]any, len(t))
		for i, item := range t {
			list[i] = item
		}
		return list
	case []bson.D:
		list := make([]bson.D, len(t))
		for i, item := range t {
			list[i] = toWireTypes(item).(bson.D)
		}
		return list
	case bson.D:
		doc := make(bson.D, len(t))
		for i, e := range t {
			doc[i] = bson.E{Key: e.Key, Value: toWireTypes(e.Value)}
		}
		return doc
	case []bson.M:
		list := make([]bson.M, len(t))
		for i, item := range t {
			list[i] = toWireTypes(item).(bson.M)
		}
		return list
	case bson.M:
		doc := make(bson.M, len(t))
		for k, item := range t {
			doc[k] = toWireTypes(item)
		}
		return doc
	case []any:
		list := make([]any, len(t))
		for i, item := range t {
			list[i] = toPlainTypes(item)
		}
		return list
	default:
		return v
	}
}

// toPlainTypes converts bson types into plain maps and lists, which the v3 gRPC
// client doesn't convert when they are inside a list.
func toPlainTypes(v any) any {
	switch t := v.(type) {
	case bson.M:
		doc := make(map[string]any, len(t))
		for k, item := range t {
			doc[k] = toPlainTypes(item)
		}
		return doc
	case map[string]any:
		doc := make(map[string]any, len(t))
		for k, item := range t {
			doc[k] = toPlainTypes(item)
		}
		return doc
	case []bson.M:
		list := make([]any, len(t))
		for i, item := range t {
			list[i] = toPlainTypes(item)
		}
		return list
	case []string:
		list := make([]any, len(t))
		for i, item := range t {
			list[i] = item
		}
		return list
	case []any:
		list := make([]any, len(t))
		for i, item := range t {
			list[i] = toPlainTypes(item)
		}
		return list
	default:
		return v
	}
}

func toBsonM(doc any) (bson.M, error) {
	switch m := doc.(type) {
	case bson.M:
		return m, nil
	case map[string]any:
		return bson.M(m), nil
	default:
		return nil, fmt.Errorf("cannot send a document of type %T to a storage protocol v3 plugin", doc)
	}
}

// mapError recognizes a duplicate key error from a v3 plugin. The error went
// through gRPC as text, so it can only be found by its message, which is
// the same for the MongoDB driver that every known v3 plugin uses.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok && status.Code(err) == codes.AlreadyExists {
		return err
	}
	if strings.Contains(err.Error(), "duplicate key") {
		return status.Error(codes.AlreadyExists, err.Error())
	}
	return err
}
