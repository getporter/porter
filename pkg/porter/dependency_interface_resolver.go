package porter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/cnabio/cnab-go/bundle/definition"
)

// errInterfaceReferenceAndDocument is returned by composeRequiredInterface
// when a dependency declares both interface.reference and
// interface.document -- manifest.BundleInterface's own doc comment already
// states these are mutually exclusive, but nothing has enforced it up to
// now (see #2626). Unlike a transient interface.Reference pull failure,
// this is an authoring bug and must surface as a real failure rather than
// being treated as a best-effort "no match, fall back to pull."
var errInterfaceReferenceAndDocument = errors.New("dependency interface declares both a reference and a document; only one may be set")

// composeRequiredInterface computes the full InterfaceRequirement for a v2
// dependency: the base interface inferred from how the parent bundle uses it
// (outputs it consumes, plus the parameters and credentials it maps), with
// whatever interface.Reference or interface.Document declares merged on top,
// per PEP003's bundle interface composition
// (https://github.com/getporter/proposals/blob/main/pep/003-advanced-dependencies.md#bundle-interfaces).
// Unlike PEP003, mapped parameters and credentials are part of the base.
//
// parentDefs are the parent bundle's definitions, which interface.Document
// refers to. defaultBun, when not nil, is the dependency's default bundle and
// types the base outputs and parameters. Resolution doesn't pass it yet:
// matching is name-only until #2686.
//
// Callers must check experimental.FlagDependenciesV2 before invoking this
// for a dependency with a non-nil Interface -- this function does not
// re-check it, matching the codebase's existing convention of gating
// experimental behavior at the call site (see dependency_graph_builder.go).
func (b *GraphBuilder) composeRequiredInterface(
	ctx context.Context,
	alias string,
	dep v2.Dependency,
	refsByToAlias map[string][]wiringRef,
	parentDefs definition.Definitions,
	defaultBun *cnab.ExtendedBundle,
	opts ExplainOpts,
) (cnab.InterfaceRequirement, error) {
	required := cnab.InterfaceRequirement{
		Outputs:     zeroEntries[bundle.Output](requiredOutputNames(alias, dep, refsByToAlias)),
		Parameters:  zeroEntries[bundle.Parameter](cnab.SortedKeys(dep.Parameters)),
		Credentials: zeroEntries[bundle.Credential](cnab.SortedKeys(dep.Credentials)),
	}
	if defaultBun != nil {
		typeBaseInterface(&required, *defaultBun)
	}

	if dep.Interface == nil {
		return required, nil
	}

	hasReference := dep.Interface.Reference != ""
	hasDocument := !dep.Interface.Document.IsEmpty()

	switch {
	case hasReference && hasDocument:
		return cnab.InterfaceRequirement{}, errInterfaceReferenceAndDocument

	case hasReference:
		referenceBun, err := b.pullDependencyBundle(ctx, dep.Interface.Reference, opts)
		if err != nil {
			return cnab.InterfaceRequirement{}, err
		}
		mergeDeclaredInterface(&required, cnab.NewInterfaceCandidateFromBundle(referenceBun))

	case hasDocument:
		mergeDeclaredInterface(&required, cnab.InterfaceCandidate{
			Outputs:     dep.Interface.Document.Outputs,
			Parameters:  dep.Interface.Document.Parameters,
			Credentials: dep.Interface.Document.Credentials,
			Definitions: parentDefs,
		})
	}

	// ID-only (neither Reference nor Document set): nothing structural to
	// add. The ID itself isn't evaluated here -- see
	// cnab.EvaluateInterfaceMatch's doc comment for why, and #2686 for
	// where a whole-interface ID shortcut would apply.

	return required, nil
}

// zeroEntries wraps names as zero-value entries: only the fact that each name
// must exist is known. Returns nil, not an empty map, when names is empty.
func zeroEntries[T any](names []string) map[string]T {
	if len(names) == 0 {
		return nil
	}

	m := make(map[string]T, len(names))
	for _, name := range names {
		var zero T
		m[name] = zero
	}
	return m
}

// typeBaseInterface gives each base output and parameter the type that the
// default bundle declares for it. Names that the bundle doesn't define stay
// untyped, and CNAB credentials have no type.
func typeBaseInterface(required *cnab.InterfaceRequirement, bun cnab.ExtendedBundle) {
	for _, name := range cnab.SortedKeys(required.Outputs) {
		if o, ok := bun.Outputs[name]; ok {
			required.Outputs[name] = bundle.Output{Definition: importDefinition(required, bun.Definitions, o.Definition)}
		}
	}
	for _, name := range cnab.SortedKeys(required.Parameters) {
		if p, ok := bun.Parameters[name]; ok {
			required.Parameters[name] = bundle.Parameter{Definition: importDefinition(required, bun.Definitions, p.Definition)}
		}
	}
}

// mergeDeclaredInterface merges a declared interface on top of required,
// importing the definitions that its entries refer to. declared isn't modified.
func mergeDeclaredInterface(required *cnab.InterfaceRequirement, declared cnab.InterfaceCandidate) {
	outputs := maps.Clone(declared.Outputs)
	for _, name := range cnab.SortedKeys(outputs) {
		o := outputs[name]
		o.Definition = importDefinition(required, declared.Definitions, o.Definition)
		outputs[name] = o
	}

	parameters := maps.Clone(declared.Parameters)
	for _, name := range cnab.SortedKeys(parameters) {
		p := parameters[name]
		p.Definition = importDefinition(required, declared.Definitions, p.Definition)
		parameters[name] = p
	}

	required.Outputs = mergeDefinitions(required.Outputs, outputs)
	required.Parameters = mergeDefinitions(required.Parameters, parameters)
	required.Credentials = mergeDefinitions(required.Credentials, declared.Credentials)
}

// importDefinition copies the schema called name from source into required,
// and returns the name it is stored under, which gets a suffix when required
// already has a different schema called name. A name that source doesn't
// define is returned as is, unless it would point at another schema.
func importDefinition(required *cnab.InterfaceRequirement, source definition.Definitions, name string) string {
	schema, ok := source[name]
	if !ok {
		if _, taken := required.Definitions[name]; taken {
			return ""
		}
		return name
	}

	stored := name
	for i := 2; ; i++ {
		existing, taken := required.Definitions[stored]
		if !taken || reflect.DeepEqual(existing, schema) {
			break
		}
		stored = fmt.Sprintf("%s-%d", name, i)
	}

	if required.Definitions == nil {
		required.Definitions = definition.Definitions{}
	}
	required.Definitions[stored] = schema
	return stored
}

// mergeDefinitions merges overlay on top of base: overlay's definitions win
// on a name collision, per PEP003's "declared interface merged on top of
// the base interface" (see #2685). The returned maps -- and the values
// within them -- are borrowed from base/overlay, not deep-copied.
func mergeDefinitions[T any](base, overlay map[string]T) map[string]T {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}

	merged := make(map[string]T, len(base)+len(overlay))
	maps.Copy(merged, base)
	maps.Copy(merged, overlay)
	return merged
}
