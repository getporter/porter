package porter

import (
	"context"
	"errors"
	"strings"
	"testing"

	"get.porter.sh/porter/pkg/cache"
	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	cnabprovider "get.porter.sh/porter/pkg/cnab/provider"
	"get.porter.sh/porter/pkg/experimental"
	"get.porter.sh/porter/pkg/runtime"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/cnabio/cnab-go/bundle/definition"
	"github.com/cnabio/cnab-go/secrets/host"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCNAB stands in for the CNAB runtime, the boundary where a job's bundle
// is executed. It records each run and fails the ones listed in failRefs.
type fakeCNAB struct {
	cnabprovider.CNABProvider
	ran      []cnabprovider.ActionArguments
	failRefs map[string]error
	// onRun is called after a run is recorded, to simulate the bundle's side effects.
	onRun func(cnabprovider.ActionArguments) error
}

func (f *fakeCNAB) Execute(_ context.Context, args cnabprovider.ActionArguments) error {
	f.ran = append(f.ran, args)
	if err := f.failRefs[args.BundleReference.Reference.String()]; err != nil {
		return err
	}
	if f.onRun != nil {
		return f.onRun(args)
	}
	return nil
}

// bundleWithStringOutput is a bundle with a single string output.
func bundleWithStringOutput(name string, output string) cnab.ExtendedBundle {
	return cnab.ExtendedBundle{Bundle: bundle.Bundle{
		Name: name, Version: "1.0.0",
		Definitions: definition.Definitions{"string": &definition.Schema{Type: "string"}},
		Outputs:     map[string]bundle.Output{output: {Definition: "string"}},
	}}
}

// markOutputSensitive makes an output of the bundle sensitive.
func markOutputSensitive(b cnab.ExtendedBundle, output string) cnab.ExtendedBundle {
	sensitive := true
	b.Definitions["secret"] = &definition.Schema{Type: "string", WriteOnly: &sensitive}
	out := b.Outputs[output]
	out.Definition = "secret"
	b.Outputs[output] = out
	return b
}

// markParamSensitive makes a parameter of the bundle sensitive.
func markParamSensitive(b cnab.ExtendedBundle, param string) cnab.ExtendedBundle {
	sensitive := true
	b.Definitions["secret"] = &definition.Schema{Type: "string", WriteOnly: &sensitive}
	p := b.Parameters[param]
	p.Definition = "secret"
	b.Parameters[param] = p
	return b
}

// declareCredentials adds optional credentials to the bundle.
func declareCredentials(b cnab.ExtendedBundle, names ...string) cnab.ExtendedBundle {
	b.Credentials = make(map[string]bundle.Credential, len(names))
	for _, name := range names {
		b.Credentials[name] = bundle.Credential{Location: bundle.Location{EnvironmentVariable: strings.ToUpper(name)}}
	}
	return b
}

// bundleWithStringParam is a bundle with a single string parameter.
func bundleWithStringParam(name string, param string) cnab.ExtendedBundle {
	return cnab.ExtendedBundle{Bundle: bundle.Bundle{
		Name: name, Version: "1.0.0",
		Definitions: definition.Definitions{"string": &definition.Schema{Type: "string"}},
		Parameters: map[string]bundle.Parameter{
			param: {Definition: "string", Required: false, Destination: &bundle.Location{EnvironmentVariable: "CONN"}},
		},
	}}
}

// newWorkflowTestPorter returns a porter with dependencies-v2 enabled, and
// the CNAB runtime replaced with a fake.
func newWorkflowTestPorter(t *testing.T, bundles map[string]cnab.ExtendedBundle) (*TestPorter, *fakeCNAB) {
	p := NewTestPorter(t)
	t.Cleanup(func() { _ = p.Close() })
	p.TestConfig.SetExperimentalFlags(experimental.FlagDependenciesV2)
	p.TestRegistry.MockPullBundle = newMockPullBundle(bundles)
	f := &fakeCNAB{CNABProvider: p.CNAB, failRefs: map[string]error{}}
	p.CNAB = f
	return p, f
}

// workflowJob builds a job that installs the named bundle as an installation
// of the same name.
func workflowJob(id string, name string, dependsOn ...string) storage.Job {
	inst := storage.NewInstallation("dev", name)
	inst.Bundle = storage.OCIReferenceParts{Repository: "example.com/" + name, Version: "v1.0.0"}
	return storage.Job{ID: id, Action: cnab.ActionInstall, Installation: inst, DependsOn: dependsOn}
}

// workflowOf builds a workflow whose stages hold the given jobs. The last
// job of the last stage is the root.
func workflowOf(stages ...[]storage.Job) storage.Workflow {
	w := storage.NewWorkflow("dev")
	for _, jobs := range stages {
		s := storage.Stage{Jobs: map[string]storage.Job{}}
		for _, j := range jobs {
			s.Jobs[j.ID] = j
			w.Root = j.ID
		}
		w.Stages = append(w.Stages, s)
	}
	return w
}

// bundlesFor serves a trivial bundle for each job's reference.
func bundlesFor(t *testing.T, w storage.Workflow) map[string]cnab.ExtendedBundle {
	bundles := map[string]cnab.ExtendedBundle{}
	for _, s := range w.Stages {
		for _, j := range s.Jobs {
			ref, ok, err := j.Installation.Bundle.GetBundleReference()
			require.NoError(t, err)
			require.True(t, ok)
			bundles[ref.String()] = v1TestBundle(j.Installation.Name, nil)
		}
	}
	return bundles
}

// recordSuccess updates the installation of a run, as the runtime does when the
// run succeeds.
func recordSuccess(t *testing.T, p *TestPorter, args cnabprovider.ActionArguments) {
	ctx := context.Background()
	inst, err := p.Installations.GetInstallation(ctx, args.Installation.Namespace, args.Installation.Name)
	require.NoError(t, err)
	inst.ApplyResult(args.Run, args.Run.NewResult(cnab.StatusSucceeded))
	require.NoError(t, p.Installations.UpdateInstallation(ctx, inst))
}

func TestPorter_RunWorkflow(t *testing.T) {
	ctx := context.Background()

	t.Run("reruns a partly failed workflow without repeating the jobs that succeeded", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "conn")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "conn"))
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return errors.New("boom")
			}
			recordSuccess(t, p, args)
			o := savedOutput("db", "conn", storage.Output{Value: []byte("db:5432")})
			o.RunID, o.ResultID = args.Run.ID, "01RESULT"
			return p.Installations.InsertOutput(ctx, o)
		}
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		dbRunID := f.ran[0].Run.ID
		f.ran, f.onRun = nil, nil

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
		assert.Equal(t, "app", f.ran[0].Installation.Name)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusSucceeded, got.Status.Status)
		assert.Equal(t, cnab.StatusSucceeded, got.Status.Jobs["01DB"].Status)
		assert.Equal(t, dbRunID, got.Status.Jobs["01DB"].RunID)
		assert.Equal(t, cnab.StatusSucceeded, got.Status.Jobs["01APP"].Status)
		assert.Empty(t, got.Status.Jobs["01APP"].Message, "the earlier failure should be gone")
	})

	t.Run("requires the dependencies-v2 feature flag", func(t *testing.T) {
		p, f := newWorkflowTestPorter(t, nil)
		p.TestConfig.SetExperimentalFlags(experimental.FeatureFlags(0))

		err := p.RunWorkflow(ctx, testPlan())

		require.ErrorContains(t, err, "dependencies-v2")
		require.Empty(t, f.ran, "no job should run when the feature is disabled")
	})

	t.Run("rejects an invalid plan before saving or running anything", func(t *testing.T) {
		p, f := newWorkflowTestPorter(t, nil)
		w := testPlan()
		w.Root = "missing"

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "root job missing")
		require.Empty(t, f.ran)
		_, err = p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.Error(t, err, "an invalid workflow must not be persisted")
	})

	t.Run("runs stages in order and jobs within a stage one at a time", func(t *testing.T) {
		w := workflowOf(
			[]storage.Job{workflowJob("01B", "db-b"), workflowJob("01C", "db-c")},
			[]storage.Job{workflowJob("01A", "app", "01B", "01C")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))

		require.NoError(t, p.RunWorkflow(ctx, w))

		var order []string
		for _, args := range f.ran {
			order = append(order, args.Installation.Name)
		}
		assert.Equal(t, []string{"db-b", "db-c", "app"}, order)
	})

	t.Run("stops at the first failed job", func(t *testing.T) {
		w := workflowOf(
			[]storage.Job{workflowJob("01B", "db-b"), workflowJob("01C", "db-c")},
			[]storage.Job{workflowJob("01A", "app", "01B", "01C")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		badRef, _, err := w.Stages[0].Jobs["01B"].Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		f.failRefs[badRef.String()] = errors.New("boom")

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "boom")
		require.Len(t, f.ran, 1, "no job after the failed one should run")
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusFailed, got.Status.Status)
		assert.Equal(t, cnab.StatusFailed, got.Status.Jobs["01B"].Status)
		assert.Contains(t, got.Status.Jobs["01B"].Message, "boom")
		assert.Equal(t, cnab.StatusPending, got.Status.Jobs["01C"].Status)
		assert.Equal(t, cnab.StatusPending, got.Status.Jobs["01A"].Status)
	})

	t.Run("records the failure when the run is canceled", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		f.onRun = func(args cnabprovider.ActionArguments) error {
			require.NoError(t, p.Installations.InsertResult(ctx, storage.Result{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				ID:            "01RESULT", Namespace: "dev", Installation: "mysql",
				RunID: args.Run.ID, Status: cnab.StatusFailed,
			}))
			cancel()
			return context.Canceled
		}

		err := p.RunWorkflow(runCtx, w)

		require.ErrorIs(t, err, context.Canceled)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusFailed, got.Status.Status, "a canceled workflow must not be left running")
		assert.Equal(t, cnab.StatusFailed, got.Status.Jobs["01MYSQL"].Status)
		assert.Equal(t, "01RESULT", got.Status.Jobs["01MYSQL"].ResultID, "the result should be recorded even when the run is canceled")
	})

	t.Run("gives a job the definitions of the bundles it requires", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Alias = "database"
		app := workflowJob("01APP", "app", "01DB")
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = v2TestBundle("app", map[string]v2.Dependency{"database": {Bundle: "example.com/db"}})
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
		assert.Empty(t, f.ran[0].Files, "a job without requirements needs no dependency files")
		def, ok := f.ran[1].Files[runtime.GetDependencyDefinitionPath("database")]
		require.True(t, ok, "the consumer's runtime reads its dependencies' definitions from these files: %v", f.ran[1].Files)
		assert.Contains(t, def, `"name":"db"`)
		assert.Len(t, f.ran, 2, "the dependency is only run once, by its own job")
	})

	t.Run("rejects a job that requires a bundle that no job provides, before running anything", func(t *testing.T) {
		app := workflowJob("01APP", "app")
		w := workflowOf([]storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = v2TestBundle("app", map[string]v2.Dependency{"database": {Bundle: "example.com/db"}})
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP requires database, which none of the jobs it depends on provide")
		require.Empty(t, f.ran)
	})

	t.Run("checks every job's requirements before running the first job", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = v2TestBundle("app", map[string]v2.Dependency{"cache": {Bundle: "example.com/cache"}})
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP requires cache")
		require.Empty(t, f.ran, "the db job must not run when the app job can never run")
	})

	t.Run("does not save sensitive literals in the workflow", func(t *testing.T) {
		t.Setenv("KUBECONFIG", "/home/dev/.kube/config")
		app := workflowJob("01APP", "app")
		app.Installation.Parameters.Parameters = secrets.StrategyList{
			{Name: "conn", Source: secrets.Source{Strategy: host.SourceValue, Hint: "hunter2"}},
			{Name: "color", Source: secrets.Source{Strategy: host.SourceValue, Hint: "blue"}},
		}
		app.Credentials = secrets.StrategyList{
			{Name: "token", Source: secrets.Source{Strategy: host.SourceValue, Hint: "abc123"}},
			{Name: "kubeconfig", Source: secrets.Source{Strategy: host.SourceEnv, Hint: "KUBECONFIG"}},
		}
		w := workflowOf([]storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		appBundle := markParamSensitive(bundleWithStringParam("app", "conn"), "conn")
		appBundle.Parameters["color"] = bundle.Parameter{Definition: "string", Destination: &bundle.Location{EnvironmentVariable: "COLOR"}}
		bundles[appRef.String()] = declareCredentials(appBundle, "token", "kubeconfig")
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		saved, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		job := saved.Stages[0].Jobs["01APP"]
		params := map[string]secrets.Source{}
		for _, param := range job.Installation.Parameters.Parameters {
			params[param.Name] = param.Source
		}
		assert.Equal(t, secrets.SourceSecret, params["conn"].Strategy, "a sensitive parameter should be saved as a reference")
		assert.NotContains(t, params["conn"].Hint, "hunter2")
		assert.Equal(t, secrets.Source{Strategy: host.SourceValue, Hint: "blue"}, params["color"], "other parameters are left alone")

		creds := map[string]secrets.Source{}
		for _, c := range job.Credentials {
			creds[c.Name] = c.Source
		}
		assert.Equal(t, secrets.SourceSecret, creds["token"].Strategy, "a literal credential should be saved as a reference")
		assert.NotContains(t, creds["token"].Hint, "abc123")
		assert.Equal(t, secrets.Source{Strategy: host.SourceEnv, Hint: "KUBECONFIG"}, creds["kubeconfig"], "references to a credential are left alone")

		// The values are kept in the secret store for the run to use
		got, err := p.Secrets.Resolve(ctx, secrets.SourceSecret, params["conn"].Hint)
		require.NoError(t, err)
		assert.Equal(t, "hunter2", got)
		got, err = p.Secrets.Resolve(ctx, secrets.SourceSecret, creds["token"].Hint)
		require.NoError(t, err)
		assert.Equal(t, "abc123", got)

		assert.Equal(t, "hunter2", w.Stages[0].Jobs["01APP"].Installation.Parameters.Parameters[0].Source.Hint, "the caller's workflow should not be changed")
		require.Len(t, f.ran, 1)
	})

	t.Run("skips a job that is already up-to-date", func(t *testing.T) {
		skipped := workflowJob("01B", "db")
		skipped.Action = storage.JobActionSkip
		w := workflowOf(
			[]storage.Job{skipped},
			[]storage.Job{workflowJob("01A", "app", "01B")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		addInstallation(t, p, "db", true)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
		assert.Equal(t, "app", f.ran[0].Installation.Name)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusSucceeded, got.Status.Jobs["01B"].Status)
		assert.Contains(t, got.Status.Jobs["01B"].Message, "skipped")
		assert.Empty(t, got.Status.Jobs["01B"].RunID)
	})

	t.Run("rejects wiring to an output that the producer's bundle does not declare, before running anything", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.nope"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = bundleWithStringOutput("db", "connstr")
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP parameter conn is wired to output nope, which job 01DB does not produce")
		require.Empty(t, f.ran, "no job should run when a wired output can't be produced")
		_, err = p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.Error(t, err, "the workflow must not be saved")
	})

	t.Run("rejects wiring to an output that does not apply to the producer's action", func(t *testing.T) {
		db := workflowJob("01DB", "db") // install
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.connstr"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		dbBundle := bundleWithStringOutput("db", "connstr")
		out := dbBundle.Outputs["connstr"]
		out.ApplyTo = []string{cnab.ActionUpgrade}
		dbBundle.Outputs["connstr"] = out
		bundles[dbRef.String()] = dbBundle
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP parameter conn is wired to output connstr, which job 01DB does not produce")
		require.Empty(t, f.ran)
	})

	t.Run("rejects wiring a sensitive output to a parameter that is not sensitive", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.connstr"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = markOutputSensitive(bundleWithStringOutput("db", "connstr"), "connstr")
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP parameter conn is not sensitive, but is wired to sensitive output connstr of job 01DB")
		require.Empty(t, f.ran, "the sensitive value must not be copied into a parameter that isn't protected")
	})

	t.Run("allows wiring a sensitive output to a sensitive parameter", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.connstr"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = markParamSensitive(bundleWithStringParam("app", "conn"), "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = markOutputSensitive(bundleWithStringOutput("db", "connstr"), "connstr")
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			require.NoError(t, p.Secrets.Create(ctx, secrets.SourceSecret, "db-connstr-key", "postgres://db:5432"))
			return p.Installations.InsertOutput(ctx, storage.Output{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				Name:          "connstr", Namespace: "dev", Installation: "db",
				RunID: args.Run.ID, ResultID: "01RESULT", Key: "db-connstr-key",
			})
		}

		require.NoError(t, p.RunWorkflow(ctx, w))
		require.Len(t, f.ran, 2)
	})

	t.Run("rejects wiring to an output that could not be persisted", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.connstr"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = bundleWithStringOutput("db", "connstr")
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			return p.Installations.InsertOutput(ctx, storage.Output{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				Name:          "connstr", Namespace: "dev", Installation: "db",
				RunID: args.Run.ID, ResultID: "01RESULT", PersistError: "secret store is down",
			})
		}

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "secret store is down")
		require.Len(t, f.ran, 1, "the consumer must not run with an empty value")
	})

	t.Run("rejects wiring to an unavailable output of a skipped job before running anything", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Action = storage.JobActionSkip
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{{
			Name:   "token",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.token"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, app, declareCredentials(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		require.NoError(t, p.Installations.InsertOutput(ctx, storage.Output{
			SchemaVersion: storage.DefaultInstallationSchemaVersion,
			Name:          "token", Namespace: "dev", Installation: "db",
			RunID: "01OLDRUN", ResultID: "01OLDRESULT", PersistError: "secret store was down",
		}))

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP credential token: output token of dev/db could not be persisted: secret store was down")
		require.Empty(t, f.ran)
	})

	t.Run("rejects wiring to the output of a skipped job that has none", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Action = storage.JobActionSkip
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{{
			Name:   "token",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.token"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, app, declareCredentials(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP credential token is wired to output token, which job 01DB does not produce")
		require.Empty(t, f.ran)
	})

	t.Run("resolves a parameter wired to an earlier job's output", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "conn",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.connstr"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "conn")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = bundleWithStringOutput("db", "connstr")
		p, f := newWorkflowTestPorter(t, bundles)
		// the db bundle produces an output when it runs
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			return p.Installations.InsertOutput(ctx, storage.Output{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				Name:          "connstr", Namespace: "dev", Installation: "db",
				RunID: args.Run.ID, ResultID: "01RESULT", Value: []byte("postgres://db:5432"),
			})
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
		params := f.ran[1].Run.Parameters.Parameters
		require.Len(t, params, 1)
		assert.Equal(t, "conn", params[0].Name)
		assert.Equal(t, secrets.Source{Strategy: "value", Hint: "postgres://db:5432"}, params[0].Source)
	})

	t.Run("resolves a credential wired to an earlier job's output", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{{
			Name:   "token",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.token"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = bundleWithStringOutput("db", "token")
		setJobBundle(t, bundles, app, declareCredentials(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			require.NoError(t, p.Secrets.Create(ctx, secrets.SourceSecret, "db-token-key", "abc123"))
			return p.Installations.InsertOutput(ctx, storage.Output{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				Name:          "token", Namespace: "dev", Installation: "db",
				RunID: args.Run.ID, ResultID: "01RESULT", Key: "db-token-key",
			})
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
		creds := f.ran[1].Run.Credentials.Credentials
		require.Len(t, creds, 1)
		assert.Equal(t, "token", creds[0].Name)
		assert.Equal(t, secrets.Source{Strategy: secrets.SourceSecret, Hint: "db-token-key"}, creds[0].Source,
			"a sensitive output should be referenced from the secret store, not copied")
	})

	t.Run("can run a workflow that was already saved", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, _ := newWorkflowTestPorter(t, bundlesFor(t, w))
		require.NoError(t, p.RunWorkflow(ctx, w))

		require.NoError(t, p.RunWorkflow(ctx, w), "running a finished workflow again should do nothing")
	})

	t.Run("keeps the results of earlier attempts of a job that is run again", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		// attempt makes the next run of the job record a result
		attempt := func(resultID string, runErr error) {
			f.onRun = func(args cnabprovider.ActionArguments) error {
				require.NoError(t, p.Installations.InsertResult(ctx, storage.Result{
					SchemaVersion: storage.DefaultInstallationSchemaVersion,
					ID:            resultID, Namespace: "dev", Installation: "mysql",
					RunID: args.Run.ID,
				}))
				return runErr
			}
		}
		attempt("01RESULT1", errors.New("boom"))
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		attempt("01RESULT2", nil)

		require.NoError(t, p.RunWorkflow(ctx, w))

		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		job := got.Status.Jobs["01MYSQL"]
		assert.Equal(t, []string{"01RESULT1", "01RESULT2"}, job.ResultIDs)
		assert.Equal(t, "01RESULT2", job.ResultID)
		assert.Equal(t, f.ran[1].Run.ID, job.RunID)
	})

	t.Run("does not repeat a job that succeeded before its status could be saved", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		f.onRun = func(args cnabprovider.ActionArguments) error {
			recordSuccess(t, p, args)
			return p.Installations.InsertResult(ctx, storage.Result{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				ID:            "01RESULT", Namespace: "dev", Installation: "mysql",
				RunID: args.Run.ID, Status: cnab.StatusSucceeded,
			})
		}
		require.NoError(t, p.RunWorkflow(ctx, w))
		runID := f.ran[0].Run.ID
		// Leave the status as it is saved when the job starts, which is what
		// remains if porter stops while the bundle is running
		saved, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		saved.Status.Jobs["01MYSQL"] = storage.JobStatus{Status: cnab.StatusRunning, RunID: runID}
		require.NoError(t, p.Workflows.UpdateWorkflow(ctx, saved))
		f.ran = nil

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Empty(t, f.ran)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatus{Status: cnab.StatusSucceeded, RunID: runID, ResultID: "01RESULT", ResultIDs: []string{"01RESULT"}}, got.Status.Jobs["01MYSQL"])
	})

	t.Run("rejects a rerun that changes a job that succeeded", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		w := workflowOf([]storage.Job{db}, []storage.Job{workflowJob("01APP", "app", "01DB")})
		bundles := bundlesFor(t, w)
		p, f := newWorkflowTestPorter(t, bundles)
		f.failRefs["example.com/app:v1.0.0"] = errors.New("boom")
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		f.ran = nil
		db.Installation.Bundle.Version = "v2.0.0"
		w.Stages[0].Jobs["01DB"] = db

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01DB already succeeded and has since changed")
		require.Empty(t, f.ran)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, "v1.0.0", got.Stages[0].Jobs["01DB"].Installation.Bundle.Version, "the saved workflow should not change")
	})

	// failedAfterSecrets runs a workflow where db succeeds, with a sensitive
	// parameter and a credential written out, and app then fails.
	failedAfterSecrets := func(t *testing.T) (storage.Workflow, *TestPorter, *fakeCNAB) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("password", "hunter2")}
		db.Credentials = secrets.StrategyList{valueOf("token", "abc123")}
		w := workflowOf([]storage.Job{db}, []storage.Job{workflowJob("01APP", "app", "01DB")})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, declareCredentials(markParamSensitive(bundleWithStringParam("db", "password"), "password"), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.failRefs["example.com/app:v1.0.0"] = errors.New("boom")
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		f.ran, f.failRefs = nil, nil
		return w, p, f
	}

	t.Run("reruns when the secrets of a job that succeeded are unchanged", func(t *testing.T) {
		w, p, f := failedAfterSecrets(t)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		saved := got.Stages[0].Jobs["01DB"]
		assert.Equal(t, secrets.SourceSecret, saved.Installation.Parameters.Parameters[0].Source.Strategy, "the sensitive parameter should stay in the secret store")
		assert.Equal(t, secrets.SourceSecret, saved.Credentials[0].Source.Strategy, "the credential should stay in the secret store")
	})

	for name, change := range map[string]func(*storage.Job){
		"sensitive parameter": func(j *storage.Job) {
			j.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("password", "changed")}
		},
		"credential": func(j *storage.Job) { j.Credentials = secrets.StrategyList{valueOf("token", "changed")} },
	} {
		t.Run("rejects a rerun that changes the "+name+" of a job that succeeded", func(t *testing.T) {
			w, p, f := failedAfterSecrets(t)
			db := w.Stages[0].Jobs["01DB"]
			change(&db)
			w.Stages[0].Jobs["01DB"] = db

			err := p.RunWorkflow(ctx, w)

			require.ErrorContains(t, err, "job 01DB already succeeded and has since changed")
			require.Empty(t, f.ran)
		})
	}

	t.Run("reruns when the bundle of a job that succeeded is gone", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		w := workflowOf([]storage.Job{db}, []storage.Job{workflowJob("01APP", "app", "01DB")})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringParam("db", "color"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.failRefs["example.com/app:v1.0.0"] = errors.New("boom")
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		f.ran, f.failRefs = nil, nil
		// The bundle is gone from both the cache and the registry
		p.TestCache.FindBundleMock = func(cnab.OCIReference) (cache.CachedBundle, bool, error) {
			return cache.CachedBundle{}, false, nil
		}
		delete(bundles, "example.com/db:v1.0.0")

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
	})

	// failedAfterDB runs a workflow where db, which depends on two other jobs,
	// succeeds and app then fails.
	failedAfterDB := func(t *testing.T) (storage.Workflow, *TestPorter, *fakeCNAB) {
		w := workflowOf(
			[]storage.Job{workflowJob("01CACHE", "cache"), workflowJob("01OTHER", "other")},
			[]storage.Job{workflowJob("01DB", "db", "01CACHE", "01OTHER")},
			[]storage.Job{workflowJob("01APP", "app", "01DB")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		f.failRefs["example.com/app:v1.0.0"] = errors.New("boom")
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		f.ran, f.failRefs = nil, nil
		return w, p, f
	}

	for name, change := range map[string]func(*storage.Job){
		"labels":        func(j *storage.Job) { j.Installation.Labels = map[string]string{"team": "new"} },
		"dependencies":  func(j *storage.Job) { j.DependsOn = []string{"01CACHE"} },
		"alias":         func(j *storage.Job) { j.Alias = "database" },
		"sharing group": func(j *storage.Job) { j.SharingGroup = "shared" },
	} {
		t.Run("rejects a rerun that changes the "+name+" of a job that succeeded", func(t *testing.T) {
			w, p, f := failedAfterDB(t)
			db := w.Stages[1].Jobs["01DB"]
			change(&db)
			w.Stages[1].Jobs["01DB"] = db

			err := p.RunWorkflow(ctx, w)

			require.ErrorContains(t, err, "job 01DB already succeeded and has since changed")
			require.Empty(t, f.ran)
		})
	}

	t.Run("reruns when the dependencies of a job that succeeded are reordered", func(t *testing.T) {
		w, p, f := failedAfterDB(t)
		db := w.Stages[1].Jobs["01DB"]
		db.DependsOn = []string{"01OTHER", "01CACHE"}
		w.Stages[1].Jobs["01DB"] = db

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
	})

	t.Run("records the result of each job's run", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		f.onRun = func(args cnabprovider.ActionArguments) error {
			return p.Installations.InsertResult(ctx, storage.Result{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				ID:            "01RESULT", Namespace: "dev", Installation: "mysql",
				RunID: args.Run.ID, Status: cnab.StatusSucceeded,
			})
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, "01RESULT", got.Status.Jobs["01MYSQL"].ResultID)
		assert.Equal(t, []string{"01RESULT"}, got.Status.Jobs["01MYSQL"].ResultIDs)
	})

	t.Run("resolves a parameter wired to another job's parameter", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name: "region", Source: secrets.Source{Strategy: "value", Hint: "eu-west-1"},
		}}
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "region",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.parameters.region"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[appRef.String()] = bundleWithStringParam("app", "region")
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		bundles[dbRef.String()] = bundleWithStringParam("db", "region")
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
		params := f.ran[1].Run.Parameters.Parameters
		require.Len(t, params, 1)
		assert.Equal(t, secrets.Source{Strategy: "value", Hint: "eu-west-1"}, params[0].Source)
	})

	t.Run("runs a single job and saves its status", func(t *testing.T) {
		w := workflowOf([]storage.Job{workflowJob("01MYSQL", "mysql")})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
		assert.Equal(t, "mysql", f.ran[0].Installation.Name)
		assert.Equal(t, cnab.ActionInstall, f.ran[0].Run.Action)

		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusSucceeded, got.Status.Status)
		job := got.Status.Jobs["01MYSQL"]
		assert.Equal(t, cnab.StatusSucceeded, job.Status)
		assert.Equal(t, f.ran[0].Run.ID, job.RunID)
	})
}
