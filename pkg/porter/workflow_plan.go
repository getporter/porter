package porter

import (
	"fmt"
	"strconv"

	"get.porter.sh/porter/pkg/printer"
	"get.porter.sh/porter/pkg/storage"
)

// PrintWorkflowPlan prints the execution plan of a workflow without
// persisting or running anything, so that a user can review what would
// happen, for example with --dry-run.
func (p *Porter) PrintWorkflowPlan(w storage.Workflow, format printer.Format) error {
	switch format {
	case printer.FormatPlaintext:
		var rows [][]string
		for i, stage := range w.Stages {
			for _, id := range stage.SortedJobIDs() {
				job := stage.Jobs[id]
				rows = append(rows, []string{strconv.Itoa(i), job.Alias, job.Action, formatJobReference(job)})
			}
		}
		row := func(v any) []string { return v.([]string) }
		return printer.PrintTable(p.Out, rows, row, "STAGE", "ALIAS", "ACTION", "REFERENCE")
	case printer.FormatJson:
		return printer.PrintJson(p.Out, planOf(w))
	case printer.FormatYaml:
		return printer.PrintYaml(p.Out, planOf(w))
	default:
		return fmt.Errorf("invalid format: %s", format)
	}
}

// planOf is the workflow without its run status: the plan is what would
// run, not what has run.
func planOf(w storage.Workflow) storage.Workflow {
	w.Status = storage.WorkflowStatus{}
	return w
}

// formatJobReference describes the bundle a job runs, as repository:version
// (or repository@digest when there is no version).
func formatJobReference(job storage.Job) string {
	b := job.Installation.Bundle
	switch {
	case b.Version != "":
		return b.Repository + ":" + b.Version
	case b.Tag != "":
		return b.Repository + ":" + b.Tag
	case b.Digest != "":
		return b.Repository + "@" + b.Digest
	default:
		return b.Repository
	}
}
