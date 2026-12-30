package porter

import (
	"context"
	"errors"
	"testing"
	"time"

	"get.porter.sh/porter/pkg/cache"
	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	cnabprovider "get.porter.sh/porter/pkg/cnab/provider"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/cnabio/cnab-go/secrets/host"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setJobBundle replaces the bundle that a job runs.
func setJobBundle(t *testing.T, bundles map[string]cnab.ExtendedBundle, job storage.Job, bun cnab.ExtendedBundle) {
	ref, ok, err := job.Installation.Bundle.GetBundleReference()
	require.NoError(t, err)
	require.True(t, ok)
	bundles[ref.String()] = bun
}

// requireRejected checks that a workflow was refused before anything was run
// or saved.
func requireRejected(t *testing.T, p *TestPorter, f *fakeCNAB, w storage.Workflow, err error, msg string) {
	require.ErrorContains(t, err, msg)
	require.Empty(t, f.ran, "no job should run when the workflow is rejected")
	_, err = p.Workflows.GetWorkflow(context.Background(), w.Namespace, w.ID)
	require.Error(t, err, "a rejected workflow must not be saved")
}

// requireParam makes a parameter of the bundle required.
func requireParam(b cnab.ExtendedBundle, name string) cnab.ExtendedBundle {
	param := b.Parameters[name]
	param.Required = true
	b.Parameters[name] = param
	return b
}

// requireCredential adds a required credential to the bundle.
func requireCredential(b cnab.ExtendedBundle, name string) cnab.ExtendedBundle {
	b = declareCredentials(b, name)
	cred := b.Credentials[name]
	cred.Required = true
	b.Credentials[name] = cred
	return b
}

// initStorage has Porter set up its empty database, as it does on first use,
// so that a test can add documents before the workflow is run.
func initStorage(p *TestPorter) {
	_, _ = p.Workflows.GetWorkflow(context.Background(), "dev", "none")
}

// addInstallation saves an installation, installed or only defined, before the
// workflow is run.
func addInstallation(t *testing.T, p *TestPorter, name string, installed bool, params ...secrets.SourceMap) {
	initStorage(p)
	i := storage.NewInstallation("dev", name)
	i.Parameters.Parameters = params
	if installed {
		now := time.Now()
		i.Status.Installed = &now
	}
	require.NoError(t, p.Installations.InsertInstallation(context.Background(), i))
}

// sourceParam gives a parameter of the bundle a parameter source.
func sourceParam(b cnab.ExtendedBundle, name string, sourceType string, source cnab.ParameterSourceDefinition) cnab.ExtendedBundle {
	b.Custom = map[string]any{cnab.ParameterSourcesExtensionKey: cnab.ParameterSources{
		name: {Priority: []string{sourceType}, Sources: cnab.ParameterSourceMap{sourceType: source}},
	}}
	return b
}

// savedOutput is an output that an earlier run saved for an installation.
func savedOutput(installation string, name string, o storage.Output) storage.Output {
	o.SchemaVersion = storage.DefaultInstallationSchemaVersion
	o.Name, o.Namespace, o.Installation = name, "dev", installation
	o.RunID, o.ResultID = "01OLDRUN", "01OLDRESULT"
	return o
}

// valueOf is a parameter or credential with its value written out.
func valueOf(name string, value string) secrets.SourceMap {
	return secrets.SourceMap{Name: name, Source: secrets.Source{Strategy: host.SourceValue, Hint: value}}
}

// wiredToOutput is a parameter or credential wired to another job's output.
func wiredToOutput(name string, jobID string, output string) secrets.SourceMap {
	return secrets.SourceMap{Name: name, Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs." + jobID + ".outputs." + output}}
}

// secretRef is a parameter or credential read from the secret store.
func secretRef(name string, key string) secrets.SourceMap {
	return secrets.SourceMap{Name: name, Source: secrets.Source{Strategy: secrets.SourceSecret, Hint: key}}
}

// dbAndApp is a workflow that installs db and then app, with trivial bundles
// that each test replaces as needed.
func dbAndApp(t *testing.T, app storage.Job) (storage.Workflow, map[string]cnab.ExtendedBundle) {
	w := workflowOf([]storage.Job{workflowJob("01DB", "db")}, []storage.Job{app})
	return w, bundlesFor(t, w)
}

func TestPorter_RunWorkflow_Vetting(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects an invalid supplied value even for another action", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("port", "abc")}
		w, bundles := dbAndApp(t, app)
		bun := bundleWithStringParam("app", "port")
		bun.Definitions["string"].Type = "integer"
		param := bun.Parameters["port"]
		param.ApplyTo = []string{cnab.ActionUpgrade}
		bun.Parameters["port"] = param
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter port")
	})

	t.Run("defers a wired directory that overrides a missing set path", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("data", "01DB", "data")}
		w, bundles := dbAndApp(t, app)
		bun := bundleWithStringParam("app", "data")
		bun.RequiredExtensions = []string{cnab.FileParameterExtensionKey, cnab.DirectoryParameterExtensionKey}
		bun.Custom = map[string]any{cnab.DirectoryParameterExtensionKey: cnab.DirectoryParameters{Parameters: []string{"data"}}}
		bun.Definitions["string"].ContentEncoding = "base64"
		p, _ := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		path := secrets.SourceMap{Name: "data", Source: secrets.Source{Strategy: host.SourcePath, Hint: "/missing"}}
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", path)))

		require.NoError(t, p.checkJobParameters(ctx, w, app, bun))
	})

	t.Run("rejects a parameter set value that cannot be converted before running any job", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		w, bundles := dbAndApp(t, app)
		bun := bundleWithStringParam("app", "port")
		bun.Definitions["string"].Type = "integer"
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", valueOf("port", "abc"))))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter port")
		assert.NotContains(t, err.Error(), "abc")
	})

	t.Run("checks a job value against its schema", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		w, bundles := dbAndApp(t, app)
		bun := bundleWithStringParam("app", "color")
		bun.Definitions["string"].Enum = []interface{}{"blue"}
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter color")
		assert.NotContains(t, err.Error(), "red")
	})

	t.Run("rejects a bundle that requires an unsupported extension", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		bun := v1TestBundle("app", nil)
		bun.RequiredExtensions = []string{"example.com/teleport"}
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP: unsupported required extension: example.com/teleport")
	})
	t.Run("rejects wiring to a parameter that the bundle does not declare", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "conn")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, w.Stages[0].Jobs["01DB"], bundleWithStringOutput("db", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP passes parameter conn, which its bundle does not declare")
	})

	t.Run("accepts an installation parameter that the bundle no longer declares", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("removed", "old")}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)
		addInstallation(t, p, "app", false, valueOf("removed", "old"))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
		assert.Empty(t, f.ran[1].Run.Parameters.Parameters, "the run drops the parameter")
	})

	t.Run("rejects a credential that the bundle does not declare", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{valueOf("token", "abc123")}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP passes credential token, which its bundle does not declare")
	})
	t.Run("rejects a required parameter that nothing supplies", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, requireParam(bundleWithStringParam("app", "conn"), "conn"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP requires parameter conn, which is not supplied")
	})

	t.Run("rejects a required credential that nothing supplies", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, requireCredential(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP requires credential token, which is not supplied")
	})

	t.Run("accepts required values supplied by parameter and credential sets", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		app.Installation.CredentialSets = []string{"app-creds"}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, requireCredential(requireParam(bundleWithStringParam("app", "conn"), "conn"), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", valueOf("conn", "localhost"))))
		// A set in the global namespace can be used from any namespace
		require.NoError(t, p.Credentials.InsertCredentialSet(ctx, storage.NewCredentialSet("", "app-creds", valueOf("token", "abc123"))))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("does not require values that do not apply to the job's action", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB") // install
		w, bundles := dbAndApp(t, app)
		bun := requireCredential(requireParam(bundleWithStringParam("app", "conn"), "conn"), "token")
		param := bun.Parameters["conn"]
		param.ApplyTo = []string{cnab.ActionUpgrade}
		bun.Parameters["conn"] = param
		cred := bun.Credentials["token"]
		cred.ApplyTo = []string{cnab.ActionUpgrade}
		bun.Credentials["token"] = cred
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	t.Run("rejects a parameter set that does not exist", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"nope"}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter sets nope")
	})

	t.Run("rejects a credential set that does not exist", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.CredentialSets = []string{"nope"}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "could not find credential set named nope")
	})

	t.Run("rejects a parameter set with a value that cannot be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", secretRef("conn", "missing-conn"))))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter sets")
		require.ErrorContains(t, err, "missing-conn")
	})

	t.Run("rejects a credential set with a value that cannot be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.CredentialSets = []string{"app-creds"}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, declareCredentials(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Credentials.InsertCredentialSet(ctx, storage.NewCredentialSet("dev", "app-creds", secretRef("token", "missing-token"))))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP credential sets")
		require.ErrorContains(t, err, "missing-token")
	})

	t.Run("ignores set values that the run would not use", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		app.Installation.CredentialSets = []string{"app-creds"}
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("conn", "localhost")}
		app.Credentials = secrets.StrategyList{valueOf("token", "abc123")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, declareCredentials(bundleWithStringParam("app", "conn"), "token"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", secretRef("conn", "overridden"))))
		require.NoError(t, p.Credentials.InsertCredentialSet(ctx, storage.NewCredentialSet("dev", "app-creds",
			secretRef("token", "overridden"), secretRef("other", "undeclared"))))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	// dbCacheApp installs db, then cache, then app.
	dbCacheApp := func(app storage.Job) (storage.Workflow, map[string]cnab.ExtendedBundle) {
		w := workflowOf(
			[]storage.Job{workflowJob("01DB", "db")},
			[]storage.Job{workflowJob("01CACHE", "cache", "01DB")},
			[]storage.Job{app})
		return w, bundlesFor(t, w)
	}

	// requireStoppedBeforeCache checks that only the db job ran, and that the
	// workflow failed at the next job.
	requireStoppedBeforeCache := func(t *testing.T, p *TestPorter, f *fakeCNAB, w storage.Workflow, err error, msg string) {
		require.ErrorContains(t, err, msg)
		require.Len(t, f.ran, 1, "no bundle should run once a later job can't be run")
		got, err := p.Workflows.GetWorkflow(ctx, w.Namespace, w.ID)
		require.NoError(t, err)
		assert.Equal(t, cnab.StatusFailed, got.Status.Status)
		assert.Equal(t, cnab.StatusFailed, got.Status.Jobs["01CACHE"].Status)
		assert.Contains(t, got.Status.Jobs["01CACHE"].Message, msg)
		assert.Equal(t, cnab.StatusPending, got.Status.Jobs["01APP"].Status)
	}

	t.Run("stops when a later job's set can no longer be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01CACHE")
		app.Installation.ParameterSets = []string{"app-params"}
		w, bundles := dbCacheApp(app)
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", valueOf("conn", "localhost"))))
		f.onRun = func(cnabprovider.ActionArguments) error {
			return p.Parameters.RemoveParameterSet(ctx, "dev", "app-params")
		}

		err := p.RunWorkflow(ctx, w)

		requireStoppedBeforeCache(t, p, f, w, err, "job 01APP parameter sets app-params")
	})

	t.Run("stops when a later job's bundle can no longer be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01CACHE")
		w, bundles := dbCacheApp(app)
		p, f := newWorkflowTestPorter(t, bundles)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		f.onRun = func(cnabprovider.ActionArguments) error {
			// The bundle is gone from both the cache and the registry
			p.TestCache.FindBundleMock = func(cnab.OCIReference) (cache.CachedBundle, bool, error) {
				return cache.CachedBundle{}, false, nil
			}
			delete(bundles, appRef.String())
			return nil
		}

		err = p.RunWorkflow(ctx, w)

		requireStoppedBeforeCache(t, p, f, w, err, "job 01APP: could not resolve bundle "+appRef.String())
		require.ErrorContains(t, err, "no mock bundle registered")
	})

	t.Run("does not recheck the sets of jobs that have already run", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.ParameterSets = []string{"db-params"}
		w := workflowOf([]storage.Job{db}, []storage.Job{workflowJob("01APP", "app", "01DB")})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringParam("db", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "db-params", valueOf("conn", "localhost"))))
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			return p.Parameters.RemoveParameterSet(ctx, "dev", "db-params")
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	t.Run("reports every problem with the plan at once", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.CredentialSets = []string{"nope"}
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("color", "01DB", "nope")}
		app.Credentials = secrets.StrategyList{{
			Name:   "kubeconfig",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.outputs.nope"},
		}}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, app, requireParam(bundleWithStringParam("app", "conn"), "conn"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "could not find credential set named nope")
		require.ErrorContains(t, err, "job 01APP passes parameter color, which its bundle does not declare")
		require.ErrorContains(t, err, "job 01APP passes credential kubeconfig, which its bundle does not declare")
		require.ErrorContains(t, err, "job 01APP requires parameter conn, which is not supplied")
		require.ErrorContains(t, err, "job 01APP credential kubeconfig is wired to output nope, which job 01DB does not produce")
	})
	t.Run("rejects a parameter set with a parameter that the bundle does not declare", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		// The run drops this stale override, so it doesn't hide the set's value
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)
		addInstallation(t, p, "app", false, valueOf("color", "red"))
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", valueOf("color", "blue"))))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter sets app-params: the bundle does not declare parameter color")
	})

	t.Run("accepts a parameter set with a value for a dependency of the bundle", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"app-params"}
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Parameters.InsertParameterSet(ctx, storage.NewParameterSet("dev", "app-params", valueOf("mysql#color", "blue"))))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	dockerBundle := func() cnab.ExtendedBundle {
		bun := v1TestBundle("app", nil)
		bun.RequiredExtensions = []string{cnab.DockerExtensionKey}
		bun.Custom[cnab.DockerExtensionKey] = cnab.Docker{}
		return bun
	}

	t.Run("rejects a bundle that needs docker when host access is not allowed", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, dockerBundle())
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP requires access to the docker host, but allow-docker-host-access is not enabled")
	})

	t.Run("accepts a bundle that needs docker when host access is allowed", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, dockerBundle())
		p, f := newWorkflowTestPorter(t, bundles)
		p.TestConfig.Data.AllowDockerHostAccess = true

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	// oneJob is a workflow with a single job, with the action.
	oneJob := func(t *testing.T, action string) (storage.Workflow, *TestPorter, *fakeCNAB) {
		job := workflowJob("01APP", "app")
		job.Action = action
		w := workflowOf([]storage.Job{job})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		return w, p, f
	}

	t.Run("rejects installing an installation that is already installed", func(t *testing.T) {
		w, p, f := oneJob(t, cnab.ActionInstall)
		addInstallation(t, p, "app", true)

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP cannot install dev/app, which is already installed")
		require.Empty(t, f.ran)
	})

	t.Run("rejects upgrading an installation that was never installed", func(t *testing.T) {
		w, p, f := oneJob(t, cnab.ActionUpgrade)
		addInstallation(t, p, "app", false)

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP cannot upgrade dev/app, which is not installed")
		require.Empty(t, f.ran)
	})

	t.Run("rejects uninstalling an installation that does not exist", func(t *testing.T) {
		w, p, f := oneJob(t, cnab.ActionUninstall)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP cannot uninstall dev/app, which does not exist")
	})

	t.Run("rejects skipping an installation that is not installed", func(t *testing.T) {
		w, p, f := oneJob(t, storage.JobActionSkip)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP cannot skip dev/app, which is not installed")
	})

	for _, action := range []string{cnab.ActionUpgrade, cnab.ActionUninstall} {
		t.Run("accepts "+action+" of an installed installation", func(t *testing.T) {
			w, p, f := oneJob(t, action)
			addInstallation(t, p, "app", true)

			require.NoError(t, p.RunWorkflow(ctx, w))

			require.Len(t, f.ran, 1)
		})
	}

	// twoJobs runs two actions in turn on the same installation.
	twoJobs := func(t *testing.T, first string, second string) (storage.Workflow, *TestPorter, *fakeCNAB) {
		a := workflowJob("01A", "app")
		a.Action = first
		b := workflowJob("01B", "app", "01A")
		b.Action = second
		w := workflowOf([]storage.Job{a}, []storage.Job{b})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		return w, p, f
	}

	t.Run("accepts upgrading what an earlier job installs", func(t *testing.T) {
		w, p, f := twoJobs(t, cnab.ActionInstall, cnab.ActionUpgrade)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("rejects installing what an earlier job installs", func(t *testing.T) {
		w, p, f := twoJobs(t, cnab.ActionInstall, cnab.ActionInstall)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01B cannot install dev/app, which is already installed")
	})
	// sourcedApp requires a parameter that comes from the connstr output of its
	// db dependency, found on the installation named app-db.
	sourcedApp := func() cnab.ExtendedBundle {
		bun := requireParam(bundleWithStringParam("app", "conn"), "conn")
		return sourceParam(bun, "conn", cnab.ParameterSourceTypeDependencyOutput,
			cnab.DependencyOutputParameterSource{Dependency: "db", OutputName: "connstr"})
	}

	t.Run("rejects a required parameter whose source will have no value", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, sourcedApp())
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP requires parameter conn, which is not supplied")
	})

	t.Run("accepts a required parameter whose source already has a value", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, sourcedApp())
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Installations.InsertOutput(ctx, storage.Output{
			SchemaVersion: storage.DefaultInstallationSchemaVersion,
			Name:          "connstr", Namespace: "dev", Installation: "app-db",
			RunID: "01OLDRUN", ResultID: "01OLDRESULT", Value: []byte("postgres://db:5432"),
		}))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("accepts a required parameter whose source an earlier job produces", func(t *testing.T) {
		db := workflowJob("01DB", "app-db")
		app := workflowJob("01APP", "app", "01DB")
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "connstr"))
		setJobBundle(t, bundles, app, sourcedApp())
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "app-db" {
				return nil
			}
			return p.Installations.InsertOutput(ctx, storage.Output{
				SchemaVersion: storage.DefaultInstallationSchemaVersion,
				Name:          "connstr", Namespace: "dev", Installation: "app-db",
				RunID: args.Run.ID, ResultID: "01RESULT", Value: []byte("postgres://db:5432"),
			})
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
	t.Run("rejects a job's own parameter reference that cannot be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{secretRef("conn", "missing-conn")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameters")
		require.ErrorContains(t, err, "missing-conn")
	})

	t.Run("rejects a job's own credential reference that cannot be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{secretRef("token", "missing-token")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, declareCredentials(v1TestBundle("app", nil), "token"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP credentials")
		require.ErrorContains(t, err, "missing-token")
	})
	t.Run("rejects a parameter that neither the bundle nor the installation has", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("conm", "localhost")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP passes parameter conm, which its bundle does not declare")
	})

	t.Run("stops when a skipped dependency's bundle can no longer be resolved", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Action = storage.JobActionSkip
		db.Alias = "database"
		app := workflowJob("01APP", "app", "01DB", "01SECOND")
		w := workflowOf(
			[]storage.Job{db},
			[]storage.Job{workflowJob("01FIRST", "first")},
			[]storage.Job{workflowJob("01SECOND", "second", "01FIRST")},
			[]storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, app, v2TestBundle("app", map[string]v2.Dependency{"database": {Bundle: "example.com/db"}}))
		p, f := newWorkflowTestPorter(t, bundles)
		addInstallation(t, p, "db", true)
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		f.onRun = func(cnabprovider.ActionArguments) error {
			// The bundle is gone from both the cache and the registry
			p.TestCache.FindBundleMock = func(cnab.OCIReference) (cache.CachedBundle, bool, error) {
				return cache.CachedBundle{}, false, nil
			}
			delete(bundles, dbRef.String())
			return nil
		}

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01DB: could not resolve bundle "+dbRef.String())
		require.Len(t, f.ran, 1, "no bundle should run once a later job can't be run")
	})

	// appWiredToSkippedDB is an app wired to a value of a db job that is skipped.
	appWiredToSkippedDB := func(t *testing.T, db storage.Job, app storage.Job, appBundle cnab.ExtendedBundle) (storage.Workflow, *TestPorter, *fakeCNAB) {
		db.Action = storage.JobActionSkip
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, app, appBundle)
		p, f := newWorkflowTestPorter(t, bundles)
		addInstallation(t, p, "db", true)
		return w, p, f
	}

	t.Run("rejects wiring to a parameter whose value cannot be resolved", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{secretRef("region", "missing-region")}
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "region",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.parameters.region"},
		}}
		w, p, f := appWiredToSkippedDB(t, db, app, bundleWithStringParam("app", "region"))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameters")
		require.ErrorContains(t, err, "missing-region")
	})

	t.Run("rejects wiring to a credential whose value cannot be resolved", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Credentials = secrets.StrategyList{secretRef("token", "missing-token")}
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{{
			Name:   "token",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.credentials.token"},
		}}
		w, p, f := appWiredToSkippedDB(t, db, app, declareCredentials(v1TestBundle("app", nil), "token"))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP credentials")
		require.ErrorContains(t, err, "missing-token")
	})

	t.Run("reports missing values along with sets and references that fail", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.ParameterSets = []string{"nope-params", "nope-params-too"}
		app.Installation.CredentialSets = []string{"nope-creds", "nope-creds-too"}
		app.Installation.Parameters.Parameters = secrets.StrategyList{secretRef("color", "missing-color")}
		app.Credentials = secrets.StrategyList{secretRef("cert", "missing-cert")}
		w, bundles := dbAndApp(t, app)
		bun := requireCredential(requireParam(bundleWithStringParam("app", "conn"), "conn"), "token")
		bun.Parameters["color"] = bundle.Parameter{Definition: "string", Destination: &bundle.Location{EnvironmentVariable: "COLOR"}}
		bun.Credentials["cert"] = bundle.Credential{Location: bundle.Location{EnvironmentVariable: "CERT"}}
		setJobBundle(t, bundles, app, bun)
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter sets nope-params:")
		for _, problem := range []string{
			"job 01APP parameter sets nope-params-too:",
			"could not find credential set named nope-creds ",
			"could not find credential set named nope-creds-too ",
			"missing-color",
			"missing-cert",
			"job 01APP requires parameter conn, which is not supplied",
			"job 01APP requires credential token, which is not supplied",
		} {
			require.ErrorContains(t, err, problem)
		}
	})

	t.Run("checks the wiring of a job whose bundle cannot be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Credentials = secrets.StrategyList{wiredToOutput("token", "01DB", "nope")}
		w, bundles := dbAndApp(t, app)
		appRef, _, err := app.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		delete(bundles, appRef.String())
		p, f := newWorkflowTestPorter(t, bundles)

		err = p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP: could not resolve bundle")
		require.ErrorContains(t, err, "job 01APP credential token is wired to output nope, which job 01DB does not produce")
	})
	t.Run("rejects docker host access with a driver other than docker", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		p, f := newWorkflowTestPorter(t, bundles)
		p.Data.AllowDockerHostAccess = true
		p.Data.RuntimeDriver = "kubernetes"

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "allow-docker-host-access is enabled, but the runtime driver is kubernetes")
	})

	// template is a value that the plan builds from references mixed with text.
	template := func(name string, hint string) secrets.SourceMap {
		return secrets.SourceMap{Name: name, Source: secrets.Source{Strategy: wiringTemplateStrategy, Hint: hint}}
	}

	t.Run("rejects a value that combines references with other text", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{template("conn", "host=${workflow.jobs.01DB.outputs.host}")}
		app.Credentials = secrets.StrategyList{template("token", "user:${workflow.jobs.01DB.outputs.host}")}
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, declareCredentials(bundleWithStringParam("app", "conn"), "token"))
		p, f := newWorkflowTestPorter(t, bundles)

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter conn combines references with other text, which is not supported yet")
		require.ErrorContains(t, err, "job 01APP credential token combines references with other text, which is not supported yet")
		assert.NotContains(t, err.Error(), "job 01APP parameters:")
		assert.NotContains(t, err.Error(), "job 01APP credentials:")
	})

	t.Run("rejects wiring to a skipped job's value that combines references", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{template("region", "eu-${workflow.jobs.01X.outputs.zone}")}
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "region",
			Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs.01DB.parameters.region"},
		}}
		w, p, f := appWiredToSkippedDB(t, db, app, bundleWithStringParam("app", "region"))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter region combines references with other text, which is not supported yet")
	})

	t.Run("accepts a dropped parameter that an earlier job removed from the installation", func(t *testing.T) {
		first := workflowJob("01INSTALL", "app")
		second := workflowJob("01UPGRADE", "app", "01INSTALL")
		second.Action = cnab.ActionUpgrade
		first.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("removed", "old")}
		second.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("removed", "old")}
		w := workflowOf([]storage.Job{first}, []storage.Job{second})
		p, f := newWorkflowTestPorter(t, bundlesFor(t, w))
		addInstallation(t, p, "app", false, valueOf("removed", "old"))

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("rejects wiring to a sensitive output whose secret is missing", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "conn")}
		w, p, f := appWiredToSkippedDB(t, db, app, markParamSensitive(bundleWithStringParam("app", "conn"), "conn"))
		require.NoError(t, p.Installations.InsertOutput(ctx, savedOutput("db", "conn", storage.Output{Key: "missing-conn"})))

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter conn")
		require.ErrorContains(t, err, "secret not found")
	})

	// ownOutputApp is an app with a parameter that takes its value from an output
	// of its own installation.
	ownOutputApp := func() cnab.ExtendedBundle {
		return sourceParam(bundleWithStringParam("app", "conn"), "conn", cnab.ParameterSourceTypeOutput,
			cnab.OutputParameterSource{OutputName: "conn"})
	}

	// appWithSavedOutput is a db and an app, whose installation saved the output
	// that the app's parameter takes its value from.
	appWithSavedOutput := func(t *testing.T, appBundle cnab.ExtendedBundle, saved storage.Output) (storage.Workflow, *TestPorter, *fakeCNAB) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, appBundle)
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Installations.InsertOutput(ctx, savedOutput("app", "conn", saved)))
		return w, p, f
	}

	t.Run("rejects a parameter source whose secret is missing", func(t *testing.T) {
		w, p, f := appWithSavedOutput(t, requireParam(ownOutputApp(), "conn"), storage.Output{Key: "missing-conn"})

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter conn")
		require.ErrorContains(t, err, "secret not found")
	})

	t.Run("rejects an optional parameter's source that cannot be read", func(t *testing.T) {
		w, p, f := appWithSavedOutput(t, ownOutputApp(), storage.Output{Key: "missing-conn"})

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter conn")
		require.ErrorContains(t, err, "secret not found")
	})

	t.Run("accepts an optional parameter's source without a value", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		w, bundles := dbAndApp(t, app)
		setJobBundle(t, bundles, app, ownOutputApp())
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("rejects a parameter source whose value was not persisted", func(t *testing.T) {
		w, p, f := appWithSavedOutput(t, ownOutputApp(), storage.Output{PersistError: "secret store is down"})

		err := p.RunWorkflow(ctx, w)

		requireRejected(t, p, f, w, err, "job 01APP parameter conn")
		require.ErrorContains(t, err, "secret store is down")
	})

	t.Run("accepts an unreadable output that an earlier job replaces", func(t *testing.T) {
		db := workflowJob("01DB", "app-db")
		app := workflowJob("01APP", "app", "01DB")
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "connstr"))
		setJobBundle(t, bundles, app, sourcedApp())
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		require.NoError(t, p.Installations.InsertOutput(ctx, savedOutput("app-db", "connstr", storage.Output{Key: "missing-connstr"})))
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "app-db" {
				return nil
			}
			o := savedOutput("app-db", "connstr", storage.Output{Value: []byte("postgres://db:5432")})
			o.RunID, o.ResultID = args.Run.ID, "01RESULT"
			return p.Installations.InsertOutput(ctx, o)
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	// finishedDB is db, then cache, then app, which needs an output that db's
	// bundle declares.
	finishedDB := func(t *testing.T, app storage.Job, appBundle cnab.ExtendedBundle) (storage.Workflow, *TestPorter, *fakeCNAB) {
		db := workflowJob("01DB", "app-db")
		w := workflowOf([]storage.Job{db}, []storage.Job{workflowJob("01CACHE", "cache", "01DB")}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "connstr"))
		setJobBundle(t, bundles, app, appBundle)
		p, f := newWorkflowTestPorter(t, bundles)
		return w, p, f
	}

	t.Run("stops when a finished job did not save the output of a parameter source", func(t *testing.T) {
		w, p, f := finishedDB(t, workflowJob("01APP", "app", "01CACHE"), sourcedApp())

		err := p.RunWorkflow(ctx, w)

		requireStoppedBeforeCache(t, p, f, w, err, "job 01APP requires parameter conn, which is not supplied")
	})

	t.Run("stops when a finished job did not persist a wired output", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01CACHE", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "connstr")}
		w, p, f := finishedDB(t, app, bundleWithStringParam("app", "conn"))
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "app-db" {
				return nil
			}
			o := savedOutput("app-db", "connstr", storage.Output{PersistError: "secret store is down"})
			o.RunID, o.ResultID = args.Run.ID, "01RESULT"
			return p.Installations.InsertOutput(ctx, o)
		}

		err := p.RunWorkflow(ctx, w)

		requireStoppedBeforeCache(t, p, f, w, err, "secret store is down")
	})

	t.Run("ignores job statuses that were not saved", func(t *testing.T) {
		db := workflowJob("01DB", "db")
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "connstr")}
		w := workflowOf([]storage.Job{db}, []storage.Job{app})
		w.Status.Jobs = map[string]storage.JobStatus{"01DB": {Status: cnab.StatusSucceeded}}
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "connstr"))
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			o := savedOutput("db", "connstr", storage.Output{Value: []byte("postgres://db:5432")})
			o.RunID, o.ResultID = args.Run.ID, "01RESULT"
			return p.Installations.InsertOutput(ctx, o)
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	// wiredToValue is a parameter wired to another job's parameter or credential.
	wiredToValue := func(name string, jobID string, kind storage.WiringKind, value string) secrets.SourceMap {
		return secrets.SourceMap{Name: name, Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy,
			Hint: "workflow.jobs." + jobID + "." + string(kind) + "." + value}}
	}

	// passedOn is db, then cache, which passes on db's output as its own
	// parameter, then mid, then app, which takes that parameter.
	passedOn := func(t *testing.T, cacheAction string, sensitive bool) (storage.Workflow, *TestPorter, *fakeCNAB) {
		cacheJob := workflowJob("01CACHE", "cache", "01DB")
		cacheJob.Action = cacheAction
		cacheJob.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "conn")}
		app := workflowJob("01APP", "app", "01MID", "01CACHE")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToValue("conn", "01CACHE", storage.WiringParameter, "conn")}
		db := workflowJob("01DB", "db")
		w := workflowOf([]storage.Job{db}, []storage.Job{cacheJob}, []storage.Job{workflowJob("01MID", "mid", "01CACHE")}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		dbBundle, cacheBundle := bundleWithStringOutput("db", "conn"), bundleWithStringParam("cache", "conn")
		if sensitive {
			dbBundle, cacheBundle = markOutputSensitive(dbBundle, "conn"), markParamSensitive(cacheBundle, "conn")
		}
		setJobBundle(t, bundles, db, dbBundle)
		setJobBundle(t, bundles, cacheJob, cacheBundle)
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		initStorage(p)
		if cacheAction == storage.JobActionSkip {
			addInstallation(t, p, "cache", true)
		}
		return w, p, f
	}

	t.Run("stops when a finished job did not save an output passed on by a skipped job", func(t *testing.T) {
		w, p, f := passedOn(t, storage.JobActionSkip, false)

		err := p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "job 01APP parameter conn is wired to output conn, which job 01DB does not produce")
		require.Len(t, f.ran, 1, "no bundle should run once a later job can't be run")
	})

	for _, action := range []string{storage.JobActionSkip, cnab.ActionInstall} {
		t.Run("rejects wiring a sensitive output passed on by a job with action "+action, func(t *testing.T) {
			w, p, f := passedOn(t, action, true)
			if action == storage.JobActionSkip {
				// The output that db saved earlier, which the skipped job passed on
				require.NoError(t, p.Secrets.Create(ctx, secrets.SourceSecret, "db-conn", "topsecret"))
				require.NoError(t, p.Installations.InsertOutput(ctx, savedOutput("db", "conn", storage.Output{Key: "db-conn"})))
			}

			err := p.RunWorkflow(ctx, w)

			requireRejected(t, p, f, w, err, "job 01APP parameter conn is not sensitive, but is wired to sensitive output conn of job 01DB")
		})
	}

	// secretFrom is db, which has a sensitive parameter and a credential, then
	// cache, which is skipped and passes on the parameter, then app, which takes
	// the source as its parameter.
	secretFrom := func(t *testing.T, source secrets.SourceMap, appBundle cnab.ExtendedBundle) (storage.Workflow, *TestPorter, *fakeCNAB) {
		db := workflowJob("01DB", "db")
		db.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("password", "topsecret")}
		db.Credentials = secrets.StrategyList{valueOf("token", "abc123")}
		cacheJob := workflowJob("01CACHE", "cache", "01DB")
		cacheJob.Action = storage.JobActionSkip
		cacheJob.Installation.Parameters.Parameters = secrets.StrategyList{wiredToValue("password", "01DB", storage.WiringParameter, "password")}
		app := workflowJob("01APP", "app", "01CACHE", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{source}
		w := workflowOf([]storage.Job{db}, []storage.Job{cacheJob}, []storage.Job{app})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, db, declareCredentials(markParamSensitive(bundleWithStringParam("db", "password"), "password"), "token"))
		setJobBundle(t, bundles, app, appBundle)
		p, f := newWorkflowTestPorter(t, bundles)
		addInstallation(t, p, "cache", true)
		return w, p, f
	}

	for _, secret := range []struct {
		name   string
		source secrets.SourceMap
		msg    string
	}{
		{"a credential", wiredToValue("conn", "01DB", storage.WiringCredential, "token"), "sensitive credential token of job 01DB"},
		{"a sensitive parameter", wiredToValue("conn", "01DB", storage.WiringParameter, "password"), "sensitive parameter password of job 01DB"},
		{"a passed on sensitive parameter", wiredToValue("conn", "01CACHE", storage.WiringParameter, "password"), "sensitive parameter password of job 01DB"},
	} {
		t.Run("rejects wiring "+secret.name+" to a parameter that is not sensitive", func(t *testing.T) {
			w, p, f := secretFrom(t, secret.source, bundleWithStringParam("app", "conn"))

			err := p.RunWorkflow(ctx, w)

			requireRejected(t, p, f, w, err, "job 01APP parameter conn is not sensitive, but is wired to "+secret.msg)
		})

		t.Run("accepts wiring "+secret.name+" to a sensitive parameter", func(t *testing.T) {
			w, p, f := secretFrom(t, secret.source, markParamSensitive(bundleWithStringParam("app", "conn"), "conn"))

			require.NoError(t, p.RunWorkflow(ctx, w))

			require.Len(t, f.ran, 2)
		})
	}

	t.Run("continues when the bundle of a finished job can no longer be resolved", func(t *testing.T) {
		app := workflowJob("01APP", "app", "01DB")
		app.Installation.Parameters.Parameters = secrets.StrategyList{wiredToOutput("conn", "01DB", "conn")}
		w, bundles := dbAndApp(t, app)
		db := w.Stages[0].Jobs["01DB"]
		setJobBundle(t, bundles, db, bundleWithStringOutput("db", "conn"))
		setJobBundle(t, bundles, app, bundleWithStringParam("app", "conn"))
		p, f := newWorkflowTestPorter(t, bundles)
		dbRef, _, err := db.Installation.Bundle.GetBundleReference()
		require.NoError(t, err)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Installation.Name != "db" {
				return nil
			}
			// The bundle is gone from both the cache and the registry
			p.TestCache.FindBundleMock = func(cnab.OCIReference) (cache.CachedBundle, bool, error) {
				return cache.CachedBundle{}, false, nil
			}
			delete(bundles, dbRef.String())
			o := savedOutput("db", "conn", storage.Output{Value: []byte("db:5432")})
			o.RunID, o.ResultID = args.Run.ID, "01RESULT"
			return p.Installations.InsertOutput(ctx, o)
		}

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})

	t.Run("reruns an upgrade that removed a parameter that a finished job added", func(t *testing.T) {
		first := workflowJob("01INSTALL", "app")
		second := workflowJob("01UPGRADE", "app", "01INSTALL")
		second.Action = cnab.ActionUpgrade
		first.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		// The plan has the installation as the first job leaves it
		second.Installation = first.Installation
		second.Installation.Bundle.Version = "v2.0.0"
		now := time.Now()
		second.Installation.Status.Installed = &now
		w := workflowOf([]storage.Job{first}, []storage.Job{second})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, first, bundleWithStringParam("app", "color"))
		p, f := newWorkflowTestPorter(t, bundles)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			if args.Run.Action == cnab.ActionUpgrade {
				return errors.New("boom")
			}
			recordSuccess(t, p, args)
			return nil
		}
		require.ErrorContains(t, p.RunWorkflow(ctx, w), "boom")
		f.ran, f.onRun = nil, nil

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 1)
		assert.Equal(t, cnab.ActionUpgrade, f.ran[0].Run.Action)
	})

	t.Run("accepts an upgrade that drops a parameter that an earlier job adds to the installation", func(t *testing.T) {
		first := workflowJob("01INSTALL", "app")
		second := workflowJob("01UPGRADE", "app", "01INSTALL")
		second.Action = cnab.ActionUpgrade
		second.Installation.Bundle.Version = "v2.0.0"
		first.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		second.Installation.Parameters.Parameters = secrets.StrategyList{valueOf("color", "red")}
		w := workflowOf([]storage.Job{first}, []storage.Job{second})
		bundles := bundlesFor(t, w)
		setJobBundle(t, bundles, first, bundleWithStringParam("app", "color"))
		p, f := newWorkflowTestPorter(t, bundles)

		require.NoError(t, p.RunWorkflow(ctx, w))

		require.Len(t, f.ran, 2)
	})
}
