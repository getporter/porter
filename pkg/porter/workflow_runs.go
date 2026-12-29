package porter

import (
	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/storage"
)

// buildJobRuns creates a Pending storage.Run for every job whose action
// requires one (i.e. not JobActionSkip), and a WorkflowStatus.JobStatus
// entry for every job in the graph, including skipped ones (marked
// succeeded immediately, since they require no bundle action).
//
// installations and actions must be the results of buildJobInstallations
// and ResolveNodeActions for the same graph/jobIDs. rootRef is the
// resolved reference (and digest) of the root bundle, as the normal
// lifecycle path records; the root Node carries only the definition.
//
// Node.Bundle is populated for every dependency node that needs a run, it was
// pulled while building the graph.
//
// Purely in-memory -- no Insert*/Update* calls; persisting these records is
// #2647's job. "Pending" isn't a field on Run (it has none); it's carried
// entirely by the returned JobStatus.
func buildJobRuns(
	g *Graph,
	jobIDs map[NodeKey]string,
	installations map[NodeKey]storage.Installation,
	actions map[NodeKey]string,
	rootRef cnab.BundleReference,
) (map[string]storage.Run, map[string]storage.JobStatus) {
	runs := make(map[string]storage.Run)
	statuses := make(map[string]storage.JobStatus, len(jobIDs))

	for key, jobID := range jobIDs {
		action := actions[key]
		if action == JobActionSkip {
			statuses[jobID] = storage.JobStatus{Status: cnab.StatusSucceeded}
			continue
		}

		node := g.Nodes[key]
		inst := installations[key]
		bun := node.Bundle
		bundleReference := key.Reference
		var bundleDigest string
		if key.IsRoot {
			// The root's resolved reference/digest, not the installation's
			// tracked ones, which can be stale until the run's result is
			// applied (e.g. an upgrade by version).
			bundleReference = rootRef.Reference.String()
			bundleDigest = rootRef.Digest.String()
		} else {
			// Digest resolved by the pull that produced node.Bundle, so the two
			// always describe the same bundle version (a moving tag isn't
			// re-resolved here).
			bundleDigest = node.Digest
			if bundleDigest == "" {
				if ref, err := cnab.ParseOCIReference(key.Reference); err == nil && ref.HasDigest() {
					bundleDigest = ref.Digest().String()
				}
			}
		}

		run := inst.NewRun(action, bun)
		run.Bundle = bun.Bundle
		run.BundleReference = bundleReference
		run.BundleDigest = bundleDigest

		runs[jobID] = run
		statuses[jobID] = storage.JobStatus{RunID: run.ID, Status: cnab.StatusPending}
	}

	return runs, statuses
}
