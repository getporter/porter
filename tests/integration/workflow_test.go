//go:build integration

package integration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/experimental"
	"get.porter.sh/porter/pkg/porter"
	"get.porter.sh/porter/pkg/printer"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunWorkflow runs an execution plan with two jobs, where a parameter of
// the second job is wired to an output of the first, with real bundles in
// the local registry and a real driver.
func TestRunWorkflow(t *testing.T) {
	t.Parallel()
	p := porter.NewTestPorter(t)
	defer p.Close()
	ctx := p.SetupIntegrationTest()
	p.Config.SetExperimentalFlags(experimental.FlagDependenciesV2)

	namespace := p.RandomString(10)
	bunDir, err := os.MkdirTemp("", "porter-workflow-")
	require.NoError(t, err, "could not create temp directory")
	defer os.RemoveAll(bunDir)

	publishWorkflowTestBundle(ctx, p, "workflow-producer", bunDir, "")
	publishWorkflowTestBundle(ctx, p, "workflow-consumer", bunDir, "")

	producerID := cnab.NewULID()
	producer := storage.NewInstallation(namespace, "producer")
	producer.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/workflow-producer", Version: "0.1.0"}

	consumerID := cnab.NewULID()
	consumer := storage.NewInstallation(namespace, "consumer")
	consumer.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/workflow-consumer", Version: "0.1.0"}
	consumer.Parameters.Parameters = secrets.StrategyList{{
		Name:   "connstr",
		Source: secrets.Source{Strategy: storage.WorkflowWiringStrategy, Hint: "workflow.jobs." + producerID + ".outputs.ip"},
	}}

	w := storage.NewWorkflow(namespace)
	w.Root = consumerID
	w.Stages = []storage.Stage{
		{Jobs: map[string]storage.Job{
			producerID: {ID: producerID, Action: cnab.ActionInstall, Installation: producer},
		}},
		{Jobs: map[string]storage.Job{
			consumerID: {ID: consumerID, Alias: "consumer", Action: cnab.ActionInstall, Installation: consumer, DependsOn: []string{producerID}},
		}},
	}

	// The plan can be printed without saving it
	require.NoError(t, p.PrintWorkflowPlan(w, printer.FormatPlaintext))
	_, err = p.Workflows.GetWorkflow(ctx, namespace, w.ID)
	require.ErrorIs(t, err, storage.ErrNotFound{}, "printing the plan should not save the workflow")

	require.NoError(t, p.RunWorkflow(ctx, w), "running the workflow failed")

	// The status of the workflow and each job was recorded
	got, err := p.Workflows.GetWorkflow(ctx, namespace, w.ID)
	require.NoError(t, err, "the workflow was not saved")
	assert.Equal(t, cnab.StatusSucceeded, got.Status.Status)
	for _, id := range []string{producerID, consumerID} {
		job := got.Status.Jobs[id]
		assert.Equal(t, cnab.StatusSucceeded, job.Status, "job %s did not succeed", id)
		assert.NotEmpty(t, job.RunID, "the run of job %s was not recorded", id)
		assert.NotEmpty(t, job.ResultID, "the result of job %s was not recorded", id)
	}

	// Both installations were created and installed, in order
	for _, name := range []string{"producer", "consumer"} {
		i, err := p.Installations.GetInstallation(ctx, namespace, name)
		require.NoError(t, err, "installation %s was not created", name)
		assert.Equal(t, cnab.StatusSucceeded, i.Status.ResultStatus, "installation %s did not install successfully", name)
	}

	// The output of the first job reached the bundle of the second
	output, err := p.Installations.GetLastOutput(ctx, namespace, "consumer", "received")
	require.NoError(t, err, "the consumer did not produce its output")
	assert.Equal(t, "10.0.0.1", string(output.Value), "the consumer did not run with the producer's output")

	// A new version of the producer is upgraded in place
	publishWorkflowTestBundle(ctx, p, "workflow-producer", filepath.Join(bunDir, "v2"), "0.2.0")
	upgraded, err := p.Installations.GetInstallation(ctx, namespace, "producer")
	require.NoError(t, err)
	upgraded.Bundle.Version = "0.2.0"

	upgradeID := cnab.NewULID()
	bump := storage.NewWorkflow(namespace)
	bump.Root = upgradeID
	bump.Stages = []storage.Stage{
		{Jobs: map[string]storage.Job{
			upgradeID: {ID: upgradeID, Action: cnab.ActionUpgrade, Installation: upgraded},
		}},
	}
	require.NoError(t, p.RunWorkflow(ctx, bump), "upgrading with the workflow failed")

	upgraded, err = p.Installations.GetInstallation(ctx, namespace, "producer")
	require.NoError(t, err)
	require.Equal(t, cnab.ActionUpgrade, upgraded.Status.Action)
	require.Equal(t, cnab.StatusSucceeded, upgraded.Status.ResultStatus)
	require.Equal(t, "0.2.0", upgraded.Status.BundleVersion)
}

// publishWorkflowTestBundle publishes a bundle from build/testdata/bundles,
// optionally as another version than the one in its manifest.
func publishWorkflowTestBundle(ctx context.Context, p *porter.TestPorter, name string, bunDir string, version string) {
	dir := filepath.Join(bunDir, name)
	require.NoError(p.T(), p.FileSystem.MkdirAll(dir, 0o755), "could not create the directory for %s", name)
	p.TestConfig.TestContext.AddTestDirectory(filepath.Join(p.RepoRoot, "build/testdata/bundles", name), dir)
	p.Chdir(dir)
	if version != "" {
		manifestPath := filepath.Join(dir, "porter.yaml")
		contents, err := p.FileSystem.ReadFile(manifestPath)
		require.NoError(p.T(), err, "could not read the manifest of %s", name)
		contents = bytes.Replace(contents, []byte("version: 0.1.0"), []byte("version: "+version), 1)
		require.NoError(p.T(), p.FileSystem.WriteFile(manifestPath, contents, 0o644), "could not set the version of %s", name)
	}

	publishOpts := porter.PublishOptions{}
	publishOpts.Force = true
	require.NoError(p.T(), publishOpts.Validate(p.Config), "validation of publish opts for %s failed", name)
	require.NoError(p.T(), p.Publish(ctx, publishOpts), "publish of %s failed", name)
}
