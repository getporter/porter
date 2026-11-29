package porter

import (
	"context"
	"errors"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/cnabio/cnab-go/bundle/definition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type parameterSourceOutputProvider struct {
	storage.InstallationProvider
	getLastOutput func(context.Context, string, string, string) (storage.Output, error)
}

func (p parameterSourceOutputProvider) GetLastOutput(ctx context.Context, namespace, installation, name string) (storage.Output, error) {
	return p.getLastOutput(ctx, namespace, installation, name)
}

func TestResolveParameterSources_Priority(t *testing.T) {
	t.Parallel()

	storageError := errors.New("storage unavailable")
	tests := []struct {
		name            string
		dependencyFirst bool
		preferredValue  string
		preferredError  error
		fallbackError   error
		file            bool
		want            secrets.Set
		wantError       error
		wantLookups     int
	}{
		{name: "installation output wins", preferredValue: "preferred", want: secrets.Set{"state": "preferred"}, wantLookups: 1},
		{name: "dependency output wins", dependencyFirst: true, preferredValue: "preferred", want: secrets.Set{"state": "preferred"}, wantLookups: 1},
		{name: "missing installation output falls back", preferredError: storage.ErrNotFound{}, want: secrets.Set{"state": "fallback"}, wantLookups: 2},
		{name: "missing dependency output falls back", dependencyFirst: true, preferredError: storage.ErrNotFound{}, want: secrets.Set{"state": "fallback"}, wantLookups: 2},
		{name: "empty output wins", want: secrets.Set{"state": ""}, wantLookups: 1},
		{name: "file output is encoded", preferredValue: "preferred", file: true, want: secrets.Set{"state": "cHJlZmVycmVk"}, wantLookups: 1},
		{name: "unused fallback error is ignored", preferredValue: "preferred", fallbackError: storageError, want: secrets.Set{"state": "preferred"}, wantLookups: 1},
		{name: "preferred storage error is returned", preferredError: storageError, wantError: storageError, wantLookups: 1},
		{name: "missing outputs leave parameter unset", preferredError: storage.ErrNotFound{}, fallbackError: storage.ErrNotFound{}, want: secrets.Set{}, wantLookups: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NewTestPorter(t)
			defer p.Close()

			priority := []string{cnab.ParameterSourceTypeOutput, cnab.ParameterSourceTypeDependencyOutput}
			installations := []string{"app", "app-database"}
			if tc.dependencyFirst {
				priority[0], priority[1] = priority[1], priority[0]
				installations[0], installations[1] = installations[1], installations[0]
			}
			bun := cnab.NewBundle(bundle.Bundle{
				Custom: map[string]interface{}{
					cnab.ParameterSourcesExtensionKey: cnab.ParameterSources{
						"state": {
							Priority: priority,
							Sources: cnab.ParameterSourceMap{
								cnab.ParameterSourceTypeOutput:           cnab.OutputParameterSource{OutputName: "state"},
								cnab.ParameterSourceTypeDependencyOutput: cnab.DependencyOutputParameterSource{Dependency: "database", OutputName: "state"},
							},
						},
					},
				},
				Parameters:  map[string]bundle.Parameter{"state": {Definition: "state"}},
				Definitions: definition.Definitions{"state": {Type: "string"}},
			})
			if tc.file {
				bun.RequiredExtensions = []string{cnab.FileParameterExtensionKey}
				bun.Definitions["state"].ContentEncoding = "base64"
			}

			var lookups []string
			p.Installations = parameterSourceOutputProvider{
				getLastOutput: func(_ context.Context, namespace, installation, name string) (storage.Output, error) {
					assert.Equal(t, "dev", namespace)
					assert.Equal(t, "state", name)
					lookups = append(lookups, installation)
					if installation == installations[0] {
						return storage.Output{Value: []byte(tc.preferredValue)}, tc.preferredError
					}
					return storage.Output{Value: []byte("fallback")}, tc.fallbackError
				},
			}

			got, err := p.resolveParameterSources(context.Background(), bun, storage.NewInstallation("dev", "app"))
			if tc.wantError != nil {
				assert.ErrorIs(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, installations[:tc.wantLookups], lookups)
		})
	}
}
