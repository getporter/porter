package mongodb

import (
	"context"
	"fmt"

	"get.porter.sh/porter/pkg/storage/plugins/v3"
	"get.porter.sh/porter/pkg/tracing"
	"github.com/davecgh/go-spew/spew"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Store implements the deprecated storage protocol v3, which sends MongoDB
// queries to the plugin. It is only kept so that the compatibility layer for v3
// plugins can be tested against a real MongoDB. Porter itself uses the
// storage protocol v4, implemented by NewBackend.
//
// Deprecated: Remove with support for the storage protocol v3.
var _ v3.StorageProtocol = &Store{}

func (s *Store) Aggregate(ctx context.Context, opts v3.AggregateOptions) ([]bson.Raw, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()
	if err := s.Connect(ctx); err != nil {
		return nil, err
	}

	// TODO(carolynvs): wrap each call with session.refresh  on error and a single retry
	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cur, err := c.Aggregate(cxt, opts.Pipeline)
	if err != nil {
		return nil, err
	}

	var results []bson.Raw
	for cur.Next(cxt) {
		results = append(results, cur.Current)
	}
	return results, err
}

// EnsureIndexes makes sure that the specified indexes exist and are
// defined appropriately.
func (s *Store) EnsureIndex(ctx context.Context, opts v3.EnsureIndexOptions) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()
	if err := s.Connect(ctx); err != nil {
		return err
	}

	indices := make(map[string][]mongo.IndexModel, len(opts.Indices))
	for _, index := range opts.Indices {
		model := mongo.IndexModel{
			Keys:    index.Keys,
			Options: options.Index(),
		}
		model.Options.SetUnique(index.Unique)

		c, ok := indices[index.Collection]
		if !ok {
			c = make([]mongo.IndexModel, 0, 1)
		}
		c = append(c, model)
		indices[index.Collection] = c
	}

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	for collectionName, models := range indices {
		c := s.getCollection(collectionName)
		if _, err := c.Indexes().CreateMany(cxt, models); err != nil {
			return span.Error(fmt.Errorf("invalid index specified: %v: %w", spew.Sdump(models), err))
		}
	}

	return nil
}

func (s *Store) Count(ctx context.Context, opts v3.CountOptions) (int64, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()
	if err := s.Connect(ctx); err != nil {
		return 0, err
	}

	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	count, err := c.CountDocuments(cxt, opts.Filter)
	return count, span.Error(err)
}

func (s *Store) Find(ctx context.Context, opts v3.FindOptions) ([]bson.Raw, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()
	if err := s.Connect(ctx); err != nil {
		return nil, err
	}

	c := s.getCollection(opts.Collection)
	findOpts, err := s.buildFindOptions(opts)
	if err != nil {
		return nil, span.Error(err)
	}

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cur, err := c.Find(cxt, opts.Filter, findOpts)
	if err != nil {
		return nil, span.Error(err)
	}
	defer cur.Close(ctx)

	var results []bson.Raw
	for cur.Next(cxt) {
		results = append(results, cur.Current)
	}
	return results, span.Error(err)
}

func (s *Store) buildFindOptions(opts v3.FindOptions) (*options.FindOptions, error) {
	query := options.Find()

	if opts.Select != nil {
		query.SetProjection(opts.Select)
	}

	if opts.Limit > 0 {
		query.SetLimit(opts.Limit)
	}

	if opts.Skip > 0 {
		query.SetSkip(opts.Skip)
	}

	if opts.Sort != nil {
		query.SetSort(opts.Sort)
	}

	return query, nil
}

func (s *Store) Insert(ctx context.Context, opts v3.InsertOptions) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if err := s.Connect(ctx); err != nil {
		return err
	}

	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	docs := make([]interface{}, len(opts.Documents))
	for i, doc := range opts.Documents {
		docs[i] = doc
	}
	_, err := c.InsertMany(cxt, docs)
	return span.Error(err)
}

func (s *Store) Patch(ctx context.Context, opts v3.PatchOptions) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if err := s.Connect(ctx); err != nil {
		return err
	}

	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	_, err := c.UpdateOne(cxt, opts.QueryDocument, opts.Transformation)
	return span.Error(err)
}

func (s *Store) Remove(ctx context.Context, opts v3.RemoveOptions) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if err := s.Connect(ctx); err != nil {
		return err
	}

	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if opts.All {
		_, err := c.DeleteMany(ctx, opts.Filter)
		return span.Error(err)
	}

	_, err := c.DeleteOne(cxt, opts.Filter)
	return span.Error(err)
}

func (s *Store) Update(ctx context.Context, opts v3.UpdateOptions) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if err := s.Connect(ctx); err != nil {
		return err
	}

	c := s.getCollection(opts.Collection)

	cxt, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	_, err := c.ReplaceOne(cxt, opts.Filter, opts.Document, &options.ReplaceOptions{Upsert: &opts.Upsert})
	return span.Error(err)
}
