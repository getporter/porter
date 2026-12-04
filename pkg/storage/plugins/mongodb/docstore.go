package mongodb

import (
	"context"
	"fmt"

	"get.porter.sh/porter/pkg/storage/plugins/mongodb/backend"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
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
type docStore struct {
	store *Store
}

func (d docStore) Find(ctx context.Context, collection string, filter bson.M, opts backend.FindOptions) ([]bson.Raw, error) {
	if err := d.store.Connect(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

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
		return nil, mapError(err)
	}
	defer cur.Close(ctx)

	var results []bson.Raw
	for cur.Next(ctx) {
		results = append(results, append(bson.Raw(nil), cur.Current...))
	}
	return results, mapError(cur.Err())
}

func (d docStore) Aggregate(ctx context.Context, collection string, pipeline []bson.D) ([]bson.Raw, error) {
	if err := d.store.Connect(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

	cur, err := d.store.getCollection(collection).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, mapError(err)
	}
	defer cur.Close(ctx)

	var results []bson.Raw
	for cur.Next(ctx) {
		results = append(results, append(bson.Raw(nil), cur.Current...))
	}
	return results, mapError(cur.Err())
}

func (d docStore) Insert(ctx context.Context, collection string, docs []interface{}) error {
	if err := d.store.Connect(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

	_, err := d.store.getCollection(collection).InsertMany(ctx, docs)
	return mapError(err)
}

func (d docStore) Replace(ctx context.Context, collection string, filter bson.M, doc interface{}, upsert bool) (bool, error) {
	if err := d.store.Connect(ctx); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

	res, err := d.store.getCollection(collection).ReplaceOne(ctx, filter, doc, options.Replace().SetUpsert(upsert))
	if err != nil {
		return false, mapError(err)
	}
	return res.MatchedCount > 0 || res.UpsertedCount > 0, nil
}

func (d docStore) Delete(ctx context.Context, collection string, filter bson.M, all bool) error {
	if err := d.store.Connect(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

	c := d.store.getCollection(collection)
	var err error
	if all {
		_, err = c.DeleteMany(ctx, filter)
	} else {
		_, err = c.DeleteOne(ctx, filter)
	}
	return mapError(err)
}

func (d docStore) EnsureIndexes(ctx context.Context, indexes []backend.Index) error {
	if err := d.store.Connect(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, d.store.timeout)
	defer cancel()

	models := map[string][]mongo.IndexModel{}
	for _, idx := range indexes {
		models[idx.Collection] = append(models[idx.Collection], mongo.IndexModel{
			Keys:    idx.Keys,
			Options: options.Index().SetUnique(idx.Unique),
		})
	}
	for collection, m := range models {
		if _, err := d.store.getCollection(collection).Indexes().CreateMany(ctx, m); err != nil {
			return mapError(fmt.Errorf("could not create the indexes on %s: %w", collection, err))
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
