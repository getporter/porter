package plugins

import (
	"context"
	"errors"
	"testing"

	"get.porter.sh/porter/pkg/storage/plugins/protov4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordingBackend struct {
	StorageBackend
	calls  []string
	getErr error
}

func (b *recordingBackend) Get(ctx context.Context, req *protov4.GetRequest) (*protov4.GetResponse, error) {
	b.calls = append(b.calls, "Get")
	return &protov4.GetResponse{Document: &protov4.Document{Name: req.Name}}, b.getErr
}

func (b *recordingBackend) List(ctx context.Context, req *protov4.ListRequest) (*protov4.ListResponse, error) {
	b.calls = append(b.calls, "List")
	return &protov4.ListResponse{}, nil
}

func TestLazyBackend(t *testing.T) {
	ctx := context.Background()

	t.Run("connects before each operation", func(t *testing.T) {
		backend := &recordingBackend{}
		var events []string
		lazy := NewLazyBackend(func(ctx context.Context) (StorageBackend, error) {
			events = append(events, "connect")
			return backend, nil
		})

		got, err := lazy.Get(ctx, &protov4.GetRequest{Name: "mybuns"})
		require.NoError(t, err)
		assert.Equal(t, "mybuns", got.Document.Name)
		_, err = lazy.List(ctx, &protov4.ListRequest{})
		require.NoError(t, err)

		assert.Equal(t, []string{"connect", "connect"}, events, "the connection is checked for every operation")
		assert.Equal(t, []string{"Get", "List"}, backend.calls)
	})

	t.Run("a connection failure stops the operation", func(t *testing.T) {
		backend := &recordingBackend{}
		boom := errors.New("cannot connect")
		lazy := NewLazyBackend(func(ctx context.Context) (StorageBackend, error) {
			return nil, boom
		})

		_, err := lazy.Get(ctx, &protov4.GetRequest{})
		require.ErrorIs(t, err, boom)
		assert.Empty(t, backend.calls, "the backend must not be called when it isn't connected")
	})

	t.Run("keeps the grpc status of an error", func(t *testing.T) {
		backend := &recordingBackend{getErr: status.Error(codes.NotFound, "installations not found")}
		lazy := NewLazyBackend(func(ctx context.Context) (StorageBackend, error) {
			return backend, nil
		})

		_, err := lazy.Get(ctx, &protov4.GetRequest{})
		require.Error(t, err)
		assert.Equal(t, codes.NotFound, status.Code(err))
	})
}
