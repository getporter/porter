package testplugin

import (
	"context"
	"fmt"

	"get.porter.sh/porter/pkg/portercontext"
	"get.porter.sh/porter/pkg/storage/plugins"
	"get.porter.sh/porter/pkg/storage/plugins/mongodb"
	"get.porter.sh/porter/pkg/storage/plugins/mongodb_docker"
	"get.porter.sh/porter/tests"
	"github.com/hashicorp/go-multierror"
)

var (
	_ plugins.StorageBackend = &TestStoragePlugin{}
)

// TestStoragePlugin is a test helper that implements a storage plugin backed by a
// mongodb instance that saves data to a temporary directory.
type TestStoragePlugin struct {
	// LazyBackend connects to the test database when it is first used, and calls it.
	plugins.LazyBackend

	store    *mongodb.Store
	backend  plugins.StorageBackend
	tc       *portercontext.TestContext
	database string
}

func NewTestStoragePlugin(tc *portercontext.TestContext) *TestStoragePlugin {
	s := &TestStoragePlugin{tc: tc}
	s.LazyBackend = plugins.NewLazyBackend(func(ctx context.Context) (plugins.StorageBackend, error) {
		if err := s.Connect(ctx); err != nil {
			return nil, err
		}
		return s.backend, nil
	})
	return s
}

// Connect creates a new database for the current test
// The plugin itself is responsible for ensuring it was called.
// Close is called automatically when the plugin is used by Porter.
func (s *TestStoragePlugin) Connect(ctx context.Context) error {
	if s.store != nil {
		return nil
	}
	defer func() {
		if s.store != nil {
			s.backend = mongodb.NewBackend(s.store)
		}
	}()

	s.database = tests.GenerateDatabaseName(s.tc.T.Name())

	// Try to connect to a dev instance of mongo, otherwise run a one off mongo instance
	err := s.useDevDatabase(ctx)
	if err != nil {
		// Didn't find a dev mongo instance, so let's run one just for this test
		return s.runTestDatabase(ctx)
	}

	return s.store.RemoveDatabase(ctx) // Start with a fresh test database
}

func (s *TestStoragePlugin) useDevDatabase(ctx context.Context) error {
	cfg := mongodb.PluginConfig{
		URL:     fmt.Sprintf("mongodb://localhost:27017/%s?connect=direct", s.database),
		Timeout: 10,
	}
	devMongo := mongodb.NewStore(s.tc.Context, cfg)
	err := devMongo.Connect(ctx)
	if err != nil {
		return err
	}

	err = devMongo.Ping(ctx)
	if err != nil {
		return err
	}

	s.store = devMongo
	return nil
}

func (s *TestStoragePlugin) runTestDatabase(ctx context.Context) error {
	testMongo, err := mongodb_docker.EnsureMongoIsRunning(ctx, s.tc.Context, "porter-test-mongodb-plugin", "27017", "", s.database, 10)
	if err != nil {
		return err
	}
	s.store = testMongo
	return nil
}

// Close removes the test database and closes the connection.
func (s *TestStoragePlugin) Close() error {
	if s.store != nil {
		var bigErr *multierror.Error
		bigErr = multierror.Append(bigErr, s.store.RemoveDatabase(context.Background()))
		bigErr = multierror.Append(bigErr, s.store.Close())
		s.store = nil
		s.backend = nil
		return bigErr.ErrorOrNil()
	}
	return nil
}

// Store connects, when necessary, and returns the underlying mongodb store, for
// tests that need to talk to the database in a different way than the backend.
func (s *TestStoragePlugin) Store(ctx context.Context) (*mongodb.Store, error) {
	if err := s.Connect(ctx); err != nil {
		return nil, err
	}
	return s.store, nil
}

// URL connects, when necessary, and returns the connection string of the test
// database, for tests that run a plugin that connects to the database itself.
func (s *TestStoragePlugin) URL(ctx context.Context) (string, error) {
	if err := s.Connect(ctx); err != nil {
		return "", err
	}
	return fmt.Sprintf("mongodb://localhost:27017/%s?connect=direct", s.database), nil
}
