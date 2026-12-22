package storage

import (
	"fmt"
	"sort"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/secrets"
)

// IsSupportedJobAction returns if a workflow job can have the action.
func IsSupportedJobAction(action string) bool {
	switch action {
	case cnab.ActionInstall, cnab.ActionUpgrade, cnab.ActionUninstall, JobActionSkip:
		return true
	default:
		return false
	}
}

// Validate checks that the workflow is a well-formed execution plan that
// can be run from start to finish, so that a bad plan is rejected before
// any job runs.
func (w Workflow) Validate() error {
	if err := w.validateJobIDs(); err != nil {
		return err
	}

	stageOf := w.stageIndexByJobID()
	if _, ok := stageOf[w.Root]; !ok {
		return fmt.Errorf("root job %s is not defined in the workflow", w.Root)
	}

	for i, stage := range w.Stages {
		for _, id := range stage.SortedJobIDs() {
			job := stage.Jobs[id]
			if !IsSupportedJobAction(job.Action) {
				return fmt.Errorf("job %s has unsupported action %s", id, job.Action)
			}
			for _, dep := range job.DependsOn {
				depStage, ok := stageOf[dep]
				if !ok {
					return fmt.Errorf("job %s depends on unknown job %s", id, dep)
				}
				if depStage >= i {
					return fmt.Errorf("job %s depends on job %s, which is not in an earlier stage", id, dep)
				}
			}
			for _, param := range job.Installation.Parameters.Parameters {
				if err := w.validateWiring(stageOf, i, id, "parameter", param); err != nil {
					return err
				}
			}
			for _, cred := range job.Credentials {
				if err := w.validateWiring(stageOf, i, id, "credential", cred); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// validateJobIDs checks that every job is keyed by its own non-empty ID, and
// that no ID is used in more than one stage. The status of a job is tracked
// by its ID, so two jobs sharing one would overwrite each other's status.
func (w Workflow) validateJobIDs() error {
	seen := make(map[string]struct{})
	for _, stage := range w.Stages {
		for _, key := range stage.SortedJobIDs() {
			job := stage.Jobs[key]
			if key == "" || job.ID == "" {
				return fmt.Errorf("job id must not be empty")
			}
			if job.ID != key {
				return fmt.Errorf("job %s has a mismatched id %s", key, job.ID)
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("job %s is defined in more than one stage", key)
			}
			seen[key] = struct{}{}
		}
	}
	return nil
}

// validateWiring checks that a parameter or credential wired to another
// job's value points at a job that runs in an earlier stage, and at a value
// that job defines. field is "parameter" or "credential".
func (w Workflow) validateWiring(stageOf map[string]int, stage int, jobID string, field string, m secrets.SourceMap) error {
	ref, wired, err := ParseWiringRef(m.Source)
	if err != nil {
		return fmt.Errorf("job %s %s %s has an %w", jobID, field, m.Name, err)
	}
	if !wired {
		return nil
	}

	srcStage, known := stageOf[ref.JobID]
	if !known {
		return fmt.Errorf("job %s %s %s is wired to unknown job %s", jobID, field, m.Name, ref.JobID)
	}
	if srcStage >= stage {
		return fmt.Errorf("job %s %s %s is wired to job %s, which is not in an earlier stage", jobID, field, m.Name, ref.JobID)
	}

	// Outputs are only known once the bundle has run, the others are in the plan
	if ref.Kind != WiringOutput {
		if _, defined := w.WiringSource(ref); !defined {
			return fmt.Errorf("job %s %s %s is wired to %s %s of job %s, which does not define it", jobID, field, m.Name, ref.Kind.singular(), ref.Name, ref.JobID)
		}
	}
	return nil
}

// WiringSource finds the parameter or credential that a wiring reference
// points at in the plan.
func (w Workflow) WiringSource(ref WiringRef) (secrets.SourceMap, bool) {
	job, ok := w.FindJob(ref.JobID)
	if !ok {
		return secrets.SourceMap{}, false
	}

	var candidates secrets.StrategyList
	switch ref.Kind {
	case WiringParameter:
		candidates = job.Installation.Parameters.Parameters
	case WiringCredential:
		candidates = job.Credentials
	}
	for _, c := range candidates {
		if c.Name == ref.Name {
			return c, true
		}
	}
	return secrets.SourceMap{}, false
}

// FindJob returns the job with the specified ID.
func (w Workflow) FindJob(id string) (Job, bool) {
	for _, stage := range w.Stages {
		if job, ok := stage.Jobs[id]; ok {
			return job, true
		}
	}
	return Job{}, false
}

// SortedJobIDs returns the IDs of the stage's jobs in the order that they run.
func (s Stage) SortedJobIDs() []string {
	ids := make([]string, 0, len(s.Jobs))
	for id := range s.Jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// stageIndexByJobID maps every job ID to the index of the stage it is in.
func (w Workflow) stageIndexByJobID() map[string]int {
	stageOf := make(map[string]int)
	for i, stage := range w.Stages {
		for id := range stage.Jobs {
			stageOf[id] = i
		}
	}
	return stageOf
}
