package porter

import (
	"context"
	"fmt"
	"testing"
	"time"

	"get.porter.sh/porter/pkg/cnab"
	cnabtooci "get.porter.sh/porter/pkg/cnab/cnab-to-oci"
	depsv1 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v1"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	"get.porter.sh/porter/pkg/experimental"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMockPullBundle returns a MockPullBundle func that serves bundle
// definitions from the given map, keyed by the exact OCI reference string.
func newMockPullBundle(bundles map[string]cnab.ExtendedBundle) func(context.Context, cnab.OCIReference, cnabtooci.RegistryOptions) (cnab.BundleReference, error) {
	return func(_ context.Context, ref cnab.OCIReference, _ cnabtooci.RegistryOptions) (cnab.BundleReference, error) {
		bun, ok := bundles[ref.String()]
		if !ok {
			return cnab.BundleReference{}, fmt.Errorf("no mock bundle registered for %s", ref.String())
		}
		return cnab.BundleReference{Reference: ref, Definition: bun}, nil
	}
}

func v1TestBundle(name string, requires map[string]depsv1.Dependency) cnab.ExtendedBundle {
	custom := map[string]any{}
	if len(requires) > 0 {
		custom[cnab.DependenciesV1ExtensionKey] = depsv1.Dependencies{Requires: requires}
	}
	return cnab.ExtendedBundle{Bundle: bundle.Bundle{Name: name, Version: "1.0.0", Custom: custom}}
}

func v2TestBundle(name string, requires map[string]v2.Dependency) cnab.ExtendedBundle {
	custom := map[string]any{}
	if len(requires) > 0 {
		custom[cnab.DependenciesV2ExtensionKey] = v2.Dependencies{Requires: requires}
	}
	return cnab.ExtendedBundle{Bundle: bundle.Bundle{Name: name, Version: "1.0.0", Custom: custom}}
}

func leafTestBundle(name string) cnab.ExtendedBundle {
	return cnab.ExtendedBundle{Bundle: bundle.Bundle{Name: name, Version: "1.0.0"}}
}

func countEdges(edges []Edge, kind EdgeKind) int {
	n := 0
	for _, e := range edges {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func TestGraphBuilder_NodeDedup(t *testing.T) {
	t.Parallel()

	leaf := leafTestBundle("mysql")

	t.Run("v2 non-shareable dependencies never collapse, even with identical content", func(t *testing.T) {
		t.Parallel()

		// Neither declares a sharing block, so SharingMode defaults to
		// false: per the dependencies v2 extension, "the dependency cannot
		// be shared, even within the same dependency graph" -- so db1 and
		// db2 must each get their own node despite matching content.
		root := v2TestBundle("root", map[string]v2.Dependency{
			"db1": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}},
			"db2": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/mysql:v1.0.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		// root + two distinct (never-shared) mysql nodes
		assert.Len(t, graph.Nodes, 3)
		assert.Equal(t, 2, countEdges(graph.Edges, EdgeKindRequires))

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 2)
		aliases := []string{deps[0].Alias, deps[1].Alias}
		assert.ElementsMatch(t, []string{"db1", "db2"}, aliases)
		assert.Equal(t, deps[0].Reference, deps[1].Reference)
	})

	t.Run("v2 shareable dependencies with matching group collapse to one node", func(t *testing.T) {
		t.Parallel()

		// Both opt into sharing, with the same group name, so per spec
		// they're the same instance despite being declared under two
		// different aliases.
		shared := v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "app-db"}}
		root := v2TestBundle("root", map[string]v2.Dependency{
			"db1": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}, Sharing: shared},
			"db2": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}, Sharing: shared},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/mysql:v1.0.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		// root + one deduped mysql node
		assert.Len(t, graph.Nodes, 2)
		// but two requires-edges, one per alias
		assert.Equal(t, 2, countEdges(graph.Edges, EdgeKindRequires))

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 2)
		aliases := []string{deps[0].Alias, deps[1].Alias}
		assert.ElementsMatch(t, []string{"db1", "db2"}, aliases)
		assert.Equal(t, deps[0].Reference, deps[1].Reference)
	})

	t.Run("v2 shareable dependencies with different groups produce distinct nodes", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db1": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}, Sharing: v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "group-a"}}},
			"db2": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app"}, Sharing: v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "group-b"}}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/mysql:v1.0.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		// root + two distinct mysql nodes (different sharing groups)
		assert.Len(t, graph.Nodes, 3)
	})

	t.Run("different parameters produce distinct nodes", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db1": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app1"}},
			"db2": {Bundle: "localhost:5000/mysql:v1.0.0", Parameters: map[string]string{"db-name": "app2"}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/mysql:v1.0.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		// root + two distinct mysql nodes (different parameters)
		assert.Len(t, graph.Nodes, 3)
	})

	t.Run("v1 dependencies always dedupe by content (no sharing concept)", func(t *testing.T) {
		t.Parallel()

		root := v1TestBundle("root", map[string]depsv1.Dependency{
			"db1": {Bundle: "localhost:5000/mysql:v1.0.0"},
			"db2": {Bundle: "localhost:5000/mysql:v1.0.0"},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/mysql:v1.0.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		// root + one deduped mysql node
		assert.Len(t, graph.Nodes, 2)
		assert.Equal(t, 2, countEdges(graph.Edges, EdgeKindRequires))
	})
}

func TestGraphBuilder_WiringEdges(t *testing.T) {
	t.Parallel()

	// Mirrors the real sibling-wiring example in
	// pkg/cnab/config-adapter/testdata/myenv-depsv2.bundle.json
	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.2.3",
			Credentials: map[string]string{
				"db-connstr": "${bundle.dependencies.infra.outputs.mysql-connstr}",
			},
		},
		"infra": {
			Bundle: "localhost:5000/myinfra:v0.1.0",
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	leaf := leafTestBundle("leaf")
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.2.3":   leaf,
		"localhost:5000/myinfra:v0.1.0": leaf,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	require.Equal(t, 1, countEdges(graph.Edges, EdgeKindWiring))
	for _, e := range graph.Edges {
		if e.Kind != EdgeKindWiring {
			continue
		}
		require.NotNil(t, e.Detail)
		assert.Equal(t, "credentials", e.Detail.Field)
		assert.Equal(t, "db-connstr", e.Detail.FieldName)
		assert.Equal(t, "mysql-connstr", e.Detail.SourceOutput)
	}

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	var appDep *InspectableDependency
	for i := range deps {
		if deps[i].Alias == "app" {
			appDep = &deps[i]
		}
	}
	require.NotNil(t, appDep)
	require.Len(t, appDep.WiringEdges, 1)
	assert.Equal(t, "infra", appDep.WiringEdges[0].SourceDependencyAlias)
	assert.Equal(t, "mysql-connstr", appDep.WiringEdges[0].SourceOutput)
}

func TestGraphBuilder_V1BundlesNeverProduceWiringEdges(t *testing.T) {
	t.Parallel()

	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"mysql": {Bundle: "localhost:5000/mysql:v1.0.0"},
		"nginx": {Bundle: "localhost:5000/nginx:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	leaf := leafTestBundle("leaf")
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/mysql:v1.0.0": leaf,
		"localhost:5000/nginx:v1.0.0": leaf,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	assert.Equal(t, 0, countEdges(graph.Edges, EdgeKindWiring))
}

func TestGraphBuilder_CycleDetection_Requires(t *testing.T) {
	t.Parallel()

	aBun := v1TestBundle("a", map[string]depsv1.Dependency{
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})
	bBun := v1TestBundle("b", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})
	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var cycleErr ErrDependencyCycle
	require.ErrorAs(t, err, &cycleErr)
	// Both cycle participants should be reported (not just the one node
	// where the cycle happened to be detected while pulling), plus "root"
	// itself, which also can never be ordered since it transitively depends
	// on the unresolvable a/b pair.
	assert.ElementsMatch(t, []string{"localhost:5000/a:v1.0.0", "localhost:5000/b:v1.0.0", "root"}, cycleErr.Remaining)
}

// TestGraphBuilder_CycleDetection_NonShareableSelfReference covers a mutual
// requires cycle built entirely from v2 dependencies with SharingMode=false
// (the default): a and b requiring each other must never collapse onto a
// shared node by content (see TestGraphBuilder_NodeDedup), yet the recursion
// still needs to recognize b's "a" as the *same* content already being
// expanded by an in-progress ancestor -- otherwise this would recurse
// forever (bounded only by silently hitting maxDepth) instead of reporting
// ErrDependencyCycle.
func TestGraphBuilder_CycleDetection_NonShareableSelfReference(t *testing.T) {
	t.Parallel()

	aBun := v2TestBundle("a", map[string]v2.Dependency{
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})
	bBun := v2TestBundle("b", map[string]v2.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})
	root := v2TestBundle("root", map[string]v2.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var cycleErr ErrDependencyCycle
	require.ErrorAs(t, err, &cycleErr)
	assert.ElementsMatch(t, []string{"localhost:5000/a:v1.0.0", "localhost:5000/b:v1.0.0", "root"}, cycleErr.Remaining)
}

// TestGraphBuilder_SelfReferentialWiringIsAWarningNotACycle covers a
// dependency's own field referencing its own alias (a plausible copy-paste
// typo) -- this must not be treated as a valid wiring edge (which would
// create an unresolvable self-loop and hard-fail the whole graph), but as a
// scoped warning on that node, same as any other invalid wiring reference.
func TestGraphBuilder_SelfReferentialWiringIsAWarningNotACycle(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.app.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err, "a self-referential wiring value should be a warning, not a cycle failure")

	assert.Equal(t, 0, countEdges(graph.Edges, EdgeKindWiring))

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	require.Len(t, deps[0].Warnings, 1)
	assert.Contains(t, deps[0].Warnings[0], "app")
	assert.Contains(t, deps[0].Warnings[0], "its own output")
}

// TestGraphBuilder_WiringEdgesAreDeterministicallyOrdered guards against the
// wiring-edge order flapping between runs due to Go's randomized map
// iteration -- extractWiringRefs must sort its output.
func TestGraphBuilder_WiringEdgesAreDeterministicallyOrdered(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"db-connstr": "${bundle.dependencies.infra.outputs.mysql-connstr}",
			},
			Outputs: map[string]string{
				"endpoint": "${bundle.dependencies.infra.outputs.ip}",
			},
		},
		"infra": {
			Bundle: "localhost:5000/myinfra:v0.1.0",
		},
	})

	leaf := leafTestBundle("leaf")

	var first []WiringEdgeSummary
	for range 20 {
		p := NewTestPorter(t)
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/myapp:v1.0.0":   leaf,
			"localhost:5000/myinfra:v0.1.0": leaf,
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)
		p.Close()

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		var appDep *InspectableDependency
		for j := range deps {
			if deps[j].Alias == "app" {
				appDep = &deps[j]
			}
		}
		require.NotNil(t, appDep)
		require.Len(t, appDep.WiringEdges, 2)

		if first == nil {
			first = appDep.WiringEdges
			continue
		}
		assert.Equal(t, first, appDep.WiringEdges, "wiring edge order must be deterministic across runs")
	}
}

// TestGraphBuilder_CycleDetection_Wiring constructs a cycle that only exists
// once requires-edges and wiring-edges are combined: under root's dependency
// "x", siblings "y" and "z" are declared; y's credential is wired from z's
// output (edge y->z), and z's own bundle also depends on y with an
// identical definition so it dedupes to the same node (edge z->y). Neither
// edge alone is a cycle; together, y->z->y is.
func TestGraphBuilder_CycleDetection_Wiring(t *testing.T) {
	t.Parallel()

	// Two siblings under the same parent, each sourcing a credential from
	// the other's output: a cycle made only of wiring edges. (Wiring
	// references resolve against the declaring bundle, so the same text
	// under different parents is never the same instance and can't be used
	// to fold a cycle back onto itself.)
	root := v2TestBundle("root", map[string]v2.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0", Credentials: map[string]string{"c": "${bundle.dependencies.b.outputs.o}"}},
		"b": {Bundle: "localhost:5000/b:v1.0.0", Credentials: map[string]string{"c": "${bundle.dependencies.a.outputs.o}"}},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": leafTestBundle("a"),
		"localhost:5000/b:v1.0.0": leafTestBundle("b"),
	})

	builder := NewGraphBuilder(p.Porter, 10)
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var cycleErr ErrDependencyCycle
	require.ErrorAs(t, err, &cycleErr)
}

func TestGraphBuilder_LegitimateDiamondIsNotACycle(t *testing.T) {
	t.Parallel()

	cBun := leafTestBundle("c")
	aBun := v1TestBundle("a", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	bBun := v1TestBundle("b", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
		"localhost:5000/c:v1.0.0": cBun,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	// root, a, b, c -- c is deduped, not duplicated
	assert.Len(t, graph.Nodes, 4)

	order, err := graph.TopologicalOrder()
	require.NoError(t, err)

	indexOf := func(ref string) int {
		for i, n := range order {
			if n.Key.Reference == ref {
				return i
			}
		}
		t.Fatalf("node %s not found in topological order", ref)
		return -1
	}

	cIdx := indexOf("localhost:5000/c:v1.0.0")
	aIdx := indexOf("localhost:5000/a:v1.0.0")
	bIdx := indexOf("localhost:5000/b:v1.0.0")
	assert.Less(t, cIdx, aIdx, "c must be ordered before a")
	assert.Less(t, cIdx, bIdx, "c must be ordered before b")

	// The root node should be last: it (transitively) depends on everything.
	assert.True(t, order[len(order)-1].Key.IsRoot, "root should be resolved last")
}

func TestGraphBuilder_MaxDepth(t *testing.T) {
	t.Parallel()

	bBun := v1TestBundle("b", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	aBun := v1TestBundle("a", map[string]depsv1.Dependency{
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})
	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
		"localhost:5000/c:v1.0.0": leafTestBundle("c"),
	})

	// maxDepth=2 allows depth-0 (a) and depth-1 (b) to be labeled, but must
	// not expand b's own dependencies (which would be depth-2).
	builder := NewGraphBuilder(p.Porter, 2)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 2})
	require.NoError(t, err)

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	assert.Equal(t, "a", deps[0].Alias)
	assert.Equal(t, 0, deps[0].Depth)
	require.Len(t, deps[0].Dependencies, 1)
	assert.Equal(t, "b", deps[0].Dependencies[0].Alias)
	assert.Equal(t, 1, deps[0].Dependencies[0].Depth)
	assert.Len(t, deps[0].Dependencies[0].Dependencies, 0, "should not traverse beyond max depth")
}

func TestGraphBuilder_SoftResolutionFailurePreserved(t *testing.T) {
	t.Parallel()

	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"missing": {Bundle: "localhost:5000/missing:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		// intentionally empty: "missing" has no registered mock bundle
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err, "a single dependency's pull failure should not abort the whole graph build")

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	assert.True(t, deps[0].ResolutionFailed)
	assert.NotEmpty(t, deps[0].ResolutionError)
	assert.Len(t, deps[0].Dependencies, 0)

	_, err = graph.TopologicalOrder()
	assert.NoError(t, err, "a failed node with no outgoing edges should not block topological ordering")
}

func TestGraphBuilder_DanglingWiringReference(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.doesnotexist.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err, "a dangling wiring reference should be a warning, not a hard failure")

	assert.Equal(t, 0, countEdges(graph.Edges, EdgeKindWiring))

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	require.Len(t, deps[0].Warnings, 1)
	assert.Contains(t, deps[0].Warnings[0], "doesnotexist")
}

// TestGraphBuilder_RootOutputReferenceIsAWarning covers a dependency's field
// referencing the ROOT bundle's own output via the long-form syntax
// (`${bundle.outputs.X}`), an easy typo for the valid short-form
// (`${outputs.X}`, meaning the dependency's own output). This can never be
// resolved (dependencies run before the root bundle produces outputs), so it
// must be surfaced as a warning rather than silently vanishing.
func TestGraphBuilder_RootOutputReferenceIsAWarning(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Parameters: map[string]string{
				"x": "${bundle.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err, "a root-output reference should be a warning, not a hard failure")

	assert.Equal(t, 0, countEdges(graph.Edges, EdgeKindWiring))

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	require.Len(t, deps[0].Warnings, 1)
	assert.Contains(t, deps[0].Warnings[0], "root bundle's own output")
}

// TestGraphBuilder_StrictMode_DanglingWiringReferenceFails covers the same
// fixture as TestGraphBuilder_DanglingWiringReference, but with strict mode
// enabled: the dangling reference must become a hard ErrDanglingWiringReference
// instead of a Node.Warnings entry.
func TestGraphBuilder_StrictMode_DanglingWiringReferenceFails(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.doesnotexist.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var wiringErr ErrDanglingWiringReference
	require.ErrorAs(t, err, &wiringErr)
	assert.Equal(t, "app", wiringErr.DependencyAlias)
	assert.Equal(t, "credentials", wiringErr.Field)
	assert.Equal(t, "conn", wiringErr.FieldName)
	assert.Equal(t, "doesnotexist", wiringErr.TargetAlias)
	assert.Equal(t, "foo", wiringErr.SourceOutput)
	assert.False(t, wiringErr.SelfReference)
	assert.False(t, wiringErr.RootOutput)
}

func TestGraphBuilder_StrictMode_LongFormSelfOutputSucceeds(t *testing.T) {
	t.Parallel()

	const dbRef = "localhost:5000/mysql:v1.0.0"

	root := v2TestBundle("root", map[string]v2.Dependency{
		"db": {Bundle: dbRef, Outputs: map[string]string{"connstr": "${bundle.dependencies.db.outputs.connstr}"}},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

	graph, err := NewGraphBuilder(p.Porter, 10).WithStrictWiring().
		BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)
	assert.Zero(t, countEdges(graph.Edges, EdgeKindWiring))
}

// TestGraphBuilder_StrictMode_SelfReferenceFails covers the same fixture as
// TestGraphBuilder_SelfReferentialWiringIsAWarningNotACycle, but with strict
// mode enabled.
func TestGraphBuilder_StrictMode_SelfReferenceFails(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.app.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var wiringErr ErrDanglingWiringReference
	require.ErrorAs(t, err, &wiringErr)
	assert.True(t, wiringErr.SelfReference)
	assert.Equal(t, "app", wiringErr.DependencyAlias)
	assert.Equal(t, "foo", wiringErr.SourceOutput)
}

// TestGraphBuilder_StrictMode_RootOutputReferenceFails covers the same
// fixture as TestGraphBuilder_RootOutputReferenceIsAWarning, but with strict
// mode enabled.
func TestGraphBuilder_StrictMode_RootOutputReferenceFails(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Parameters: map[string]string{
				"x": "${bundle.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var wiringErr ErrDanglingWiringReference
	require.ErrorAs(t, err, &wiringErr)
	assert.True(t, wiringErr.RootOutput)
	assert.Contains(t, wiringErr.RawMatch, "bundle.outputs.foo")
}

// TestGraphBuilder_StrictMode_NestedDanglingReferenceFails confirms strict
// mode validates wiring at every level of the tree, not just the root
// bundle's own Requires map: the dangling reference here belongs to "svc",
// a dependency of the root, not to the root itself.
func TestGraphBuilder_StrictMode_NestedDanglingReferenceFails(t *testing.T) {
	t.Parallel()

	svcBun := v2TestBundle("svc", map[string]v2.Dependency{
		"inner": {
			Bundle: "localhost:5000/inner:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.doesnotexist.outputs.foo}",
			},
		},
	})
	root := v2TestBundle("root", map[string]v2.Dependency{
		"svc": {Bundle: "localhost:5000/svc:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/svc:v1.0.0":   svcBun,
		"localhost:5000/inner:v1.0.0": leafTestBundle("inner"),
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.Error(t, err)
	var wiringErr ErrDanglingWiringReference
	require.ErrorAs(t, err, &wiringErr)
	assert.Equal(t, "inner", wiringErr.DependencyAlias)
	assert.Equal(t, "doesnotexist", wiringErr.TargetAlias)
	assert.Equal(t, "foo", wiringErr.SourceOutput)
}

// TestGraphBuilder_StrictMode_NonStrictUnaffected proves strict mode is
// fully opt-in: the exact same dangling-reference fixture, without
// WithStrictWiring, must still just warn (inspect/explain's existing
// behavior, byte-for-byte unchanged).
func TestGraphBuilder_StrictMode_NonStrictUnaffected(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.0.0",
			Credentials: map[string]string{
				"conn": "${bundle.dependencies.doesnotexist.outputs.foo}",
			},
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.0.0": leafTestBundle("app"),
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 1)
	require.Len(t, deps[0].Warnings, 1)
	assert.Contains(t, deps[0].Warnings[0], "doesnotexist")
}

// TestGraphBuilder_StrictMode_V1BundleNeverFails confirms strict mode's
// wiring validation is a no-op for v1 bundles, which structurally have no
// wiring fields to be dangling in the first place. Strict mode's max-depth
// enforcement is unrelated to v1/v2 and still applies to v1 graphs -- see
// TestGraphBuilder_StrictMode_MaxDepthExceededFails, which uses v1 fixtures.
func TestGraphBuilder_StrictMode_V1BundleNeverFails(t *testing.T) {
	t.Parallel()

	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"mysql": {Bundle: "localhost:5000/mysql:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/mysql:v1.0.0": leafTestBundle("mysql"),
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)
}

// TestGraphBuilder_StrictMode_ValidWiringSucceeds confirms a well-formed
// wiring graph is entirely unaffected by strict mode.
func TestGraphBuilder_StrictMode_ValidWiringSucceeds(t *testing.T) {
	t.Parallel()

	root := v2TestBundle("root", map[string]v2.Dependency{
		"app": {
			Bundle: "localhost:5000/myapp:v1.2.3",
			Credentials: map[string]string{
				"db-connstr": "${bundle.dependencies.infra.outputs.mysql-connstr}",
			},
		},
		"infra": {
			Bundle: "localhost:5000/myinfra:v0.1.0",
		},
	})

	p := NewTestPorter(t)
	defer p.Close()
	leaf := leafTestBundle("leaf")
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/myapp:v1.2.3":   leaf,
		"localhost:5000/myinfra:v0.1.0": leaf,
	})

	builder := NewGraphBuilder(p.Porter, 10).WithStrictWiring()
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, countEdges(graph.Edges, EdgeKindWiring))
}

// TestGraphBuilder_StrictMode_MaxDepthExceededFails covers the same fixture
// as TestGraphBuilder_MaxDepth, but with strict mode enabled: a dependency
// graph that can't be fully resolved within the depth bound must hard-fail
// install/upgrade rather than silently truncate.
func TestGraphBuilder_StrictMode_MaxDepthExceededFails(t *testing.T) {
	t.Parallel()

	bBun := v1TestBundle("b", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	aBun := v1TestBundle("a", map[string]depsv1.Dependency{
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})
	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"},
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
		"localhost:5000/c:v1.0.0": leafTestBundle("c"),
	})

	builder := NewGraphBuilder(p.Porter, 2).WithStrictWiring()
	_, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 2})
	require.Error(t, err)
	var depthErr ErrMaxDependencyDepthExceeded
	require.ErrorAs(t, err, &depthErr)
	assert.Equal(t, 2, depthErr.MaxDepth)
}

// TestGraphBuilder_DiamondAtDifferentDepthsIsRelabeledCorrectly reuses a
// cached (memoized) subtree for the same shared dependency reached at two
// DIFFERENT depths, and checks that the depth-relabeling on reuse is
// correct all the way down into the shared node's own nested dependencies,
// not just the shared node itself.
func TestGraphBuilder_DiamondAtDifferentDepthsIsRelabeledCorrectly(t *testing.T) {
	t.Parallel()

	dBun := leafTestBundle("d")
	cBun := v1TestBundle("c", map[string]depsv1.Dependency{
		"d": {Bundle: "localhost:5000/d:v1.0.0"},
	})
	bBun := v1TestBundle("b", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	aBun := v1TestBundle("a", map[string]depsv1.Dependency{
		"b": {Bundle: "localhost:5000/b:v1.0.0"},
	})
	eBun := v1TestBundle("e", map[string]depsv1.Dependency{
		"c": {Bundle: "localhost:5000/c:v1.0.0"},
	})
	root := v1TestBundle("root", map[string]depsv1.Dependency{
		"a": {Bundle: "localhost:5000/a:v1.0.0"}, // root -> a -> b -> c -> d (c at depth 2, d at depth 3)
		"e": {Bundle: "localhost:5000/e:v1.0.0"}, // root -> e -> c -> d (c at depth 1, d at depth 2)
	})

	p := NewTestPorter(t)
	defer p.Close()
	p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
		"localhost:5000/a:v1.0.0": aBun,
		"localhost:5000/b:v1.0.0": bBun,
		"localhost:5000/c:v1.0.0": cBun,
		"localhost:5000/d:v1.0.0": dBun,
		"localhost:5000/e:v1.0.0": eBun,
	})

	builder := NewGraphBuilder(p.Porter, 10)
	graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	// c is deduped to a single node despite being reached at two depths.
	assert.Len(t, graph.Nodes, 6) // root, a, b, c, d, e

	deps := graphToInspectableDependencies(graph, graph.Root, 0)
	require.Len(t, deps, 2)

	var aDep, eDep *InspectableDependency
	for i := range deps {
		switch deps[i].Alias {
		case "a":
			aDep = &deps[i]
		case "e":
			eDep = &deps[i]
		}
	}
	require.NotNil(t, aDep)
	require.NotNil(t, eDep)

	// root -> a(0) -> b(1) -> c(2) -> d(3)
	bDep := aDep.Dependencies[0]
	assert.Equal(t, "b", bDep.Alias)
	assert.Equal(t, 1, bDep.Depth)
	cUnderB := bDep.Dependencies[0]
	assert.Equal(t, "c", cUnderB.Alias)
	assert.Equal(t, 2, cUnderB.Depth)
	dUnderB := cUnderB.Dependencies[0]
	assert.Equal(t, "d", dUnderB.Alias)
	assert.Equal(t, 3, dUnderB.Depth)

	// root -> e(0) -> c(1) -> d(2)
	cUnderE := eDep.Dependencies[0]
	assert.Equal(t, "c", cUnderE.Alias)
	assert.Equal(t, 1, cUnderE.Depth)
	dUnderE := cUnderE.Dependencies[0]
	assert.Equal(t, "d", dUnderE.Alias)
	assert.Equal(t, 2, dUnderE.Depth)
}

// TestGraphBuilder_ExistingInstallation covers #2627: resolving a v2
// dependency to an already-installed installation instead of pulling a new
// instance of its bundle, scoped (per the current implementation) to
// dependencies that don't declare a bundle Interface.
func TestGraphBuilder_ExistingInstallation(t *testing.T) {
	t.Parallel()

	const dbRef = "localhost:5000/mysql:v1.0.0"
	shared := v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "app-db"}}

	// newCandidate builds an installed installation that matches dbRef and
	// the "app-db" sharing group, for tests to adjust via transform.
	newCandidate := func(namespace string, transform func(i *storage.Installation)) storage.Installation {
		i := storage.NewInstallation(namespace, "db")
		i.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Tag: "v1.0.0"}
		installedAt := time.Now()
		i.Status.Installed = &installedAt
		i.SetLabel(sharingGroupLabel, "app-db")
		if transform != nil {
			transform(&i)
		}
		return i
	}

	t.Run("matches and reuses an existing installation", func(t *testing.T) {
		t.Parallel()

		// db promotes its own "connstr" output to the parent, so a
		// candidate must have that output recorded to be reusable.
		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared, Outputs: map[string]string{"connstr": "${outputs.connstr}"}},
		})

		p := NewTestPorter(t)
		defer p.Close()

		candidate := p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: "connstr", ResultID: "1"})

		// Deliberately no mock registered for dbRef: TestRegistry.PullBundle
		// falls back to returning an empty bundle rather than erroring when
		// unmocked, so ResolvedInstallation being set below (rather than
		// ResolutionFailed) is what actually proves the pull was skipped.
		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		assert.Len(t, graph.Nodes, 2) // root + db
		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
		assert.Empty(t, deps[0].Dependencies)
	})

	t.Run("dependency declaring an interface always pulls when the experimental flag is disabled", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared, Interface: &v2.DependencyInterface{ID: "mysql"}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("dependency declaring an ID-only interface reuses when the experimental flag is enabled", func(t *testing.T) {
		t.Parallel()

		// db declares an interface but promotes no outputs to the parent
		// and nothing is wired from it, so composeRequiredInterface (#2626)
		// contributes nothing beyond the empty requiredOutputNames -- the
		// candidate's exact bundle content already guarantees it satisfies
		// whatever ID the dependency declares (findExistingInstallation
		// only ever considers candidates running that same content), so
		// this reuses instead of pulling once the flag is on.
		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared, Interface: &v2.DependencyInterface{ID: "mysql"}},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})

	t.Run("dependency with interface.document requiring an output the candidate lacks falls back to pull", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:  dbRef,
				Sharing: shared,
				Interface: &v2.DependencyInterface{
					Document: v2.DependencyInterfaceDocument{
						Outputs: map[string]bundle.Output{"port": {}},
					},
				},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		// candidate never recorded "port", the output interface.document requires
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("dependency with interface.document reuses when the candidate has all required outputs", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:  dbRef,
				Sharing: shared,
				Interface: &v2.DependencyInterface{
					Document: v2.DependencyInterfaceDocument{
						Outputs: map[string]bundle.Output{"port": {}},
					},
				},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		candidate := p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: "port", ResultID: "1"})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})

	t.Run("dependency with interface.reference pulls the reference to determine required outputs", func(t *testing.T) {
		t.Parallel()

		const interfaceRef = "localhost:5000/mysql-interface:v1.0.0"

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:    dbRef,
				Sharing:   shared,
				Interface: &v2.DependencyInterface{Reference: interfaceRef},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		candidate := p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: "port", ResultID: "1"})
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			interfaceRef: {Bundle: bundle.Bundle{Name: "mysql-interface", Version: "1.0.0", Outputs: map[string]bundle.Output{"port": {}}}},
		})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})

	t.Run("composeRequiredInterface pull error falls back to the normal dependency pull", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:    dbRef,
				Sharing:   shared,
				Interface: &v2.DependencyInterface{Reference: "localhost:5000/missing-interface:v1.0.0"},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		// dbRef itself resolves fine; only the interface reference is unmocked and errors.
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("interface.reference and interface.document both set fails the node, no fallback pull attempted", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:  dbRef,
				Sharing: shared,
				Interface: &v2.DependencyInterface{
					Reference: "localhost:5000/mysql-interface:v1.0.0",
					Document:  v2.DependencyInterfaceDocument{Outputs: map[string]bundle.Output{"port": {}}},
				},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestRegistry.MockPullBundle = failIfPulled(t)

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.True(t, deps[0].ResolutionFailed)
		assert.Contains(t, deps[0].ResolutionError, "reference and a document")
	})

	t.Run("dependency with interface.document overlapping a base-wired output name still reuses", func(t *testing.T) {
		t.Parallel()

		// db promotes "connstr" via wiring (the base interface, inferred from
		// usage) AND interface.document separately declares an output of the
		// same name with a real definition -- exercising
		// composeRequiredInterface's declared-on-top-of-base merge (#2685)
		// where the same name appears on both sides. The merge must still
		// produce a single "connstr" requirement (not error, not a
		// duplicate-key problem) and resolve exactly as it would if only
		// wiring had produced it.
		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:  dbRef,
				Sharing: shared,
				Outputs: map[string]string{"connstr": "${outputs.connstr}"},
				Interface: &v2.DependencyInterface{
					Document: v2.DependencyInterfaceDocument{
						Outputs: map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
					},
				},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		candidate := p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: "connstr", ResultID: "1"})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})

	t.Run("dependency with interface.document overlapping a base-wired output name still falls back to pull when the candidate lacks it", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {
				Bundle:  dbRef,
				Sharing: shared,
				Outputs: map[string]string{"connstr": "${outputs.connstr}"},
				Interface: &v2.DependencyInterface{
					Document: v2.DependencyInterfaceDocument{
						Outputs: map[string]bundle.Output{"connstr": {Definition: "connstrDef", Path: "/cnab/app/outputs/connstr"}},
					},
				},
			},
		})

		p := NewTestPorter(t)
		p.SetExperimentalFlags(experimental.FlagDependenciesV2)
		defer p.Close()
		// candidate never recorded "connstr"
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("non-shareable dependency always pulls", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", func(i *storage.Installation) {
			i.SetLabel(sharingGroupLabel, "")
		}))
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("mismatched sharing group falls back to pull", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "other-group"}}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil)) // labeled "app-db", not "other-group"
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("output consumed by a root parameter source is required", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared},
		})
		var sources cnab.ParameterSources
		sources.SetParameterFromDependencyOutput("tls-cert", "db", "cert")
		root.Custom[cnab.ParameterSourcesExtensionKey] = sources

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil)) // no "cert" output recorded
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("reuses when an output consumed by a root parameter source is present", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared},
		})
		var sources cnab.ParameterSources
		sources.SetParameterFromDependencyOutput("tls-cert", "db", "cert")
		root.Custom[cnab.ParameterSourcesExtensionKey] = sources

		p := NewTestPorter(t)
		defer p.Close()
		candidate := p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: "cert", ResultID: "1"})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})

	// Consumers of a shared dependency use one node, so an installation is
	// only reused when it has the outputs that all of them require.
	needs := func(output string) v2.Dependency {
		return v2.Dependency{Bundle: dbRef, Sharing: shared, Outputs: map[string]string{output: "${outputs." + output + "}"}}
	}
	withOutputs := func(p *TestPorter, name string, outputs ...string) {
		candidate := p.TestInstallations.CreateInstallation(newCandidate("", func(i *storage.Installation) {
			i.Name = name
		}))
		for _, output := range outputs {
			p.TestInstallations.CreateOutput(storage.Output{Namespace: candidate.Namespace, Installation: candidate.Name, Name: output, ResultID: "1"})
		}
	}

	t.Run("shared node is pulled when an installation lacks a later alias's output", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{"db1": needs("connstr"), "db2": needs("cert")})

		p := NewTestPorter(t)
		defer p.Close()
		withOutputs(p, "db", "connstr")
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		assert.Len(t, graph.Nodes, 2) // root + db
		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 2)
		assert.Empty(t, deps[0].ResolvedInstallation)
		assert.Empty(t, deps[1].ResolvedInstallation)
	})

	t.Run("shared node reuses the installation that has every alias's outputs", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{"db1": needs("connstr"), "db2": needs("cert")})

		p := NewTestPorter(t)
		defer p.Close()
		withOutputs(p, "db", "connstr")
		withOutputs(p, "db-full", "connstr", "cert")

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 2)
		assert.Equal(t, "/db-full", deps[0].ResolvedInstallation)
		assert.Equal(t, "/db-full", deps[1].ResolvedInstallation)
	})

	t.Run("shared node is pulled when an installation lacks another parent's output", func(t *testing.T) {
		t.Parallel()

		const webRef = "localhost:5000/web:v1.0.0"
		// "a-db" sorts before "web", so it picks the installation first
		root := v2TestBundle("root", map[string]v2.Dependency{"a-db": needs("connstr"), "web": {Bundle: webRef}})
		web := v2TestBundle("web", map[string]v2.Dependency{"db": needs("cert")})

		p := NewTestPorter(t)
		defer p.Close()
		withOutputs(p, "db", "connstr")
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql"), webRef: web})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		assert.Len(t, graph.Nodes, 3) // root + web + db
		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 2)
		assert.Empty(t, deps[0].ResolvedInstallation)
		require.Len(t, deps[1].Dependencies, 1)
		assert.Empty(t, deps[1].Dependencies[0].ResolvedInstallation)
	})

	t.Run("missing required output falls back to pull", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared, Outputs: map[string]string{"connstr": "${outputs.connstr}"}},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil)) // no "connstr" output recorded
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{dbRef: leafTestBundle("mysql")})

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.False(t, deps[0].ResolutionFailed)
		assert.Empty(t, deps[0].ResolvedInstallation)
	})

	t.Run("local namespace candidate preferred over a global match", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))
		p.TestInstallations.CreateInstallation(newCandidate("ns1", nil))

		opts := ExplainOpts{MaxDependencyDepth: 10}
		opts.Namespace = "ns1"

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, opts)
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.Equal(t, "ns1/db", deps[0].ResolvedInstallation)
	})

	t.Run("falls back to global namespace when no local match exists", func(t *testing.T) {
		t.Parallel()

		root := v2TestBundle("root", map[string]v2.Dependency{
			"db": {Bundle: dbRef, Sharing: shared},
		})

		p := NewTestPorter(t)
		defer p.Close()
		p.TestInstallations.CreateInstallation(newCandidate("", nil))

		opts := ExplainOpts{MaxDependencyDepth: 10}
		opts.Namespace = "ns1"

		builder := NewGraphBuilder(p.Porter, 10)
		graph, err := builder.BuildDependencyGraph(context.Background(), root, opts)
		require.NoError(t, err)

		deps := graphToInspectableDependencies(graph, graph.Root, 0)
		require.Len(t, deps, 1)
		assert.Equal(t, "/db", deps[0].ResolvedInstallation)
	})
}

func TestGraphBuilder_RecordsPulledBundleDigest(t *testing.T) {
	t.Parallel()

	const ref = "localhost:5000/mysql:v1.0.0"
	root := v2TestBundle("root", map[string]v2.Dependency{"db": {Bundle: ref}})

	p := NewTestPorter(t)
	defer p.Close()
	mockPull := newMockPullBundle(map[string]cnab.ExtendedBundle{ref: leafTestBundle("mysql")})
	p.TestRegistry.MockPullBundle = func(ctx context.Context, r cnab.OCIReference, opts cnabtooci.RegistryOptions) (cnab.BundleReference, error) {
		bunRef, err := mockPull(ctx, r, opts)
		bunRef.Digest = digest.Digest(testDigestA)
		return bunRef, err
	}

	graph, err := NewGraphBuilder(p.Porter, 10).BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
	require.NoError(t, err)

	var found bool
	for key, node := range graph.Nodes {
		if key.IsRoot {
			assert.Empty(t, node.Digest)
			continue
		}
		found = true
		assert.Equal(t, testDigestA, node.Digest)
	}
	assert.True(t, found)
}

func TestGraphBuilder_ParentScopedMappingsDoNotShareNodes(t *testing.T) {
	t.Parallel()

	shared := v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "app-db"}}
	build := func(t *testing.T, dbParams map[string]string) *Graph {
		db := v2.Dependency{Bundle: "localhost:5000/mysql:v1.0.0", Parameters: dbParams, Sharing: shared}
		root := v2TestBundle("root", map[string]v2.Dependency{
			"a": {Bundle: "localhost:5000/a:v1.0.0"},
			"b": {Bundle: "localhost:5000/b:v1.0.0"},
		})
		p := NewTestPorter(t)
		defer p.Close()
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			"localhost:5000/a:v1.0.0":     v2TestBundle("a", map[string]v2.Dependency{"db": db}),
			"localhost:5000/b:v1.0.0":     v2TestBundle("b", map[string]v2.Dependency{"db": db}),
			"localhost:5000/mysql:v1.0.0": leafTestBundle("mysql"),
		})
		graph, err := NewGraphBuilder(p.Porter, 10).BuildDependencyGraph(context.Background(), root, ExplainOpts{MaxDependencyDepth: 10})
		require.NoError(t, err)
		return graph
	}

	// Same text, but ${bundle.parameters.name} means a's parameter under a
	// and b's under b: two instances.
	graph := build(t, map[string]string{"db-name": "${bundle.parameters.name}"})
	assert.Len(t, graph.Nodes, 5, "root, a, b and one db per parent")

	// A hard-coded mapping doesn't depend on the parent, so it still shares.
	graph = build(t, map[string]string{"db-name": "app"})
	assert.Len(t, graph.Nodes, 4, "root, a, b and one shared db")
}
