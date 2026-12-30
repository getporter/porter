package porter

import (
	"fmt"
	"slices"

	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
)

// parentInstallationLabel records, on a freshly created dependency
// installation, the root installation whose dependency tree it belongs to.
// Mirrors the "sh.porter.parentInstallation" label runDependencyv2 sets
// (dependencies.go), but always points at the root rather than the
// immediate parent: in a transitive graph a node can be several levels
// deep, and its immediate parent's own identity isn't necessarily decided
// yet at the point a new node is created (see buildJobInstallations).
const parentInstallationLabel = "sh.porter.parentInstallation"

// buildJobInstallations returns the Installation each node's Job should
// carry, keyed by NodeKey:
//   - the root node gets rootInstallation, without the parameters that its
//     bundle doesn't declare, such as ones dropped by a newer version. The
//     run would remove them, and running the plan again would then reject
//     them as unknown. rootInstallation should hold only what is saved: apply
//     the user's parameter overrides to the result, so that vetting rejects an
//     unknown one instead of it being left out here.
//   - a node satisfied by an existing installation (Node.ResolvedInstallation)
//     gets a copy of it.
//   - a brand-new dependency node gets a freshly constructed
//     storage.NewInstallation(namespace, alias), labeled the same way
//     runDependencyv2 labels a new v2 dependency installation
//     (parentInstallationLabel, and sharingGroupLabel when the node
//     belongs to a sharing group).
//
// order must be in topological order (dependencies before dependents, as
// returned by Graph.TopologicalOrder): processing a node in this order
// means every dependency it requires already has its own Installation
// built, so this can immediately record (Installation.AddReference, #2608)
// that the node depends on it, using the node's own just-decided identity.
//
// Purely in-memory -- no Insert*/Update* calls; persisting these records is
// #2647's job.
func buildJobInstallations(g *Graph, order []*Node, namespace string, rootInstallation storage.Installation) (map[NodeKey]storage.Installation, error) {
	built := make(map[NodeKey]*storage.Installation, len(order))

	for _, node := range order {
		key := node.Key

		var inst storage.Installation
		switch {
		case key.IsRoot:
			inst = rootInstallation
			// Cloned so that the caller's installation is left as it is
			inst.Parameters.Parameters = slices.DeleteFunc(slices.Clone(rootInstallation.Parameters.Parameters), func(param secrets.SourceMap) bool {
				_, declared := node.Bundle.Parameters[param.Name]
				return !declared
			})
		case node.ResolvedInstallation != nil:
			inst = *node.ResolvedInstallation
			// Struct copy above shares References' backing array with
			// node.ResolvedInstallation. If it has spare capacity, a later
			// AddReference (append) here could write into that shared
			// array without the source ever seeing its own len change --
			// silent aliasing. Copy it so this function only ever mutates
			// its own copy.
			inst.Status.References = append([]storage.InstallationReference(nil), node.ResolvedInstallation.Status.References...)
		default:
			inst = storage.NewInstallation(namespace, nodeAlias(g, key))
			inst.SetLabel(parentInstallationLabel, rootInstallation.String())
			if key.SharingGroup != "" {
				inst.SetLabel(sharingGroupLabel, key.SharingGroup)
			}
		}
		built[key] = &inst

		for _, edge := range g.EdgesFrom(key) {
			if edge.Kind != EdgeKindRequires {
				continue
			}
			dependency, ok := built[edge.To]
			if !ok {
				return nil, fmt.Errorf("cannot build installation records: dependency %s of %s was not yet built (graph wasn't processed in topological order)", edge.To, key)
			}
			dependency.AddReference(inst.String(), edge.ToAlias)
		}
	}

	installations := make(map[NodeKey]storage.Installation, len(built))
	for key, inst := range built {
		installations[key] = *inst
	}
	return installations, nil
}
