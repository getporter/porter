package porter

import (
	"context"
	"errors"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	cnabtooci "get.porter.sh/porter/pkg/cnab/cnab-to-oci"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/cnabio/cnab-go/bundle/definition"
	"github.com/stretchr/testify/require"
)

// failIfPulled returns a MockPullBundle that fails the test immediately if
// invoked, for asserting that composeRequiredInterface didn't attempt a
// pull in cases where it shouldn't need to.
func failIfPulled(t *testing.T) func(context.Context, cnab.OCIReference, cnabtooci.RegistryOptions) (cnab.BundleReference, error) {
	t.Helper()
	return func(_ context.Context, ref cnab.OCIReference, _ cnabtooci.RegistryOptions) (cnab.BundleReference, error) {
		t.Fatalf("unexpected pull of %s", ref.String())
		return cnab.BundleReference{}, nil
	}
}

func TestGraphBuilder_ComposeRequiredInterface(t *testing.T) {
	t.Parallel()

	const dbRef = "localhost:5000/mysql:v1.0.0"

	baseDep := func(transform func(d *v2.Dependency)) v2.Dependency {
		d := v2.Dependency{Bundle: dbRef, Outputs: map[string]string{"connstr": "${outputs.connstr}"}}
		if transform != nil {
			transform(&d)
		}
		return d
	}

	t.Run("nil interface: requirement is exactly requiredOutputNames, no pull attempted", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", baseDep(nil), nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{Outputs: map[string]bundle.Output{"connstr": {}}}, got)
	})

	t.Run("document only: merges document definitions, no pull attempted", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Document: v2.DependencyInterfaceDocument{
				Outputs:     map[string]bundle.Output{"port": {}},
				Parameters:  map[string]bundle.Parameter{"logLevel": {}},
				Credentials: map[string]bundle.Credential{"token": {}},
			}}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs:     map[string]bundle.Output{"connstr": {}, "port": {}},
			Parameters:  map[string]bundle.Parameter{"logLevel": {}},
			Credentials: map[string]bundle.Credential{"token": {}},
		}, got)
	})

	t.Run("document only: declared definition wins over the base's zero-value entry on a name collision", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Document: v2.DependencyInterfaceDocument{
				Outputs: map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
			}}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs: map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
		}, got)
	})

	t.Run("reference only: pulls the referenced bundle and merges its definitions", func(t *testing.T) {
		t.Parallel()

		const interfaceRef = "localhost:5000/mysql-interface:v1.0.0"

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			interfaceRef: {Bundle: bundle.Bundle{
				Name:    "mysql-interface",
				Version: "1.0.0",
				Outputs: map[string]bundle.Output{"port": {}},
			}},
		})

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Reference: interfaceRef}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs: map[string]bundle.Output{"connstr": {}, "port": {}},
		}, got)
	})

	t.Run("reference only: referenced bundle's definition wins over the base's zero-value entry, and its Definitions map is carried through", func(t *testing.T) {
		t.Parallel()

		const interfaceRef = "localhost:5000/mysql-interface:v1.0.0"

		defs := definition.Definitions{
			"connstrDef": &definition.Schema{Type: "string"},
		}

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			interfaceRef: {Bundle: bundle.Bundle{
				Name:        "mysql-interface",
				Version:     "1.0.0",
				Outputs:     map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
				Definitions: defs,
			}},
		})

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Reference: interfaceRef}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs:     map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
			Definitions: defs,
		}, got)
	})

	t.Run("reference and document both set: returns the sentinel error, no pull attempted", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{
				Reference: "localhost:5000/mysql-interface:v1.0.0",
				Document:  v2.DependencyInterfaceDocument{Outputs: map[string]bundle.Output{"port": {}}},
			}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		_, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.ErrorIs(t, err, errInterfaceReferenceAndDocument)
	})

	t.Run("ID only: requirement is exactly requiredOutputNames, no pull attempted", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{ID: "mysql"}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{Outputs: map[string]bundle.Output{"connstr": {}}}, got)
	})

	t.Run("reference pull failure propagates as a plain error, not the sentinel", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{})

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Reference: "localhost:5000/missing-interface:v1.0.0"}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		_, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.Error(t, err)
		require.False(t, errors.Is(err, errInterfaceReferenceAndDocument))
	})

	t.Run("mapped parameters and credentials are part of the base interface", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		dep := baseDep(func(d *v2.Dependency) {
			d.Parameters = map[string]string{"database": "wordpress"}
			d.Credentials = map[string]string{"kubeconfig": "${bundle.credentials.kubeconfig}"}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, nil, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs:     map[string]bundle.Output{"connstr": {}},
			Parameters:  map[string]bundle.Parameter{"database": {}},
			Credentials: map[string]bundle.Credential{"kubeconfig": {}},
		}, got)
	})

	t.Run("base types come from the default bundle", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()

		stringSchema := &definition.Schema{Type: "string"}
		intSchema := &definition.Schema{Type: "integer"}
		defaultBun := cnab.NewBundle(bundle.Bundle{
			Outputs:     map[string]bundle.Output{"connstr": {Definition: "connstr-output", Path: "/cnab/app/outputs/connstr"}},
			Parameters:  map[string]bundle.Parameter{"port": {Definition: "port-parameter", Required: true}},
			Credentials: map[string]bundle.Credential{"kubeconfig": {Required: true}},
			Definitions: definition.Definitions{"connstr-output": stringSchema, "port-parameter": intSchema},
		})

		dep := baseDep(func(d *v2.Dependency) {
			// "typo" isn't defined by the default bundle
			d.Parameters = map[string]string{"port": "3306", "typo": "x"}
			d.Credentials = map[string]string{"kubeconfig": "${bundle.credentials.kubeconfig}"}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, nil, &defaultBun, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, cnab.InterfaceRequirement{
			Outputs:     map[string]bundle.Output{"connstr": {Definition: "connstr-output"}},
			Parameters:  map[string]bundle.Parameter{"port": {Definition: "port-parameter"}, "typo": {}},
			Credentials: map[string]bundle.Credential{"kubeconfig": {}},
			Definitions: definition.Definitions{"connstr-output": stringSchema, "port-parameter": intSchema},
		}, got)
	})

	t.Run("document definitions come from the parent bundle and don't clash with the default bundle's", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()

		defaultBun := cnab.NewBundle(bundle.Bundle{
			Outputs:     map[string]bundle.Output{"connstr": {Definition: "value"}},
			Definitions: definition.Definitions{"value": &definition.Schema{Type: "string"}},
		})
		parentDefs := definition.Definitions{"value": &definition.Schema{Type: "integer"}}

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Document: v2.DependencyInterfaceDocument{
				Outputs: map[string]bundle.Output{"port": {Definition: "value"}},
			}}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, parentDefs, &defaultBun, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, map[string]bundle.Output{"connstr": {Definition: "value"}, "port": {Definition: "value-2"}}, got.Outputs)
		require.Equal(t, definition.Definitions{
			"value":   &definition.Schema{Type: "string"},
			"value-2": &definition.Schema{Type: "integer"},
		}, got.Definitions)
		require.Equal(t, "value", dep.Interface.Document.Outputs["port"].Definition, "the declared document must not be modified")
	})

	t.Run("declared type wins over the default bundle's", func(t *testing.T) {
		t.Parallel()

		p := NewTestPorter(t)
		defer p.Close()

		defaultBun := cnab.NewBundle(bundle.Bundle{
			Outputs:     map[string]bundle.Output{"connstr": {Definition: "default-def"}},
			Definitions: definition.Definitions{"default-def": &definition.Schema{Type: "string"}},
		})
		parentDefs := definition.Definitions{"declared-def": &definition.Schema{Type: "integer"}}

		dep := baseDep(func(d *v2.Dependency) {
			d.Interface = &v2.DependencyInterface{Document: v2.DependencyInterfaceDocument{
				Outputs: map[string]bundle.Output{"connstr": {Definition: "declared-def"}},
			}}
		})

		builder := NewGraphBuilder(p.Porter, 10)
		got, err := builder.composeRequiredInterface(context.Background(), "db", dep, nil, parentDefs, &defaultBun, ExplainOpts{})
		require.NoError(t, err)
		require.Equal(t, "declared-def", got.Outputs["connstr"].Definition)
		require.Equal(t, "integer", got.Definitions["declared-def"].Type)
	})
}
