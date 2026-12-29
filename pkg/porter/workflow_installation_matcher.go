package porter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/storage"
	"github.com/Masterminds/semver/v3"
)

// matchDependencyInstallations decides which installation each dependency in g
// acts on. A dependency that GraphBuilder didn't find in the desired state may
// still have an installation that needs to be upgraded.
func matchDependencyInstallations(ctx context.Context, p *Porter, g *Graph, root storage.Installation, rootAction string) error {
	if !changesDependencyVersions(rootAction) {
		return nil
	}

	order, err := g.TopologicalOrder()
	if err != nil {
		return err
	}
	// Dependents are matched before their dependencies, so that who else uses
	// an installation can be compared with what is part of this plan
	slices.Reverse(order)

	m := installationMatcher{
		porter:    p,
		graph:     g,
		root:      root,
		namespace: root.Namespace,
		plan:      map[string]bool{root.String(): true},
		names:     map[NodeKey]string{g.Root: root.Name},
		claims:    map[string]claim{},
	}
	return m.matchAll(ctx, order)
}

// changesDependencyVersions reports whether the root action can change which
// version of a bundle its dependencies run.
func changesDependencyVersions(rootAction string) bool {
	return rootAction == cnab.ActionInstall || rootAction == cnab.ActionUpgrade
}

// checkRequirement returns an error when it isn't known what an existing
// installation must have to satisfy the node.
func checkRequirement(node *Node) error {
	if node.RequirementError != nil {
		return fmt.Errorf("could not determine what the dependency requires: %w", node.RequirementError)
	}
	return nil
}

// errUsedElsewhere is returned for an installation that something outside of
// the plan uses. Which installations are part of the plan is only known as the
// nodes are matched.
var errUsedElsewhere = errors.New("is used by")

// matchAll matches every node below the root. A node whose installation is used
// by one that isn't known to be part of the plan is tried again after the other
// nodes, so that the result doesn't depend on the order of unrelated nodes.
func (m *installationMatcher) matchAll(ctx context.Context, order []*Node) error {
	pending := slices.DeleteFunc(slices.Clone(order), func(node *Node) bool { return node.Key.IsRoot })
	for len(pending) > 0 {
		var deferred []*Node
		var blocked error
		for _, node := range pending {
			// Removed along with the dependencies of a node that is up to date
			if _, ok := m.graph.Nodes[node.Key]; !ok {
				continue
			}
			if !m.dependentsMatched(node.Key) {
				deferred = append(deferred, node)
				continue
			}

			err := m.match(ctx, node)
			if errors.Is(err, errUsedElsewhere) {
				deferred = append(deferred, node)
				if blocked == nil {
					blocked = err
				}
				continue
			}
			if err != nil {
				return err
			}
		}
		if len(deferred) == len(pending) {
			return blocked
		}
		pending = deferred
	}
	return nil
}

// dependentsMatched reports whether every node that requires key is matched.
func (m *installationMatcher) dependentsMatched(key NodeKey) bool {
	for _, edge := range m.graph.EdgesTo(key) {
		if _, ok := m.names[edge.From]; edge.Kind == EdgeKindRequires && !ok {
			return false
		}
	}
	return true
}

// match finds the installation of a single node and adds it to the plan.
func (m *installationMatcher) match(ctx context.Context, node *Node) error {
	var err error
	shared := node.Key.SharingGroup != ""
	parent, private := m.privateParent(node.Key)
	switch {
	case node.ResolvedInstallation != nil:
	case shared:
		err = m.matchShared(ctx, node)
	case private:
		err = m.matchPrivate(ctx, node, parent)
	}
	if err != nil {
		return fmt.Errorf("cannot plan dependency %s: %w", nodeAlias(m.graph, node.Key), err)
	}

	installation := m.record(node)
	if shared || private {
		return m.claim(installation, node)
	}
	return nil
}

type installationMatcher struct {
	porter    *Porter
	graph     *Graph
	root      storage.Installation
	namespace string

	// plan holds the installations that are part of this plan
	plan map[string]bool
	// names holds the installation name of each node that has been matched
	names map[NodeKey]string
	// claims holds which dependency uses each installation of the plan
	claims map[string]claim
}

// claim is the use that a dependency makes of an installation.
type claim struct {
	alias   string
	changes bool
}

// claim reserves the installation for the node. Dependencies can only share an
// installation within a plan when none of them changes it.
func (m *installationMatcher) claim(installation string, node *Node) error {
	current := claim{alias: nodeAlias(m.graph, node.Key), changes: node.ResolvedInstallation == nil}
	if installation == m.root.String() {
		return fmt.Errorf("cannot plan dependencies: dependency %s needs installation %s, which is the installation of the bundle itself", current.alias, installation)
	}
	previous, taken := m.claims[installation]
	if taken && (previous.changes || current.changes) {
		aliases := []string{previous.alias, current.alias}
		slices.Sort(aliases)
		return fmt.Errorf("cannot plan dependencies: dependencies %s need installation %s in different states", strings.Join(aliases, " and "), installation)
	}
	m.claims[installation] = current
	return nil
}

// installationID identifies an installation the way that references to it do.
func installationID(namespace string, name string) string {
	return storage.InstallationSpec{Namespace: namespace, Name: name}.String()
}

// record adds the node's installation to the plan, returning its namespace and
// name.
func (m *installationMatcher) record(node *Node) string {
	namespace, name := m.namespace, node.InstallationName
	if inst := node.ResolvedInstallation; inst != nil {
		namespace, name = inst.Namespace, inst.Name
	} else if inst := node.ChangedInstallation; inst != nil {
		namespace, name = inst.Namespace, inst.Name
	} else if name == "" {
		name = nodeAlias(m.graph, node.Key)
	}
	m.names[node.Key] = name
	installation := installationID(namespace, name)
	m.plan[installation] = true
	return installation
}

// privateParent returns the node that has this node as a dependency that isn't
// shared. Dependencies v1 have no notion of sharing, and are left as they are.
func (m *installationMatcher) privateParent(key NodeKey) (NodeKey, bool) {
	for _, edge := range m.graph.EdgesTo(key) {
		if edge.Kind == EdgeKindRequires && !edge.SharingMode && m.graph.Nodes[edge.From].Bundle.HasDependenciesV2() {
			return edge.From, true
		}
	}
	return NodeKey{}, false
}

// matchPrivate finds the installation of a dependency that isn't shared, which
// is named after the installation of its parent, the same as porter install
// names it.
func (m *installationMatcher) matchPrivate(ctx context.Context, node *Node, parent NodeKey) error {
	ref, err := cnab.ParseOCIReference(node.Key.Reference)
	if err != nil {
		return err
	}

	parentName := m.names[parent]
	name := parentName + "-" + nodeAlias(m.graph, node.Key)
	// porter install labels the immediate parent, a plan labels the root
	parents := []string{installationID(m.namespace, parentName), m.root.String()}
	err = m.matchByName(ctx, node, name, ref, func(inst storage.Installation) bool {
		return slices.Contains(parents, inst.Labels[parentInstallationLabel])
	})
	if err != nil {
		return err
	}

	existing := node.ChangedInstallation
	if existing == nil || !existing.IsInstalled() {
		return nil
	}
	if err := checkRequirement(node); err != nil {
		return err
	}
	if runsDependency(*existing, ref, node.versionConstraint()) && hasRequiredOutputs(ctx, m.porter, *existing, cnab.SortedKeys(node.requiredOutputs)) {
		node.ResolvedInstallation, node.ChangedInstallation = existing, nil
		// What it requires is deployed already. The dependencies in the graph are
		// those of the required bundle, which may be a newer one.
		m.graph.removeDependencies(node.Key)
		return nil
	}
	return checkNotDowngrade(*existing, node)
}

// matchShared finds the installation of a shared dependency to upgrade, or
// names a new one after the alias when its sharing group has none.
func (m *installationMatcher) matchShared(ctx context.Context, node *Node) error {
	ref, err := cnab.ParseOCIReference(node.Key.Reference)
	if err != nil {
		return err
	}
	candidates, err := m.porter.Installations.FindDependencyCandidates(ctx, m.namespace, ref.Repository(), "")
	if err != nil {
		return err
	}

	var upgradable []storage.Installation
	var blocked error
	for _, candidate := range candidates {
		if candidate.Labels[sharingGroupLabel] != node.Key.SharingGroup || !candidate.IsInstalled() {
			continue
		}
		if err := checkRequirement(node); err != nil {
			return err
		}
		if err := m.checkUpgradable(candidate); err != nil {
			if blocked == nil {
				blocked = err
			}
			continue
		}
		upgradable = append(upgradable, candidate)
	}

	alias := nodeAlias(m.graph, node.Key)
	if len(upgradable) == 0 {
		if blocked != nil {
			return blocked
		}
		err := m.matchByName(ctx, node, alias, ref, func(inst storage.Installation) bool {
			return m.checkOwned(inst) == nil
		})
		if err != nil {
			return err
		}
		// Only installed installations are candidates for upgrade
		if existing := node.ChangedInstallation; existing != nil && existing.IsInstalled() {
			return fmt.Errorf("installation %s already exists", existing)
		}
		return nil
	}

	target, err := pickInstallation(upgradable, alias)
	if err != nil {
		return err
	}
	if err := checkNotDowngrade(target, node); err != nil {
		return err
	}
	node.ChangedInstallation = &target
	return nil
}

// pickInstallation chooses the installation named after the alias when there
// is more than one to choose from.
func pickInstallation(installations []storage.Installation, alias string) (storage.Installation, error) {
	if len(installations) == 1 {
		return installations[0], nil
	}

	names := make([]string, len(installations))
	for i, inst := range installations {
		if inst.Name == alias {
			return inst, nil
		}
		names[i] = inst.String()
	}
	slices.Sort(names)
	return storage.Installation{}, fmt.Errorf("several installations could be upgraded: %s", strings.Join(names, ", "))
}

// matchByName gives the node the installation name. The name must be free, or
// belong to an installation of this dependency according to owned. One that
// was uninstalled can't be used again.
func (m *installationMatcher) matchByName(ctx context.Context, node *Node, name string, ref cnab.OCIReference, owned func(storage.Installation) bool) error {
	node.InstallationName = name

	existing, err := m.porter.Installations.GetInstallation(ctx, m.namespace, name)
	if errors.Is(err, storage.ErrNotFound{}) {
		return nil
	}
	if err != nil {
		return err
	}

	ran, recorded := ranReference(existing)
	if existing.IsUninstalled() ||
		(recorded && ran.Repository() != ref.Repository()) ||
		existing.Labels[sharingGroupLabel] != node.Key.SharingGroup ||
		!owned(existing) {
		return fmt.Errorf("installation %s already exists", existing)
	}
	node.ChangedInstallation = &existing
	return nil
}

// checkUpgradable returns an error when the plan must not upgrade inst.
func (m *installationMatcher) checkUpgradable(inst storage.Installation) error {
	if inst.Namespace != m.namespace {
		return fmt.Errorf("installation %s is in the global namespace", inst)
	}
	return m.checkOwned(inst)
}

// checkOwned returns an error unless inst was installed as a dependency and is
// only used by installations of this plan, so that changing it can't break
// anything else.
func (m *installationMatcher) checkOwned(inst storage.Installation) error {
	if len(inst.Status.References) == 0 {
		return fmt.Errorf("installation %s was not installed as a dependency of this installation", inst)
	}

	var users []string
	outsidePlan := false
	for _, ref := range inst.Status.References {
		users = append(users, ref.Installation)
		outsidePlan = outsidePlan || !m.plan[ref.Installation]
	}
	if outsidePlan {
		slices.Sort(users)
		return fmt.Errorf("installation %s %w %s", inst, errUsedElsewhere, strings.Join(slices.Compact(users), ", "))
	}
	return nil
}

// checkNotDowngrade returns an error when the installation runs a newer
// version than the one of the node's bundle. Versions that aren't semantic
// versions can't be compared and are allowed.
func checkNotDowngrade(inst storage.Installation, node *Node) error {
	current, err := semver.NewVersion(inst.Status.BundleVersion)
	if err != nil {
		return nil
	}
	required, err := semver.NewVersion(node.Bundle.Version)
	if err == nil && required.LessThan(current) {
		return fmt.Errorf("installation %s runs version %s, which is newer than %s", inst, current, required)
	}
	return nil
}
