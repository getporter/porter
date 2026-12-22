package plugins

import (
	"context"

	"get.porter.sh/porter/pkg/storage/plugins/protov4"
	"get.porter.sh/porter/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ StorageBackend = LazyBackend{}

// ConnectFunc connects to a storage backend when necessary, and returns it.
// It is called before every operation, so it must be cheap when it is already connected.
type ConnectFunc func(ctx context.Context) (StorageBackend, error)

// LazyBackend is a StorageBackend that connects to the backend that does the
// work only when it is first used. It starts a span for each operation.
//
// Embed it in a type that manages the connection, so that the type doesn't need
// its own method for every operation of the storage protocol.
type LazyBackend struct {
	connect ConnectFunc
}

// NewLazyBackend creates a backend that calls connect before each operation.
func NewLazyBackend(connect ConnectFunc) LazyBackend {
	return LazyBackend{connect: connect}
}

// RecordSpanError records an unexpected error on the span, and returns the error
// as is, so that its gRPC status is preserved. An error that is a normal outcome
// of an operation, such as a document that isn't found, isn't recorded.
func RecordSpanError(span tracing.TraceLogger, err error) error {
	if err == nil {
		return nil
	}

	switch status.Code(err) {
	case codes.NotFound, codes.AlreadyExists:
		// expected, not a problem with the storage
	default:
		_ = span.Error(err)
	}
	return err
}

func (l LazyBackend) Info(ctx context.Context, req *protov4.InfoRequest) (*protov4.InfoResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.Info(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) Migrate(ctx context.Context, req *protov4.MigrateRequest) (*protov4.MigrateResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.Migrate(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) Put(ctx context.Context, req *protov4.PutRequest) (*protov4.PutResponse, error) {
	ctx, span := tracing.StartSpan(ctx, attribute.String("mode", req.GetMode().String()))
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.Put(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) Get(ctx context.Context, req *protov4.GetRequest) (*protov4.GetResponse, error) {
	ctx, span := tracing.StartSpan(ctx, attribute.String("kind", req.GetKind().String()))
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.Get(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) List(ctx context.Context, req *protov4.ListRequest) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx, attribute.String("kind", req.GetKind().String()))
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.List(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) Remove(ctx context.Context, req *protov4.RemoveRequest) (*protov4.RemoveResponse, error) {
	ctx, span := tracing.StartSpan(ctx, attribute.String("kind", req.GetKind().String()))
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.Remove(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) RemoveInstallation(ctx context.Context, req *protov4.RemoveInstallationRequest) (*protov4.RemoveInstallationResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.RemoveInstallation(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) ListRuns(ctx context.Context, req *protov4.ListRunsRequest) (*protov4.ListRunsResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.ListRuns(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) GetLastRun(ctx context.Context, req *protov4.InstallationRef) (*protov4.GetResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.GetLastRun(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) GetActiveRuns(ctx context.Context, req *protov4.InstallationRef) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.GetActiveRuns(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) ListResults(ctx context.Context, req *protov4.ListResultsRequest) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.ListResults(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) InsertOutputs(ctx context.Context, req *protov4.InsertOutputsRequest) (*protov4.InsertOutputsResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.InsertOutputs(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) ListOutputs(ctx context.Context, req *protov4.ListOutputsRequest) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.ListOutputs(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) GetOutput(ctx context.Context, req *protov4.GetOutputRequest) (*protov4.GetResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.GetOutput(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) GetLastOutputs(ctx context.Context, req *protov4.InstallationRef) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.GetLastOutputs(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) FindInstallationsReferencing(ctx context.Context, req *protov4.FindReferencingRequest) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.FindInstallationsReferencing(ctx, req)
	return resp, RecordSpanError(span, err)
}

func (l LazyBackend) FindDependencyCandidates(ctx context.Context, req *protov4.FindDependencyCandidatesRequest) (*protov4.ListResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	backend, err := l.connect(ctx)
	if err != nil {
		return nil, RecordSpanError(span, err)
	}
	resp, err := backend.FindDependencyCandidates(ctx, req)
	return resp, RecordSpanError(span, err)
}
