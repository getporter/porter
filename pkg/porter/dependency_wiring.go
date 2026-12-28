package porter

import (
	"sort"

	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
)

// wiringRef is a use of a dependency's output, identified by alias within a
// single Requires map. Refs from extractWiringRefs are candidate wiring edges,
// found in another dependency's Parameters/Credentials/Outputs maps; the
// builder resolves both aliases to NodeKeys once it knows each dependency's
// resolved reference. Refs from extractParameterSourceRefs have an empty
// FromAlias, because the bundle itself is the consumer, and never become
// edges.
type wiringRef struct {
	FromAlias string
	ToAlias   string
	Detail    WiringDetail
}

// danglingWiringRef is a wiring reference that can't produce a real edge --
// either it names a sibling dependency that doesn't exist in the same
// Requires map, or it references the dependency's own alias (never valid,
// since a dependency's own output isn't known until after it runs). Either
// way it's a bundle authoring mistake, surfaced as a warning rather than a
// hard failure.
type danglingWiringRef struct {
	FromAlias     string
	ToAlias       string
	Detail        WiringDetail
	SelfReference bool
}

// invalidWiringRef is a wiring reference that isn't a valid dependency
// output reference at all, e.g. referencing the root bundle's own output
// from within a dependency's field (`${bundle.outputs.X}`), which can never
// be resolved since dependencies run before the root bundle produces
// outputs.
type invalidWiringRef struct {
	FromAlias string
	Field     string
	FieldName string
	RawMatch  string
}

// extractWiringRefs scans every v2 dependency in requires for
// parameter/credential/output values that reference a sibling dependency's
// output, returning the valid references (edges to build), any dangling or
// self references, and any invalid (root-output) references. Only v2
// dependencies carry Parameters/Credentials/Outputs wiring fields at all, so
// this has nothing to find for v1-only bundles. The returned slices are
// sorted into a stable order so callers get deterministic output regardless
// of Go's randomized map iteration.
func extractWiringRefs(requires map[string]v2.Dependency) (refs []wiringRef, dangling []danglingWiringRef, invalid []invalidWiringRef) {
	for depName, dep := range requires {
		depRefs, depDangling, depInvalid := extractDependencyWiringRefs(depName, dep, requires)
		refs = append(refs, depRefs...)
		dangling = append(dangling, depDangling...)
		invalid = append(invalid, depInvalid...)
	}

	sort.Slice(refs, func(i, j int) bool {
		return wiringRefLess(refs[i].FromAlias, refs[i].ToAlias, refs[i].Detail, refs[j].FromAlias, refs[j].ToAlias, refs[j].Detail)
	})
	sort.Slice(dangling, func(i, j int) bool {
		return wiringRefLess(dangling[i].FromAlias, dangling[i].ToAlias, dangling[i].Detail, dangling[j].FromAlias, dangling[j].ToAlias, dangling[j].Detail)
	})
	sort.Slice(invalid, func(i, j int) bool {
		if invalid[i].FromAlias != invalid[j].FromAlias {
			return invalid[i].FromAlias < invalid[j].FromAlias
		}
		if invalid[i].Field != invalid[j].Field {
			return invalid[i].Field < invalid[j].Field
		}
		return invalid[i].FieldName < invalid[j].FieldName
	})

	return refs, dangling, invalid
}

// extractParameterSourceRefs returns a ref for each dependency output that
// bun itself consumes through a parameter source, e.g. a parameter declared
// with source: {dependency, output}. FromAlias is empty: the consumer is bun.
func extractParameterSourceRefs(bun cnab.ExtendedBundle) ([]wiringRef, error) {
	if !bun.HasParameterSources() {
		return nil, nil
	}

	paramSources, err := bun.ReadParameterSources()
	if err != nil {
		return nil, err
	}

	var refs []wiringRef
	for paramName, paramSource := range paramSources {
		for _, source := range paramSource.ListSourcesByPriority() {
			if depOutput, ok := source.(cnab.DependencyOutputParameterSource); ok {
				refs = append(refs, wiringRef{
					ToAlias: depOutput.Dependency,
					Detail:  WiringDetail{Field: "parameters", FieldName: paramName, SourceOutput: depOutput.OutputName},
				})
			}
		}
	}

	return refs, nil
}

// wiringRefLess orders by (FromAlias, Field, FieldName, ToAlias,
// SourceOutput). The first three alone can tie -- a single field value can
// embed multiple cross-dependency references (ParseAllDependencySources) --
// so ToAlias/SourceOutput are included to give every distinct ref a unique
// sort position; without them, sort.Slice's lack of stability could still
// flap the order of same-tuple refs between runs.
func wiringRefLess(fromAliasA, toAliasA string, detailA WiringDetail, fromAliasB, toAliasB string, detailB WiringDetail) bool {
	if fromAliasA != fromAliasB {
		return fromAliasA < fromAliasB
	}
	if detailA.Field != detailB.Field {
		return detailA.Field < detailB.Field
	}
	if detailA.FieldName != detailB.FieldName {
		return detailA.FieldName < detailB.FieldName
	}
	if toAliasA != toAliasB {
		return toAliasA < toAliasB
	}
	return detailA.SourceOutput < detailB.SourceOutput
}

// extractDependencyWiringRefs scans a single dependency's wiring maps for
// references to a sibling dependency's output.
func extractDependencyWiringRefs(depName string, dep v2.Dependency, requires map[string]v2.Dependency) (refs []wiringRef, dangling []danglingWiringRef, invalid []invalidWiringRef) {
	fields := []struct {
		name   string
		values map[string]string
	}{
		{"parameters", dep.Parameters},
		{"credentials", dep.Credentials},
		{"outputs", dep.Outputs},
	}

	for _, field := range fields {
		for fieldName, value := range field.values {
			sources, invalidMatches := v2.ParseAllDependencySources(value)

			for _, raw := range invalidMatches {
				invalid = append(invalid, invalidWiringRef{FromAlias: depName, Field: field.name, FieldName: fieldName, RawMatch: raw})
			}

			for _, src := range sources {
				// Only a reference to another dependency's output creates a
				// wiring edge; hardcoded values and references to the
				// current bundle's own parameters/credentials/outputs don't.
				if src.Dependency == "" || src.Output == "" {
					continue
				}

				detail := WiringDetail{
					Field:        field.name,
					FieldName:    fieldName,
					SourceOutput: src.Output,
				}

				if src.Dependency == depName {
					// An outputs mapping may name its own output in long
					// form: it promotes the output and isn't a wiring edge.
					if field.name == "outputs" {
						continue
					}

					// A dependency can't be passed its own output: it isn't
					// available until after the dependency itself has run.
					dangling = append(dangling, danglingWiringRef{FromAlias: depName, ToAlias: src.Dependency, Detail: detail, SelfReference: true})
					continue
				}

				if _, ok := requires[src.Dependency]; !ok {
					dangling = append(dangling, danglingWiringRef{FromAlias: depName, ToAlias: src.Dependency, Detail: detail})
					continue
				}

				refs = append(refs, wiringRef{FromAlias: depName, ToAlias: src.Dependency, Detail: detail})
			}
		}
	}

	return refs, dangling, invalid
}

// mappingHasReferences reports whether any value in the given dependency
// parameter/credential mappings references a bundle parameter, credential
// or dependency output, as opposed to being a hard-coded value.
func mappingHasReferences(mappings ...map[string]string) bool {
	for _, mapping := range mappings {
		for _, value := range mapping {
			if refs, _ := v2.ParseAllDependencySources(value); len(refs) > 0 {
				return true
			}
		}
	}
	return false
}
