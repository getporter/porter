package mongodb

import (
	"context"
	"fmt"

	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/mongodb/backend"
	"get.porter.sh/porter/pkg/tracing"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ backend.DocStore = docStore{}

// NewBackend creates the storage backend that persists Porter's documents in
// MongoDB, using the specified connection.
func NewBackend(s *Store) *backend.Backend {
	return backend.New(docStore{store: s}, "mongodb")
}

// docStore is a backend.DocStore that uses the mongodb driver. It connects the
// store when it is first used, and applies the timeout to each operation.
// Each operation has its own span, because they are what talks to the database.
type docStore struct {
	store *Store
}

// start connects the store, if necessary, and starts a span for an operation on
// a collection. The returned context applies the timeout. Call the returned
// function when the operation is finished.
func (d docStore) start(ctx context.Context, collection string) (context.Context, tracing.TraceLogger, func(), error) {
	ctx, span := tracing.StartSpan(ctx, attribute.String("collection", collection))
	if err := d.store.Connect(ctx); err != nil {
		span.EndSpan()
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	return ctx, span, func() {
		cancel()
		span.EndSpan()
	}, nil
}

func (d docStore) Find(ctx context.Context, collection string, filter bson.M, opts backend.FindOptions) ([]bson.Raw, error) {
	ctx, span, done, err := d.start(ctx, collection)
	if err != nil {
		return nil, err
	}
	defer done()

	findOpts := options.Find()
	if opts.Sort != nil {
		findOpts.SetSort(opts.Sort)
	}
	if opts.Skip > 0 {
		findOpts.SetSkip(opts.Skip)
	}
	if opts.Limit > 0 {
		findOpts.SetLimit(opts.Limit)
	}

	cur, err := d.store.getCollection(collection).Find(ctx, filter, findOpts)
	if err != nil {
		return nil, plugins.RecordSpanError(span, mapError(err))
	}
	defer cur.Close(ctx)

	var results []bson.Raw
	for cur.Next(ctx) {
		results = append(results, append(bson.Raw(nil), cur.Current...))
	}
	return results, plugins.RecordSpanError(span, mapError(cur.Err()))
}

func (d docStore) Aggregate(ctx context.Context, collection string, pipeline []bson.D) ([]bson.Raw, error) {
	ctx, span, done, err := d.start(ctx, collection)
	if err != nil {
		return nil, err
	}
	defer done()

	cur, err := d.store.getCollection(collection).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, plugins.RecordSpanError(span, mapError(err))
	}
	defer cur.Close(ctx)

	var results []bson.Raw
	for cur.Next(ctx) {
		results = append(results, append(bson.Raw(nil), cur.Current...))
	}
	return results, plugins.RecordSpanError(span, mapError(cur.Err()))
}

func (d docStore) Insert(ctx context.Context, collection string, docs []any) error {
	ctx, span, done, err := d.start(ctx, collection)
	if err != nil {
		return err
	}
	defer done()

	_, err = d.store.getCollection(collection).InsertMany(ctx, docs)
	return plugins.RecordSpanError(span, mapError(err))
}

func (d docStore) Replace(ctx context.Context, collection string, filter bson.M, doc any, upsert bool) (bool, error) {
	ctx, span, done, err := d.start(ctx, collection)
	if err != nil {
		return false, err
	}
	defer done()

	res, err := d.store.getCollection(collection).ReplaceOne(ctx, filter, doc, options.Replace().SetUpsert(upsert))
	if err != nil {
		return false, plugins.RecordSpanError(span, mapError(err))
	}
	return res.MatchedCount > 0 || res.UpsertedCount > 0, nil
}

func (d docStore) Delete(ctx context.Context, collection string, filter bson.M, all bool) error {
	ctx, span, done, err := d.start(ctx, collection)
	if err != nil {
		return err
	}
	defer done()

	c := d.store.getCollection(collection)
	if all {
		_, err = c.DeleteMany(ctx, filter)
	} else {
		_, err = c.DeleteOne(ctx, filter)
	}
	return plugins.RecordSpanError(span, mapError(err))
}

func (d docStore) EnsureIndexes(ctx context.Context, indexes []backend.Index) error {
	ctx, span, done, err := d.start(ctx, "")
	if err != nil {
		return err
	}
	defer done()

	models := map[string][]mongo.IndexModel{}
	for _, idx := range indexes {
		models[idx.Collection] = append(models[idx.Collection], mongo.IndexModel{
			Keys:    idx.Keys,
			Options: options.Index().SetUnique(idx.Unique),
		})
	}
	for collection, m := range models {
		if _, err := d.store.getCollection(collection).Indexes().CreateMany(ctx, m); err != nil {
			return plugins.RecordSpanError(span, mapError(fmt.Errorf("could not create the indexes on %s: %w", collection, err)))
		}
	}
	return nil
}

// mapError converts mongodb errors to gRPC status errors.
func mapError(err error) error {
	switch {
	case err == nil:
		return nil
	case mongo.IsDuplicateKeyError(err):
		return status.Error(codes.AlreadyExists, err.Error())
	case err == mongo.ErrNoDocuments:
		return status.Error(codes.NotFound, err.Error())
	default:
		if _, ok := status.FromError(err); ok {
			return err
		}
		return fmt.Errorf("mongodb: %w", err)
	}
}
