package porter

import (
	"fmt"
	"slices"

	"get.porter.sh/porter/pkg/cnab"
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

// dropUndeclaredParameters removes the saved parameters that the bundle doesn't
// declare, without changing the list that the installation was copied from.
func dropUndeclaredParameters(inst *storage.Installation, bun cnab.ExtendedBundle) {
	inst.Parameters.Parameters = slices.DeleteFunc(slices.Clone(inst.Parameters.Parameters), func(param secrets.SourceMap) bool {
		_, declared := bun.Parameters[param.Name]
		return !declared
	})
}

// retargetBundle makes the installation track exactly the given bundle
// reference, which is what running its job pulls.
func retargetBundle(inst *storage.Installation, reference string) error {
	ref, err := cnab.ParseOCIReference(reference)
	if err != nil {
		return fmt.Errorf("invalid bundle reference %s for %s: %w", reference, inst, err)
	}

	bun := storage.OCIReferenceParts{Repository: ref.Repository()}
	if ref.HasDigest() {
		bun.Digest = ref.Digest().String()
	} else {
		bun.Tag = ref.Tag()
	}
	inst.Bundle = bun
	return nil
}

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
//   - a node that changes an existing installation (Node.ChangedInstallation)
//     gets a copy of it that tracks the node's bundle, without the parameters
//     that the bundle doesn't declare.
//   - a brand-new dependency node gets a freshly constructed
//     storage.NewInstallation(namespace, name), tracking the node's bundle and labeled the same way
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
			dropUndeclaredParameters(&inst, node.Bundle)
		case node.ResolvedInstallation != nil:
			inst = *node.ResolvedInstallation
			// Struct copy above shares References' backing array with
			// node.ResolvedInstallation. If it has spare capacity, a later
			// AddReference (append) here could write into that shared
			// array without the source ever seeing its own len change --
			// silent aliasing. Copy it so this function only ever mutates
			// its own copy.
			inst.Status.References = slices.Clone(node.ResolvedInstallation.Status.References)
			// Another job may need the outputs of this one, which requires the
			// bundle that ran. The tracked one may never have run, and porter
			// install doesn't record one for a dependency.
			if ran := inst.Status.BundleReference; ran != "" {
				if err := retargetBundle(&inst, ran); err != nil {
					return nil, err
				}
			}
		case node.ChangedInstallation != nil:
			inst = *node.ChangedInstallation
			inst.Status.References = slices.Clone(node.ChangedInstallation.Status.References)
			dropUndeclaredParameters(&inst, node.Bundle)
			if err := retargetBundle(&inst, key.Reference); err != nil {
				return nil, err
			}
		default:
			name := node.InstallationName
			if name == "" {
				name = nodeAlias(g, key)
			}
			inst = storage.NewInstallation(namespace, name)
			inst.SetLabel(parentInstallationLabel, rootInstallation.String())
			if key.SharingGroup != "" {
				inst.SetLabel(sharingGroupLabel, key.SharingGroup)
			}
			if err := retargetBundle(&inst, key.Reference); err != nil {
				return nil, err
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
