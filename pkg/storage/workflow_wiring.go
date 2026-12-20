package storage

import (
	"fmt"
	"strings"

	"get.porter.sh/porter/pkg/secrets"
)

// WorkflowWiringStrategy is the secrets strategy used by a parameter or
// credential that is wired to a value from another job in the workflow.
const WorkflowWiringStrategy = "porter"

const workflowWiringPrefix = "workflow.jobs."

// WiringKind is the kind of value in another job that a wiring reference
// points at.
type WiringKind string

const (
	// WiringOutput refers to an output produced by the other job's bundle.
	WiringOutput WiringKind = "outputs"
	// WiringParameter refers to a parameter of the other job.
	WiringParameter WiringKind = "parameters"
	// WiringCredential refers to a credential of the other job.
	WiringCredential WiringKind = "credentials"
)

// singular is the kind's name for use in messages, e.g. "output".
func (k WiringKind) singular() string {
	return strings.TrimSuffix(string(k), "s")
}

// WiringRef is a parsed reference from a parameter or credential to a value
// in another job, written workflow.jobs.<JobID>.<Kind>.<Name>.
type WiringRef struct {
	JobID string
	Kind  WiringKind
	Name  string
}

// ParseWiringRef parses the wiring reference in a source. wired is false
// when the source doesn't use the workflow wiring strategy, in which case
// it is an ordinary source. An error is returned when the source uses the
// strategy but its reference is malformed.
func ParseWiringRef(src secrets.Source) (ref WiringRef, wired bool, err error) {
	if src.Strategy != WorkflowWiringStrategy {
		return WiringRef{}, false, nil
	}

	invalid := fmt.Errorf("invalid wiring reference %s", src.Hint)
	rest, ok := strings.CutPrefix(src.Hint, workflowWiringPrefix)
	if !ok {
		return WiringRef{}, true, invalid
	}
	parts := strings.SplitN(rest, ".", 3)
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return WiringRef{}, true, invalid
	}

	ref = WiringRef{JobID: parts[0], Kind: WiringKind(parts[1]), Name: parts[2]}
	switch ref.Kind {
	case WiringOutput, WiringParameter, WiringCredential:
		return ref, true, nil
	default:
		return WiringRef{}, true, invalid
	}
}

// JobActionSkip marks a job whose installation is already in the desired
// state, so no bundle action needs to run for it.
const JobActionSkip = "skip"
