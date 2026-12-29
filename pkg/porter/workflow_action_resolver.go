package porter

import "get.porter.sh/porter/pkg/cnab"

// JobActionSkip marks a Job that performs no bundle action because the
// node it represents is already in sync with an existing, reusable
// installation. It exists so DependsOn/wiring references still have a
// stable job ID even when a dependency needs no work; WorkflowStatus.Jobs
// transitions such a job straight to a terminal status once a workflow run
// reaches it (a #2647 concern).
const JobActionSkip = "skip"

// ResolveNodeActions determines, for every node in g, which bundle action
// its Job should perform. rootAction is the action already chosen for the
// root bundle by the caller (e.g. porter install/upgrade) and is used
// as-is, not re-derived.
//
// A node satisfied by an existing installation (Node.ResolvedInstallation)
// gets JobActionSkip. A node with an installed Node.ChangedInstallation gets
// cnab.ActionUpgrade. Every other dependency node gets cnab.ActionInstall.
//
// This doesn't compare resolved parameter/credential
// values -- a dependency whose only change is an upstream wired value is
// treated as in sync, since wiring (see workflow_wiring.go) is resolved
// only after actions are determined here. Known limitation, not a bug.
func ResolveNodeActions(g *Graph, rootAction string) map[NodeKey]string {
	actions := make(map[NodeKey]string, len(g.Nodes))

	for key, node := range g.Nodes {
		if key.IsRoot {
			actions[key] = rootAction
			continue
		}

		switch {
		case node.ResolvedInstallation != nil:
			actions[key] = JobActionSkip
		case node.ChangedInstallation != nil && node.ChangedInstallation.IsInstalled():
			actions[key] = cnab.ActionUpgrade
		default:
			actions[key] = cnab.ActionInstall
		}
	}

	return actions
}
