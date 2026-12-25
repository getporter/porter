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
			p := &Porter{Sanitizer: storage.NewSanitizer(nil, nil)}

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

			got, err := p.resolveParameterSources(context.Background(), bun, storage.NewInstallation("dev", "app"), nil)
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

func TestResolveParameterSources_PersistError(t *testing.T) {
	t.Parallel()
	for _, dependencyFirst := range []bool{false, true} {
		name := "installation output"
		if dependencyFirst {
			name = "dependency output"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			priority := []string{cnab.ParameterSourceTypeOutput, cnab.ParameterSourceTypeDependencyOutput}
			if dependencyFirst {
				priority[0], priority[1] = priority[1], priority[0]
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
			lookups := 0
			p := &Porter{
				Sanitizer: storage.NewSanitizer(nil, nil),
				Installations: parameterSourceOutputProvider{
					getLastOutput: func(_ context.Context, _, _, name string) (storage.Output, error) {
						lookups++
						return storage.Output{Name: name, PersistError: "secret store unavailable"}, nil
					},
				},
			}
			installation := storage.NewInstallation("dev", "app")
			_, err := p.resolveParameterSources(context.Background(), bun, installation, nil)
			require.ErrorContains(t, err, `output "state" failed to persist`)
			require.ErrorContains(t, err, "secret store unavailable")
			assert.Equal(t, 1, lookups)

			lookups = 0
			values, err := p.resolveParameterSources(context.Background(), bun, installation, map[string]string{"state": "provided"})
			require.NoError(t, err)
			assert.NotContains(t, values, "state")
			assert.Zero(t, lookups)
		})
	}
}

func TestFinalizeParameters_SkipOverriddenSources(t *testing.T) {
	t.Parallel()

	storageError := errors.New("output unavailable")
	tests := []struct {
		name       string
		typeName   string
		raw        string
		want       interface{}
		file       bool
		invalid    bool
		otherError error
	}{
		{name: "string override", typeName: "string", raw: "manual", want: "manual"},
		{name: "empty override", typeName: "string", raw: "", want: ""},
		{name: "boolean override", typeName: "boolean", raw: "false", want: false},
		{name: "file override", typeName: "string", raw: "/state", file: true, want: "bWFudWFs"},
		{name: "invalid override is still validated", typeName: "boolean", raw: "invalid", invalid: true},
		{name: "other source error is still returned", typeName: "string", raw: "manual", otherError: storageError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NewTestPorter(t)
			defer p.Close()

			var sources cnab.ParameterSources
			sources.SetParameterFromOutput("overridden", "overridden")
			sources.SetParameterFromOutput("other", "other")
			bun := cnab.NewBundle(bundle.Bundle{
				RequiredExtensions: []string{cnab.ParameterSourcesExtensionKey},
				Custom:             map[string]interface{}{cnab.ParameterSourcesExtensionKey: sources},
				Parameters: map[string]bundle.Parameter{
					"overridden": {Definition: "overridden", Required: true},
					"other":      {Definition: "other", Required: true},
				},
				Definitions: definition.Definitions{
					"overridden": {Type: tc.typeName},
					"other":      {Type: "string"},
				},
			})
			if tc.file {
				bun.RequiredExtensions = append(bun.RequiredExtensions, cnab.FileParameterExtensionKey)
				bun.Definitions["overridden"].ContentEncoding = "base64"
				require.NoError(t, p.FileSystem.WriteFile("/state", []byte("manual"), 0600))
			}

			var lookups []string
			p.Installations = parameterSourceOutputProvider{
				getLastOutput: func(_ context.Context, _, _, name string) (storage.Output, error) {
					lookups = append(lookups, name)
					if name == "overridden" {
						return storage.Output{}, storageError
					}
					return storage.Output{Value: []byte("from-source")}, tc.otherError
				},
			}

			got, err := p.finalizeParameters(context.Background(), storage.NewInstallation("dev", "app"), bun, cnab.ActionInstall, map[string]string{"overridden": tc.raw})
			assert.Equal(t, []string{"other"}, lookups, "only parameters without overrides should resolve their sources")
			switch {
			case tc.otherError != nil:
				assert.ErrorIs(t, err, tc.otherError)
			case tc.invalid:
				require.ErrorContains(t, err, "unable to convert parameter's overridden value")
			default:
				require.NoError(t, err)
				assert.Equal(t, map[string]interface{}{"overridden": tc.want, "other": "from-source"}, got)
			}
		})
	}
}
