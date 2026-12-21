package porter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/experimental"
	"get.porter.sh/porter/pkg/runtime"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"get.porter.sh/porter/pkg/tracing"
	"github.com/cnabio/cnab-go/secrets/host"
)

// RunWorkflow runs the execution plan described by a workflow: its stages
// in order, and the jobs within each stage one at a time. The workflow's
// status is saved as each job progresses so that it can be monitored.
func (p *Porter) RunWorkflow(ctx context.Context, w storage.Workflow) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if !p.IsFeatureEnabled(experimental.FlagDependenciesV2) {
		return span.Error(fmt.Errorf("running a workflow requires the %s experimental feature to be enabled", experimental.DependenciesV2))
	}
	if err := w.Validate(); err != nil {
		return span.Error(fmt.Errorf("invalid workflow: %w", err))
	}

	if err := p.checkWorkflowOutputs(ctx, w); err != nil {
		return span.Error(fmt.Errorf("invalid workflow: %w", err))
	}

	// The workflow is saved as it runs, so keep sensitive values out of it
	w, err := p.sanitizeWorkflow(ctx, w)
	if err != nil {
		return span.Error(err)
	}

	w.Status.Status = cnab.StatusPending
	w.Status.Jobs = make(map[string]storage.JobStatus)
	for _, stage := range w.Stages {
		for id := range stage.Jobs {
			w.Status.Jobs[id] = storage.JobStatus{Status: cnab.StatusPending}
		}
	}
	w.Status.Modified = time.Now()
	// Replace any status saved by an earlier run of this workflow
	if err := p.Workflows.UpsertWorkflow(ctx, w); err != nil {
		return span.Error(fmt.Errorf("could not save workflow %s: %w", w.ID, err))
	}

	w.Status.Status = cnab.StatusRunning
	if err := p.saveWorkflow(ctx, &w); err != nil {
		return span.Error(err)
	}

	for _, stage := range w.Stages {
		for _, id := range stage.SortedJobIDs() {
			if err := p.runWorkflowJob(ctx, &w, stage.Jobs[id]); err != nil {
				// Record the failure even when the run was canceled
				saveCtx, cancel := detachedContext(ctx)
				defer cancel()
				return span.Error(p.failWorkflow(saveCtx, &w, id, err))
			}
		}
	}

	w.Status.Status = cnab.StatusSucceeded
	return span.Error(p.saveWorkflow(ctx, &w))
}

// sanitizeWorkflow returns a copy of the workflow that is safe to save: the
// literal values of sensitive parameters and of credentials are moved to the
// secret store, and replaced with references to them. Wiring to the output
// of another job is left as it is, it isn't resolved until the job runs.
func (p *Porter) sanitizeWorkflow(ctx context.Context, w storage.Workflow) (storage.Workflow, error) {
	stages := make([]storage.Stage, len(w.Stages))
	for i, stage := range w.Stages {
		jobs := make(map[string]storage.Job, len(stage.Jobs))
		for id, job := range stage.Jobs {
			cleaned, err := p.sanitizeWorkflowJob(ctx, w.ID, job)
			if err != nil {
				return w, fmt.Errorf("could not remove sensitive values from job %s: %w", id, err)
			}
			jobs[id] = cleaned
		}
		stages[i] = storage.Stage{Jobs: jobs}
	}
	w.Stages = stages
	return w, nil
}

func (p *Porter) sanitizeWorkflowJob(ctx context.Context, workflowID string, job storage.Job) (storage.Job, error) {
	// Name the secrets after the job so that they can be traced back to it
	secretID := workflowID + "-" + job.ID

	if slices.ContainsFunc(job.Installation.Parameters.Parameters, isLiteral) {
		def, err := p.resolveJobBundle(ctx, job)
		if err != nil {
			return job, err
		}

		dirty := slices.Clone(job.Installation.Parameters.Parameters)
		for i := range dirty {
			if isLiteral(dirty[i]) {
				// The sanitizer saves the resolved value of a sensitive parameter
				dirty[i].ResolvedValue = dirty[i].Source.Hint
			}
		}
		cleaned, err := p.Sanitizer.CleanParameters(ctx, dirty, def, secretID)
		if err != nil {
			return job, err
		}
		for i := range cleaned {
			cleaned[i].ResolvedValue = ""
		}
		job.Installation.Parameters.Parameters = cleaned
	}

	if slices.ContainsFunc(job.Credentials, isLiteral) {
		creds := slices.Clone(job.Credentials)
		for i, c := range creds {
			if !isLiteral(c) {
				continue
			}
			key := secretID + "-" + c.Name
			if err := p.Secrets.Create(ctx, secrets.SourceSecret, key, c.Source.Hint); err != nil {
				return job, fmt.Errorf("could not save credential %s to the secret store: %w", c.Name, err)
			}
			creds[i].Source = secrets.Source{Strategy: secrets.SourceSecret, Hint: key}
		}
		job.Credentials = creds
	}
	return job, nil
}

// isLiteral determines if a parameter or credential has its value written
// out, as opposed to being a reference to where the value is.
func isLiteral(m secrets.SourceMap) bool {
	return m.Source.Strategy == host.SourceValue
}

// checkWorkflowOutputs confirms before anything runs that every job has
// what it needs, so that the workflow doesn't fail halfway through. Each job
// must be provided the bundles that it requires, and every output that a job
// is wired to must exist when the job needs it.
//
// A job that runs must have a bundle that declares the output. A job that is
// skipped doesn't run, so its installation must already have the output.
func (p *Porter) checkWorkflowOutputs(ctx context.Context, w storage.Workflow) error {
	for _, stage := range w.Stages {
		for _, id := range stage.SortedJobIDs() {
			job := stage.Jobs[id]
			if job.Action != storage.JobActionSkip {
				if _, err := p.workflowDependencyFiles(ctx, w, job); err != nil {
					return err
				}
			}
			wired := map[string]secrets.StrategyList{
				"parameter":  job.Installation.Parameters.Parameters,
				"credential": job.Credentials,
			}
			for _, field := range []string{"parameter", "credential"} {
				for _, m := range wired[field] {
					ref, isWired, err := storage.ParseWiringRef(m.Source)
					if err != nil {
						return fmt.Errorf("job %s %s %s has an %w", id, field, m.Name, err)
					}
					if !isWired || ref.Kind != storage.WiringOutput {
						continue
					}
					produced, err := p.jobProducesOutput(ctx, w, ref)
					if err != nil {
						return err
					}
					if !produced {
						return fmt.Errorf("job %s %s %s is wired to output %s, which job %s does not produce", id, field, m.Name, ref.Name, ref.JobID)
					}
					if field == "parameter" {
						if err := p.checkSensitiveWiring(ctx, w, job, m.Name, ref); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// checkSensitiveWiring rejects wiring a sensitive output to a parameter that
// is not sensitive. The value of a parameter that isn't sensitive is saved on
// the run in plaintext, which would expose a value that the bundle protects.
func (p *Porter) checkSensitiveWiring(ctx context.Context, w storage.Workflow, job storage.Job, param string, ref storage.WiringRef) error {
	producer, _ := w.FindJob(ref.JobID)
	sensitive, err := p.isOutputSensitive(ctx, producer, ref.Name)
	if err != nil {
		return err
	}
	if !sensitive {
		return nil
	}

	def, err := p.resolveJobBundle(ctx, job)
	if err != nil {
		return err
	}
	if !def.IsSensitiveParameter(param) {
		return fmt.Errorf("job %s parameter %s is not sensitive, but is wired to sensitive output %s of job %s", job.ID, param, ref.Name, ref.JobID)
	}
	return nil
}

// isOutputSensitive determines if the output of a job is sensitive. A job
// that is skipped doesn't run, so its output is the one already saved.
func (p *Porter) isOutputSensitive(ctx context.Context, producer storage.Job, output string) (bool, error) {
	if producer.Action == storage.JobActionSkip {
		saved, err := p.Installations.GetLastOutput(ctx, producer.Installation.Namespace, producer.Installation.Name, output)
		if err != nil {
			return false, err
		}
		return saved.Key != "", nil
	}

	def, err := p.resolveJobBundle(ctx, producer)
	if err != nil {
		return false, err
	}
	return def.IsOutputSensitive(output)
}

// jobProducesOutput determines if a job will have the output once the
// workflow has run it.
func (p *Porter) jobProducesOutput(ctx context.Context, w storage.Workflow, ref storage.WiringRef) (bool, error) {
	producer, ok := w.FindJob(ref.JobID)
	if !ok {
		return false, fmt.Errorf("unknown job %s", ref.JobID)
	}

	if producer.Action == storage.JobActionSkip {
		output, err := p.Installations.GetLastOutput(ctx, producer.Installation.Namespace, producer.Installation.Name, ref.Name)
		if errors.Is(err, storage.ErrNotFound{}) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// An output that couldn't be saved has no value to give to the consumer
		return output.PersistError == "", nil
	}

	def, err := p.resolveJobBundle(ctx, producer)
	if err != nil {
		return false, err
	}
	// The runtime only collects an output when it applies to the job's action
	declared, ok := def.Outputs[ref.Name]
	return ok && declared.AppliesTo(producer.Action), nil
}

// workflowSaveTimeout bounds how long saving status can take after the
// context that ran a workflow has ended.
const workflowSaveTimeout = 30 * time.Second

// detachedContext returns a context that keeps the values of ctx, such as
// its trace, but isn't canceled with it, so that status can still be saved
// after a workflow is canceled or reaches its deadline.
func detachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), workflowSaveTimeout)
}

// resolveJobBundle finds the definition of the bundle that a job runs.
func (p *Porter) resolveJobBundle(ctx context.Context, job storage.Job) (cnab.ExtendedBundle, error) {
	ref, ok, err := job.Installation.Bundle.GetBundleReference()
	if err != nil {
		return cnab.ExtendedBundle{}, fmt.Errorf("job %s has an invalid bundle reference: %w", job.ID, err)
	}
	if !ok {
		return cnab.ExtendedBundle{}, fmt.Errorf("job %s does not define a valid bundle reference", job.ID)
	}

	opts := NewInstallOptions()
	opts.Reference = ref.String()
	resolved, err := opts.GetBundleReference(ctx, p)
	if err != nil {
		return cnab.ExtendedBundle{}, err
	}
	return resolved.Definition, nil
}

// workflowDependencyFiles returns the files that a job's bundle needs in its
// invocation image for each of the bundles it requires: the definition of
// the bundle, which the job that satisfies the requirement has already run.
// That job is one of the jobs that this job depends on, so unlike when a
// bundle is installed on its own, the dependencies aren't run again.
//
// The files are keyed by their path in the invocation image.
func (p *Porter) workflowDependencyFiles(ctx context.Context, w storage.Workflow, job storage.Job) (map[string]string, error) {
	def, err := p.resolveJobBundle(ctx, job)
	if err != nil {
		return nil, err
	}

	required, err := requiredBundles(def)
	if err != nil {
		return nil, fmt.Errorf("job %s: %w", job.ID, err)
	}

	var files map[string]string
	for _, alias := range slices.Sorted(maps.Keys(required)) {
		provider, ok := findRequirementProvider(w, job, alias, required[alias])
		if !ok {
			return nil, fmt.Errorf("job %s requires %s, which none of the jobs it depends on provide", job.ID, alias)
		}
		depDef, err := p.resolveJobBundle(ctx, provider)
		if err != nil {
			return nil, err
		}
		contents, err := json.Marshal(depDef.Bundle)
		if err != nil {
			return nil, fmt.Errorf("could not encode the definition of %s for job %s: %w", alias, job.ID, err)
		}
		if files == nil {
			files = make(map[string]string, len(required))
		}
		files[runtime.GetDependencyDefinitionPath(alias)] = string(contents)
	}
	return files, nil
}

// requiredBundles lists the bundles that a bundle requires, by the alias
// that the bundle uses for them, with the reference of the required bundle.
func requiredBundles(def cnab.ExtendedBundle) (map[string]string, error) {
	required := make(map[string]string)
	if def.HasDependenciesV2() {
		deps, err := def.ReadDependenciesV2()
		if err != nil {
			return nil, err
		}
		for alias, dep := range deps.Requires {
			required[alias] = dep.Bundle
		}
	}
	if def.HasDependenciesV1() {
		deps, err := def.ReadDependenciesV1()
		if err != nil {
			return nil, err
		}
		for alias, dep := range deps.Requires {
			required[alias] = dep.Bundle
		}
	}
	return required, nil
}

// findRequirementProvider finds the job, among those that a job depends on,
// that satisfies one of the job's requirements. The job is found by the
// alias that it was created for, or else by the bundle that it runs.
func findRequirementProvider(w storage.Workflow, job storage.Job, alias string, bundleRef string) (storage.Job, bool) {
	candidates := make([]storage.Job, 0, len(job.DependsOn))
	for _, id := range job.DependsOn {
		if dep, ok := w.FindJob(id); ok {
			candidates = append(candidates, dep)
		}
	}

	for _, c := range candidates {
		if c.Alias == alias {
			return c, true
		}
	}

	// A dependency shared by several bundles is recorded under only one alias
	want, err := cnab.ParseOCIReference(bundleRef)
	if err != nil {
		return storage.Job{}, false
	}
	for _, c := range candidates {
		if c.Installation.Bundle.Repository == want.Repository() {
			return c, true
		}
	}
	return storage.Job{}, false
}

// failWorkflow records that a job failed, and with it the workflow. Jobs
// that have not run yet are left pending. The job's error is returned, along
// with any error from saving the status.
func (p *Porter) failWorkflow(ctx context.Context, w *storage.Workflow, jobID string, jobErr error) error {
	w.UpdateJob(jobID, func(s *storage.JobStatus) {
		s.Status = cnab.StatusFailed
		s.Message = jobErr.Error()
	})
	w.Status.Status = cnab.StatusFailed

	return errors.Join(fmt.Errorf("job %s failed: %w", jobID, jobErr), p.saveWorkflow(ctx, w))
}

// runWorkflowJob runs a single job, saving the workflow's status when the
// job starts and when it finishes.
func (p *Porter) runWorkflowJob(ctx context.Context, w *storage.Workflow, job storage.Job) error {
	ctx, span := tracing.StartSpan(ctx)
	defer span.EndSpan()

	if job.Action == storage.JobActionSkip {
		return p.skipWorkflowJob(ctx, w, job)
	}

	inst, actionOpts, err := p.prepareWorkflowJob(ctx, w, job)
	if err != nil {
		return err
	}

	args, err := p.BuildActionArgs(ctx, inst, actionOpts)
	if err != nil {
		return err
	}

	files, err := p.workflowDependencyFiles(ctx, *w, job)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		if args.Files == nil {
			args.Files = make(map[string]string, len(files))
		}
		maps.Copy(args.Files, files)
	}

	creds, err := p.resolveWorkflowWiring(ctx, w, job.Credentials)
	if err != nil {
		return fmt.Errorf("job %s: %w", job.ID, err)
	}
	args.Run.Credentials.Credentials = mergeCredentials(args.Run.Credentials.Credentials, creds)

	w.UpdateJob(job.ID, func(s *storage.JobStatus) {
		s.Status = cnab.StatusRunning
		s.RunID = args.Run.ID
	})
	if err := p.saveWorkflow(ctx, w); err != nil {
		return err
	}

	execErr := p.CNAB.Execute(ctx, args)
	// Record the results even when the run failed or was canceled, so that a failure can be investigated
	resultsCtx, cancel := detachedContext(ctx)
	defer cancel()
	if err := p.recordJobResults(resultsCtx, w, job.ID, args.Run.ID); err != nil {
		return errors.Join(execErr, err)
	}
	if execErr != nil {
		return execErr
	}

	w.UpdateJob(job.ID, func(s *storage.JobStatus) { s.Status = cnab.StatusSucceeded })
	return p.saveWorkflow(ctx, w)
}

// skipWorkflowJob marks a job as done without running a bundle, because its
// installation is already in the desired state.
func (p *Porter) skipWorkflowJob(ctx context.Context, w *storage.Workflow, job storage.Job) error {
	w.UpdateJob(job.ID, func(s *storage.JobStatus) { s.Status = cnab.StatusRunning })
	if err := p.saveWorkflow(ctx, w); err != nil {
		return err
	}

	w.UpdateJob(job.ID, func(s *storage.JobStatus) {
		s.Status = cnab.StatusSucceeded
		s.Message = "skipped, the installation is already up-to-date"
	})
	return p.saveWorkflow(ctx, w)
}

// prepareWorkflowJob saves the installation that a job acts on, with the
// job's wiring resolved, and returns it with the options for its action.
//
// The resolved wiring is saved in the installation's parameters like any
// other parameter override. This is safe for sensitive outputs because those
// are resolved to a reference to the secret store, not their value.
func (p *Porter) prepareWorkflowJob(ctx context.Context, w *storage.Workflow, job storage.Job) (storage.Installation, BundleAction, error) {
	inst := job.Installation
	params, err := p.resolveWorkflowWiring(ctx, w, inst.Parameters.Parameters)
	if err != nil {
		return inst, nil, fmt.Errorf("job %s: %w", job.ID, err)
	}
	inst.Parameters.Parameters = params

	actionOpts, err := newWorkflowJobAction(job.Action)
	if err != nil {
		return inst, nil, err
	}

	ref, ok, err := inst.Bundle.GetBundleReference()
	if err != nil {
		return inst, nil, err
	}
	if !ok {
		return inst, nil, fmt.Errorf("job %s does not define a valid bundle reference", job.ID)
	}

	opts := actionOpts.GetOptions()
	opts.Reference = ref.String()
	opts.Name = inst.Name
	opts.Namespace = inst.Namespace
	opts.CredentialIdentifiers = inst.CredentialSets
	opts.ParameterSets = inst.ParameterSets
	opts.CurrentParamOverrides = inst.Parameters.Parameters

	if err := p.applyActionOptionsToInstallation(ctx, actionOpts, &inst); err != nil {
		return inst, nil, err
	}
	if err := actionOpts.Validate(ctx, nil, p); err != nil {
		return inst, nil, err
	}
	if err := p.Installations.UpsertInstallation(ctx, inst); err != nil {
		return inst, nil, err
	}
	return inst, actionOpts, nil
}

// resolveWorkflowWiring replaces each parameter or credential that is wired
// to a value of another job with a source for that value. This happens just
// before the job runs, once the jobs that it depends on have finished.
// Sources that aren't wired are returned untouched.
func (p *Porter) resolveWorkflowWiring(ctx context.Context, w *storage.Workflow, sources secrets.StrategyList) (secrets.StrategyList, error) {
	resolved := make(secrets.StrategyList, len(sources))
	for i, m := range sources {
		var err error
		resolved[i], err = p.resolveWiredSource(ctx, w, m)
		if err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

func (p *Porter) resolveWiredSource(ctx context.Context, w *storage.Workflow, m secrets.SourceMap) (secrets.SourceMap, error) {
	ref, wired, err := storage.ParseWiringRef(m.Source)
	if err != nil {
		return m, fmt.Errorf("%s has an %w", m.Name, err)
	}
	if !wired {
		return m, nil
	}

	if ref.Kind != storage.WiringOutput {
		// Use the same source as the parameter or credential that it is wired to
		src, ok := w.WiringSource(ref)
		if !ok {
			return m, fmt.Errorf("%s is wired to %s %s of job %s, which does not define it", m.Name, ref.Kind, ref.Name, ref.JobID)
		}
		src, err = p.resolveWiredSource(ctx, w, src)
		if err != nil {
			return m, err
		}
		m.Source = src.Source
		return m, nil
	}

	producer, found := w.FindJob(ref.JobID)
	if !found {
		return m, fmt.Errorf("%s is wired to unknown job %s", m.Name, ref.JobID)
	}
	output, err := p.Installations.GetLastOutput(ctx, producer.Installation.Namespace, producer.Installation.Name, ref.Name)
	if err != nil {
		return m, fmt.Errorf("could not get output %s of job %s for %s: %w", ref.Name, ref.JobID, m.Name, err)
	}
	if output.PersistError != "" {
		return m, fmt.Errorf("output %s of job %s for %s could not be persisted: %s", ref.Name, ref.JobID, m.Name, output.PersistError)
	}
	if output.Key != "" {
		// Sensitive outputs stay in the secret store
		m.Source = secrets.Source{Strategy: secrets.SourceSecret, Hint: output.Key}
	} else {
		m.Source = secrets.Source{Strategy: host.SourceValue, Hint: string(output.Value)}
	}
	return m, nil
}

// recordJobResults caches the results of the job's run on the workflow
// status, so that the job's outcome can be found from the workflow.
func (p *Porter) recordJobResults(ctx context.Context, w *storage.Workflow, jobID string, runID string) error {
	results, err := p.Installations.ListResults(ctx, runID)
	if err != nil {
		return fmt.Errorf("could not list the results of run %s: %w", runID, err)
	}

	w.UpdateJob(jobID, func(s *storage.JobStatus) {
		s.ResultIDs = nil
		for _, r := range results {
			s.ResultIDs = append(s.ResultIDs, r.ID)
		}
		if len(s.ResultIDs) > 0 {
			s.ResultID = s.ResultIDs[len(s.ResultIDs)-1]
		}
	})
	return nil
}

// mergeCredentials adds the credentials from override to base, replacing any
// credential in base that has the same name.
func mergeCredentials(base secrets.StrategyList, override secrets.StrategyList) secrets.StrategyList {
	merged := make(secrets.StrategyList, 0, len(base)+len(override))
	for _, c := range base {
		if !slices.ContainsFunc(override, func(o secrets.SourceMap) bool { return o.Name == c.Name }) {
			merged = append(merged, c)
		}
	}
	return append(merged, override...)
}

// newWorkflowJobAction creates the options for the action a job runs.
func newWorkflowJobAction(action string) (BundleAction, error) {
	switch action {
	case cnab.ActionInstall:
		return NewInstallOptions(), nil
	case cnab.ActionUpgrade:
		return NewUpgradeOptions(), nil
	case cnab.ActionUninstall:
		return NewUninstallOptions(), nil
	default:
		return nil, fmt.Errorf("unsupported workflow job action %s", action)
	}
}

func (p *Porter) saveWorkflow(ctx context.Context, w *storage.Workflow) error {
	w.Status.Modified = time.Now()
	if err := p.Workflows.UpdateWorkflow(ctx, *w); err != nil {
		return fmt.Errorf("could not save workflow %s: %w", w.ID, err)
	}
	return nil
}
