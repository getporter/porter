package porter

import (
	"context"
	"regexp"

	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	"get.porter.sh/porter/pkg/storage"
	"github.com/Masterminds/semver/v3"
	"github.com/cnabio/cnab-go/bundle"
)

// selfOutputReference matches a reference to a dependency's own output within
// its Outputs map values, e.g. "${outputs.connstr}". This is distinct from
// v2.ParseAllDependencySources, which only recognizes values prefixed with
// "bundle." (a sibling dependency's output, or the root bundle's own output)
// -- a bare "outputs.NAME" reference is this dependency's own output and never
// matched by that parser.
var selfOutputReference = regexp.MustCompile(`\$\{\s*outputs\.([^\s}]+)\s*\}`)

// requiredOutputNames returns the set of alias's own output names that must
// be present on a candidate installation for it to satisfy this dependency:
// outputs alias promotes to its parent via its own Outputs map, plus any
// output that a sibling dependency or a root parameter source consumes from
// alias (refsByToAlias, keyed by wiringRef.ToAlias, as produced by
// extractWiringRefs and extractParameterSourceRefs).
func requiredOutputNames(alias string, dep v2.Dependency, refsByToAlias map[string][]wiringRef) []string {
	seen := make(map[string]bool)
	var names []string
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}

	for _, value := range dep.Outputs {
		for _, m := range selfOutputReference.FindAllStringSubmatch(value, -1) {
			add(m[1])
		}

		sources, _ := v2.ParseAllDependencySources(value)
		for _, src := range sources {
			if src.Dependency == alias {
				add(src.Output)
			}
		}
	}

	for _, ref := range refsByToAlias[alias] {
		add(ref.Detail.SourceOutput)
	}

	return names
}

// findExistingInstallation looks for an already-installed installation, in
// namespace or the global namespace, that can be reused to satisfy lock
// instead of pulling and installing a new instance of its bundle. matches
// decides whether a candidate runs an acceptable bundle. Returns nil (no error)
// when no candidate satisfies every rule.
//
// required may include names contributed by a declared bundle interface
// (see composeRequiredInterface), but only outputs are ever checked here
// regardless of what the interface declares -- this is the "existing
// installation" resolution context from PEP003 (see #2686), where
// credentials/parameters aren't re-evaluated because the installation is
// already running. Whether that should also hold for upgrade/uninstall/
// custom actions against an existing installation is an open question
// tracked by #2686, not resolved here.
func findExistingInstallation(ctx context.Context, p *Porter, namespace string, lock cnab.DependencyLock, matches bundleCriteria, required []string) (*storage.Installation, error) {
	if !lock.SharingMode {
		// A dependency with sharing disabled must never reuse an
		// installation, the same as it never collapses with another node
		// within a single graph.
		return nil, nil
	}

	ref, err := cnab.ParseOCIReference(lock.Reference)
	if err != nil {
		return nil, err
	}

	// The sharing group label is matched in Go below, rather than by the storage
	// backend, because the label's name contains dots ("sh.porter.SharingGroup")
	// which not every backend can address as a single key in a nested field.
	//
	// The query isn't narrowed by digest, because a version that satisfies the
	// constraint can have another digest than the one that lock resolved to.
	candidates, err := p.Installations.FindDependencyCandidates(ctx, namespace, ref.Repository(), "")
	if err != nil {
		return nil, err
	}

	for i := range candidates {
		candidate := candidates[i]

		if candidate.Labels[sharingGroupLabel] != lock.SharingGroup {
			continue
		}

		if !candidate.IsInstalled() {
			continue
		}

		if !matches(candidate, ref) {
			continue
		}

		if !hasRequiredOutputs(ctx, p, candidate, required) {
			continue
		}

		return &candidate, nil
	}

	return nil, nil
}

// bundleCriteria decides whether a candidate installation runs a bundle that is
// acceptable for a dependency on ref.
type bundleCriteria func(candidate storage.Installation, ref cnab.OCIReference) bool

// candidateMatchesBundle reports whether candidate tracks the bundle identified
// by ref, comparing the digest that it last ran when ref is pinned to one. This
// is what is used when no version of the dependency is being planned.
func candidateMatchesBundle(candidate storage.Installation, ref cnab.OCIReference) bool {
	candidateRef, ok, err := candidate.Bundle.GetBundleReference()
	if err != nil || !ok || candidateRef.Repository() != ref.Repository() {
		return false
	}

	if ref.HasDigest() {
		return candidate.Status.BundleDigest == ref.Digest().String()
	}

	return candidateRef.String() == ref.String()
}

// runsDependency reports whether candidate is successfully running a bundle
// that satisfies a dependency on ref, with an optional version constraint. It
// is judged by what last ran, not by what the installation was asked to track.
func runsDependency(candidate storage.Installation, ref cnab.OCIReference, constraint string) bool {
	ran, ok := ranReference(candidate)
	if !ok || ran.Repository() != ref.Repository() || lastChangeFailed(candidate) {
		return false
	}

	if satisfiesConstraint(candidate.Status.BundleVersion, constraint) {
		return true
	}

	// A published bundle's dependency references are typically pinned to a
	// digest, while an installation is normally tracked by tag or version
	if ref.HasDigest() {
		return candidate.Status.BundleDigest == ref.Digest().String()
	}
	return ran.String() == ref.String()
}

// ranReference is the bundle that last changed the installation, falling back
// to the one it tracks when that wasn't recorded.
func ranReference(inst storage.Installation) (cnab.OCIReference, bool) {
	if inst.Status.BundleReference != "" {
		ref, err := cnab.ParseOCIReference(inst.Status.BundleReference)
		return ref, err == nil
	}
	ref, ok, err := inst.Bundle.GetBundleReference()
	return ref, ok && err == nil
}

// lastChangeFailed reports whether the last install, upgrade or uninstall didn't
// succeed, so that the installation isn't in the state that its recorded bundle says.
func lastChangeFailed(inst storage.Installation) bool {
	switch inst.Status.Action {
	case cnab.ActionInstall, cnab.ActionUpgrade, cnab.ActionUninstall:
		return inst.Status.ResultStatus != "" && inst.Status.ResultStatus != cnab.StatusSucceeded
	}
	return false
}

// satisfiesConstraint reports whether version is within the constraint. It is
// false when there is no constraint, or either can't be parsed.
func satisfiesConstraint(version string, constraint string) bool {
	if constraint == "" {
		return false
	}
	c, err := semver.NewConstraint(constraint)
	if err != nil {
		return false
	}
	v, err := semver.NewVersion(version)
	return err == nil && c.Check(v)
}

// hasRequiredOutputs checks that every name in required is present among
// candidate's last recorded outputs.
func hasRequiredOutputs(ctx context.Context, p *Porter, candidate storage.Installation, required []string) bool {
	if len(required) == 0 {
		return true
	}

	outputs, err := p.Installations.GetLastOutputs(ctx, candidate.Namespace, candidate.Name)
	if err != nil {
		return false
	}

	available := make([]string, 0, outputs.Len())
	for _, o := range outputs.Value() {
		available = append(available, o.Name)
	}

	result := cnab.EvaluateInterfaceMatch(
		cnab.InterfaceCandidate{Outputs: zeroEntries[bundle.Output](available)},
		cnab.InterfaceRequirement{Outputs: zeroEntries[bundle.Output](required)},
		cnab.InterfaceMatchOutputsOnly,
	)
	return result.Satisfied
}
