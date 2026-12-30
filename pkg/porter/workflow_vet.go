package porter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/config"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
)

// vetWorkflow confirms before anything runs that every job has what it needs,
// so that the workflow doesn't fail halfway through. Each job that runs must
// pass vetJob. Every problem that is found is returned.
func (p *Porter) vetWorkflow(ctx context.Context, w storage.Workflow) error {
	problems := []error{p.checkDockerHostAccess(w), p.checkJobActions(ctx, w)}
	// What earlier jobs pass to an installation is saved on it before a later
	// job runs
	planned := make(map[string]secrets.StrategyList)
	for _, job := range jobsInRunOrder(w) {
		if job.Action == storage.JobActionSkip {
			if !w.HasSucceeded(job.ID) {
				problems = append(problems, p.checkWiredOutputs(ctx, w, job, true))
			}
			continue
		}
		installation := job.Installation.Namespace + "/" + job.Installation.Name
		if !w.HasSucceeded(job.ID) {
			def, resolved, err := p.vetJob(ctx, w, job)
			problems = append(problems, err)
			if resolved {
				// Only before anything runs: both depend on the plan alone, and a
				// job removes the parameters that its bundle dropped from the
				// installation, after which they look like new ones
				problems = append(problems, p.checkUndeclaredParameters(ctx, job, def, planned[installation]), p.checkWiredSecrets(ctx, w, job, def))
			}
		}
		planned[installation] = append(planned[installation], job.Installation.Parameters.Parameters...)
	}
	return errors.Join(problems...)
}

// checkWiredOutputs checks that every output that a job is wired to, directly
// or through other jobs, will exist when the job needs it. A job that has yet to run must have a bundle that
// declares the output. A job that is skipped, or has already run, produces
// nothing more, so its installation must have saved it. resolved is false when
// the consuming job's bundle couldn't be resolved, so what depends on it isn't
// checked.
func (p *Porter) checkWiredOutputs(ctx context.Context, w storage.Workflow, job storage.Job, resolved bool) error {
	var problems []error
	wired := map[string]secrets.StrategyList{
		"parameter":  job.Installation.Parameters.Parameters,
		"credential": job.Credentials,
	}
	for _, field := range []string{"parameter", "credential"} {
		for _, m := range wired[field] {
			// Another job, such as a skipped one, can pass a value on, so check
			// the output that it comes from
			src, _ := followWiring(w, m)
			ref, isWired, err := storage.ParseWiringRef(src.Source)
			if err != nil {
				problems = append(problems, fmt.Errorf("job %s %s %s has an %w", job.ID, field, m.Name, err))
				continue
			}
			if !isWired || ref.Kind != storage.WiringOutput {
				continue
			}
			produced, err := p.jobProducesOutput(ctx, w, ref)
			if err != nil {
				problems = append(problems, fmt.Errorf("job %s %s %s: %w", job.ID, field, m.Name, err))
				continue
			}
			if !produced {
				problems = append(problems, fmt.Errorf("job %s %s %s is wired to output %s, which job %s does not produce", job.ID, field, m.Name, ref.Name, ref.JobID))
				continue
			}
			if field == "parameter" && resolved {
				problems = append(problems, p.checkSensitiveWiring(ctx, w, job, m.Name, ref))
			}
		}
	}
	return errors.Join(problems...)
}

// checkWiredSecrets rejects a parameter that isn't sensitive and takes its
// value from another job's credential or sensitive parameter, directly or
// through other jobs. Sensitive outputs are checked by checkWiredOutputs.
func (p *Porter) checkWiredSecrets(ctx context.Context, w storage.Workflow, job storage.Job, def cnab.ExtendedBundle) error {
	var problems []error
	for _, m := range job.Installation.Parameters.Parameters {
		if def.IsSensitiveParameter(m.Name) {
			continue
		}
		for src := m; isWiredSource(src); {
			// Outputs end the chain, and parse errors are reported by checkWiredOutputs
			ref, _, err := storage.ParseWiringRef(src.Source)
			if err != nil || ref.Kind == storage.WiringOutput {
				break
			}
			kind, secret := "credential", true
			if ref.Kind == storage.WiringParameter {
				producer, _ := w.FindJob(ref.JobID)
				bun, err := p.resolveJobBundle(ctx, producer)
				if err != nil {
					problems = append(problems, err)
					break
				}
				kind, secret = "parameter", bun.IsSensitiveParameter(ref.Name)
			}
			if secret {
				problems = append(problems, fmt.Errorf("job %s parameter %s is not sensitive, but is wired to sensitive %s %s of job %s", job.ID, m.Name, kind, ref.Name, ref.JobID))
				break
			}
			next, ok := w.WiringSource(ref)
			if !ok {
				break
			}
			src = next
		}
	}
	return errors.Join(problems...)
}

// checkSensitiveWiring rejects wiring a sensitive output to a parameter that
// is not sensitive. The value of a parameter that isn't sensitive is saved on
// the run in plaintext, which would expose a value that the bundle protects.
func (p *Porter) checkSensitiveWiring(ctx context.Context, w storage.Workflow, job storage.Job, param string, ref storage.WiringRef) error {
	producer, _ := w.FindJob(ref.JobID)
	sensitive, err := p.isOutputSensitive(ctx, w, producer, ref.Name)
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
// that is skipped, or has already run, produces nothing more, so its output is
// the one that is saved.
func (p *Porter) isOutputSensitive(ctx context.Context, w storage.Workflow, producer storage.Job, output string) (bool, error) {
	if !isPending(w, producer) {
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

// jobProducesOutput determines if a job will have the output when a later job
// needs it. The error explains why a saved output can't be read.
func (p *Porter) jobProducesOutput(ctx context.Context, w storage.Workflow, ref storage.WiringRef) (bool, error) {
	producer, ok := w.FindJob(ref.JobID)
	if !ok {
		return false, fmt.Errorf("unknown job %s", ref.JobID)
	}

	// Nothing more comes from a job that is skipped or has already run
	if !isPending(w, producer) {
		err := p.checkSavedOutput(ctx, producer.Installation.Namespace, producer.Installation.Name, ref.Name)
		if errors.Is(err, storage.ErrNotFound{}) {
			return false, nil
		}
		return err == nil, err
	}

	def, err := p.resolveJobBundle(ctx, producer)
	if err != nil {
		return false, err
	}
	// The runtime only collects an output when it applies to the job's action
	declared, ok := def.Outputs[ref.Name]
	return ok && declared.AppliesTo(producer.Action), nil
}

// isPending determines if a job has yet to run its bundle.
func isPending(w storage.Workflow, job storage.Job) bool {
	return job.Action != storage.JobActionSkip && !w.HasSucceeded(job.ID)
}

// checkSavedOutput checks that an installation has a saved output whose value
// can be read. The error is storage.ErrNotFound when there is no such output.
func (p *Porter) checkSavedOutput(ctx context.Context, namespace string, installation string, name string) error {
	output, err := p.Installations.GetLastOutput(ctx, namespace, installation, name)
	if err != nil {
		return err
	}
	if output.PersistError != "" {
		return fmt.Errorf("output %s of %s/%s could not be persisted: %s", name, namespace, installation, output.PersistError)
	}
	// The value of a sensitive output is kept in the secret store
	_, err = p.Sanitizer.RestoreOutput(ctx, output)
	return err
}

// recheckWorkflowJobs vets the jobs that have yet to run again, before the
// next of them runs, so that the workflow stops as soon as one of them can no
// longer be run.
func (p *Porter) recheckWorkflowJobs(ctx context.Context, w storage.Workflow, remaining []storage.Job) error {
	for _, job := range remaining {
		if job.Action == storage.JobActionSkip {
			continue
		}
		if _, _, err := p.vetJob(ctx, w, job); err != nil {
			return fmt.Errorf("could not continue the workflow: %w", err)
		}
	}
	return nil
}

// vetJob checks that a job that runs has a bundle that can be run, that the job
// gives it what it needs, and that the job is provided the bundles that it
// requires, including those of jobs that are skipped, and the outputs that it
// is wired to. Every problem that is found is returned. resolved is false when
// the job's bundle couldn't be resolved, so what depends on it wasn't checked.
func (p *Porter) vetJob(ctx context.Context, w storage.Workflow, job storage.Job) (def cnab.ExtendedBundle, resolved bool, err error) {
	def, err = p.resolveJobBundle(ctx, job)
	if err != nil {
		return def, false, errors.Join(err, p.checkWiredOutputs(ctx, w, job, false))
	}

	_, filesErr := p.workflowDependencyFiles(ctx, w, job, def)
	return def, true, errors.Join(p.vetWorkflowJob(ctx, w, job, def), filesErr, p.checkWiredOutputs(ctx, w, job, true))
}

// checkDockerHostAccess checks that the runtime driver can give the bundles
// access to the docker host, when that is allowed. It applies to every job
// that runs, whether or not its bundle needs the access.
func (p *Porter) checkDockerHostAccess(w storage.Workflow) error {
	runsBundles := slices.ContainsFunc(jobsInRunOrder(w), func(job storage.Job) bool {
		return job.Action != storage.JobActionSkip
	})
	if runsBundles && p.Data.AllowDockerHostAccess && p.Data.RuntimeDriver != config.RuntimeDriverDocker {
		return fmt.Errorf("allow-docker-host-access is enabled, but the runtime driver is %s", p.Data.RuntimeDriver)
	}
	return nil
}

// checkJobActions checks that the action of each job can be applied to its
// installation, by the same rules as porter install, upgrade and uninstall
// without --force. Each job sees what the jobs before it will have done.
func (p *Porter) checkJobActions(ctx context.Context, w storage.Workflow) error {
	type state struct{ exists, installed bool }
	states := make(map[string]state)

	var problems []error
	for _, job := range jobsInRunOrder(w) {
		// What a finished job did is already recorded on its installation
		if w.HasSucceeded(job.ID) {
			continue
		}
		name := job.Installation.Namespace + "/" + job.Installation.Name
		s, seen := states[name]
		if !seen {
			saved, err := p.Installations.GetInstallation(ctx, job.Installation.Namespace, job.Installation.Name)
			if err != nil && !errors.Is(err, storage.ErrNotFound{}) {
				problems = append(problems, fmt.Errorf("job %s: %w", job.ID, err))
				continue
			}
			s = state{exists: err == nil, installed: err == nil && saved.IsInstalled()}
		}

		switch job.Action {
		case cnab.ActionInstall:
			if s.installed {
				problems = append(problems, fmt.Errorf("job %s cannot install %s, which is already installed", job.ID, name))
			}
			s = state{exists: true, installed: true}
		case cnab.ActionUpgrade:
			if !s.installed {
				problems = append(problems, fmt.Errorf("job %s cannot upgrade %s, which is not installed", job.ID, name))
			}
			s = state{exists: true, installed: true}
		case cnab.ActionUninstall:
			// A failed install can be uninstalled, so it only has to exist
			if !s.exists {
				problems = append(problems, fmt.Errorf("job %s cannot uninstall %s, which does not exist", job.ID, name))
			}
			s = state{exists: true}
		case storage.JobActionSkip:
			if !s.installed {
				problems = append(problems, fmt.Errorf("job %s cannot skip %s, which is not installed", job.ID, name))
			}
		}
		states[name] = s
	}
	return errors.Join(problems...)
}

// vetWorkflowJob checks that the bundle of a job can be run, and that the job
// gives it what it needs. Every problem that is found is returned.
func (p *Porter) vetWorkflowJob(ctx context.Context, w storage.Workflow, job storage.Job, def cnab.ExtendedBundle) error {
	problems := []error{checkTemplatedSources(w, job)}
	extensions, err := def.ProcessRequiredExtensions()
	if err != nil {
		problems = append(problems, fmt.Errorf("job %s: %w", job.ID, err))
	}
	if _, needsDocker := extensions[cnab.DockerExtensionKey]; needsDocker && !p.Data.AllowDockerHostAccess {
		problems = append(problems, fmt.Errorf("job %s requires access to the docker host, but allow-docker-host-access is not enabled", job.ID))
	}
	for _, cred := range job.Credentials {
		if _, ok := def.Credentials[cred.Name]; !ok {
			problems = append(problems, fmt.Errorf("job %s passes credential %s, which its bundle does not declare", job.ID, cred.Name))
		}
	}
	problems = append(problems,
		p.checkJobParameters(ctx, w, job, def),
		p.checkJobCredentials(ctx, w, job, def))
	return errors.Join(problems...)
}

// checkUndeclaredParameters checks the parameters that the job passes to its
// bundle. The run drops one that the bundle doesn't declare. That is expected
// of a parameter that the installation already has, or that an earlier job
// gives it, such as one removed by a newer version of the bundle. Any other one
// is a mistake in the plan.
func (p *Porter) checkUndeclaredParameters(ctx context.Context, job storage.Job, def cnab.ExtendedBundle, planned secrets.StrategyList) error {
	saved, err := p.Installations.GetInstallation(ctx, job.Installation.Namespace, job.Installation.Name)
	if err != nil && !errors.Is(err, storage.ErrNotFound{}) {
		return fmt.Errorf("job %s: %w", job.ID, err)
	}

	var problems []error
	for _, param := range job.Installation.Parameters.Parameters {
		if _, ok := def.Parameters[param.Name]; ok {
			continue
		}
		known := saved.Parameters.Parameters.Contains(param.Name) || planned.Contains(param.Name)
		if isWiredSource(param) || !known {
			problems = append(problems, fmt.Errorf("job %s passes parameter %s, which its bundle does not declare", job.ID, param.Name))
		}
	}
	return errors.Join(problems...)
}

// isWiredSource determines if a parameter or credential is wired to a value of
// another job.
func isWiredSource(m secrets.SourceMap) bool {
	return m.Source.Strategy == storage.WorkflowWiringStrategy
}

// followWiring returns a job's parameter or credential with the source that
// its value comes from, following wiring to another job's parameter or
// credential. Returns false when the value is the output of a job, which isn't
// known until that job has run, or when the wiring leads nowhere.
func followWiring(w storage.Workflow, m secrets.SourceMap) (secrets.SourceMap, bool) {
	// Validate has checked that wiring only points to earlier stages
	for isWiredSource(m) {
		ref, _, err := storage.ParseWiringRef(m.Source)
		if err != nil || ref.Kind == storage.WiringOutput {
			return m, false
		}
		src, ok := w.WiringSource(ref)
		if !ok {
			return m, false
		}
		m.Source = src.Source
	}
	return m, true
}

// plannedSources returns those of a job's parameters or credentials that can be
// resolved before any job has run.
func plannedSources(w storage.Workflow, sources secrets.StrategyList) secrets.StrategyList {
	var planned secrets.StrategyList
	for _, m := range sources {
		if src, ok := followWiring(w, m); ok && src.Source.Strategy != wiringTemplateStrategy {
			planned = append(planned, src)
		}
	}
	return planned
}

// checkTemplatedSources rejects a value built from references mixed with other
// text. A plan can describe one, but a job can't be run with it yet.
func checkTemplatedSources(w storage.Workflow, job storage.Job) error {
	var problems []error
	check := func(kind string, sources secrets.StrategyList) {
		for _, m := range sources {
			if src, ok := followWiring(w, m); ok && src.Source.Strategy == wiringTemplateStrategy {
				problems = append(problems, fmt.Errorf("job %s %s %s combines references with other text, which is not supported yet", job.ID, kind, m.Name))
			}
		}
	}
	check("parameter", job.Installation.Parameters.Parameters)
	check("credential", job.Credentials)
	return errors.Join(problems...)
}

// checkJobParameters checks that the job's parameters and parameter sets can be
// resolved, and that every parameter that the job's action requires is
// supplied by the job, which includes wiring, or by one of those sets. A
// default does not satisfy a required parameter. A parameter source satisfies
// it when the source will have a value. A source with a saved value that can't
// be read is rejected, whether or not the parameter is required.
//
// The resolved values are discarded, they are resolved again when the job runs.
func (p *Porter) checkJobParameters(ctx context.Context, w storage.Workflow, job storage.Job, def cnab.ExtendedBundle) error {
	// The run drops the installation's parameters that the bundle doesn't declare
	overrides := slices.DeleteFunc(slices.Clone(job.Installation.Parameters.Parameters), func(m secrets.SourceMap) bool {
		_, declared := def.Parameters[m.Name]
		return !declared
	})

	var problems []error
	// Each set is checked on its own, so that one that fails doesn't hide what
	// the others supply
	values := secrets.Set{}
	fromSets := make(map[string]struct{})
	for _, setName := range job.Installation.ParameterSets {
		set, err := p.Parameters.GetParameterSetWithFallback(ctx, job.Installation.Namespace, setName)
		if err == nil {
			for _, m := range set.Parameters {
				if !overrides.Contains(m.Name) {
					fromSets[m.Name] = struct{}{}
				}
			}
			var resolved secrets.Set
			resolved, err = p.loadParameterSets(ctx, def, job.Installation.Namespace, []string{setName}, overrides)
			maps.Copy(values, resolved)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("job %s parameter sets %s: %w", job.ID, setName, err))
		}
	}

	// Set paths can pass through loadParameterSets even when overridden.
	// Drop them before resolving job values, including those deferred to a later stage.
	for _, override := range overrides {
		delete(values, override.Name)
	}

	own := storage.NewParameterSet("", "", plannedSources(w, overrides)...)
	if resolved, err := p.Parameters.ResolveAll(ctx, own, own.Keys()); err != nil {
		problems = append(problems, fmt.Errorf("job %s parameters: %w", job.ID, err))
	} else {
		maps.Copy(values, resolved)
	}

	var sources cnab.ParameterSources
	if def.HasParameterSources() {
		var err error
		if sources, err = def.ReadParameterSources(); err != nil {
			problems = append(problems, fmt.Errorf("job %s: %w", job.ID, err))
		}
	}

	// The run fails on a set's parameter that the bundle doesn't declare, unless
	// it is named for one of the bundle's dependencies, e.g. mysql#database
	for _, name := range slices.Sorted(maps.Keys(fromSets)) {
		if _, ok := def.Parameters[name]; !ok && !strings.Contains(name, "#") {
			problems = append(problems, fmt.Errorf("job %s parameter sets %s: the bundle does not declare parameter %s", job.ID, strings.Join(job.Installation.ParameterSets, ", "), name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(def.Parameters)) {
		param := def.Parameters[name]
		// Execution converts supplied values before filtering by action.
		if raw, known := values[name]; known {
			if err := p.checkParameterValue(ctx, job, def, name, raw); err != nil {
				problems = append(problems, err)
			}
		}
		if overrides.Contains(name) {
			continue
		}
		if _, ok := fromSets[name]; ok {
			continue
		}
		// The run resolves the source of every parameter that isn't given a
		// value, required or not
		if source, ok := sources[name]; ok {
			available, err := p.parameterSourceAvailable(ctx, w, job, def, source)
			if err != nil {
				problems = append(problems, fmt.Errorf("job %s parameter %s: %w", job.ID, name, err))
				continue
			}
			if available {
				continue
			}
		}
		if !param.Required || !param.AppliesTo(job.Action) {
			continue
		}
		problems = append(problems, fmt.Errorf("job %s requires parameter %s, which is not supplied", job.ID, name))
	}
	return errors.Join(problems...)
}

// checkParameterValue uses the run's conversion and schema checks on just
// this value. Other required parameters may depend on jobs that haven't run.
func (p *Porter) checkParameterValue(ctx context.Context, job storage.Job, def cnab.ExtendedBundle, name, raw string) error {
	param := def.Parameters[name]
	def.Parameters = map[string]bundle.Parameter{name: param}
	def.Custom = maps.Clone(def.Custom)
	delete(def.Custom, cnab.ParameterSourcesExtensionKey)
	_, err := p.finalizeParameters(ctx, job.Installation, def, job.Action, secrets.Set{name: raw})
	if err != nil {
		// Conversion and schema errors can include the resolved secret.
		return fmt.Errorf("job %s parameter %s: value does not match the bundle definition %s", job.ID, name, param.Definition)
	}
	return nil
}

// parameterSourceAvailable determines if one of a parameter's sources will
// have a value when the job runs: an output that its installation has saved,
// or that an earlier job will produce. The error explains why the saved output
// that the run would use can't be read.
func (p *Porter) parameterSourceAvailable(ctx context.Context, w storage.Workflow, job storage.Job, def cnab.ExtendedBundle, source cnab.ParameterSource) (bool, error) {
	namespace := job.Installation.Namespace
	for _, s := range source.ListSourcesByPriority() {
		// Find the output in the same place that the run looks for it
		installation, output := job.Installation.Name, ""
		switch src := s.(type) {
		case cnab.OutputParameterSource:
			output = src.OutputName
		case cnab.DependencyOutputParameterSource:
			installation, output = def.BuildPrerequisiteInstallationName(installation, src.Dependency), src.OutputName
		default:
			continue
		}

		saved := p.checkSavedOutput(ctx, namespace, installation, output)
		if saved == nil {
			return true, nil
		}

		// An earlier job may produce the output, replacing one that can't be read
		for _, earlier := range jobsInRunOrder(w) {
			if earlier.ID == job.ID {
				break
			}
			if !isPending(w, earlier) || earlier.Installation.Namespace != namespace || earlier.Installation.Name != installation {
				continue
			}
			produced, err := p.jobProducesOutput(ctx, w, storage.WiringRef{JobID: earlier.ID, Kind: storage.WiringOutput, Name: output})
			if err != nil || produced {
				return produced, err
			}
		}

		// The run takes the first output that was saved, so a later source is no
		// fallback for one that can't be read
		if !errors.Is(saved, storage.ErrNotFound{}) {
			return false, saved
		}
	}
	return false, nil
}

// checkJobCredentials checks that the job's credentials, and those that it
// takes from its credential sets, can be resolved, and that every credential
// that the job's action requires is supplied by the job, which includes wiring,
// or by one of those sets.
//
// The resolved values are discarded, they are resolved again when the job runs.
func (p *Porter) checkJobCredentials(ctx context.Context, w storage.Workflow, job storage.Job, def cnab.ExtendedBundle) error {
	var problems []error
	// Each set is read on its own, so that a missing one doesn't hide what the
	// others supply. A later set replaces the credentials of an earlier one.
	fromSets := make(map[string]secrets.SourceMap)
	for _, setName := range job.Installation.CredentialSets {
		set, err := p.resolveCredentialSets(ctx, job.Installation.Namespace, []string{setName}, def.Bundle, job.Action)
		if err != nil {
			problems = append(problems, fmt.Errorf("job %s: %w", job.ID, err))
			continue
		}
		for _, c := range set.Credentials {
			fromSets[c.Name] = c
		}
	}

	// The job's own credentials replace those of its sets
	used := storage.NewInternalCredentialSet()
	for _, name := range slices.Sorted(maps.Keys(fromSets)) {
		if !job.Credentials.Contains(name) {
			used.Credentials = append(used.Credentials, fromSets[name])
		}
	}
	if _, err := p.Credentials.ResolveAll(ctx, used, used.Keys()); err != nil {
		problems = append(problems, fmt.Errorf("job %s credential sets %s: %w", job.ID, strings.Join(job.Installation.CredentialSets, ", "), err))
	}
	own := storage.NewInternalCredentialSet(plannedSources(w, job.Credentials)...)
	if _, err := p.Credentials.ResolveAll(ctx, own, own.Keys()); err != nil {
		problems = append(problems, fmt.Errorf("job %s credentials: %w", job.ID, err))
	}

	supplied := mergeCredentials(used.Credentials, job.Credentials)
	for _, name := range slices.Sorted(maps.Keys(def.Credentials)) {
		cred := def.Credentials[name]
		if cred.Required && cred.AppliesTo(job.Action) && !supplied.Contains(name) {
			problems = append(problems, fmt.Errorf("job %s requires credential %s, which is not supplied", job.ID, name))
		}
	}
	return errors.Join(problems...)
}
