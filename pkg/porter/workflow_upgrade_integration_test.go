//go:build integration

package porter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/experimental"
	"github.com/stretchr/testify/require"
)

// TestPlanAndRunWorkflow_DependencyVersionBump plans and runs the install of a
// bundle with a shared dependency, then plans and runs an upgrade to a version
// that requires a newer dependency, with real bundles and a real driver.
func TestPlanAndRunWorkflow_DependencyVersionBump(t *testing.T) {
	p := NewTestPorter(t)
	defer p.Close()
	ctx := p.SetupIntegrationTest()
	p.SetExperimentalFlags(experimental.FlagDependenciesV2)

	bunDir, err := os.MkdirTemp("", "porter-workflow-")
	require.NoError(t, err, "could not create temp directory")
	defer os.RemoveAll(bunDir)

	for _, step := range []struct {
		version string
		action  string
	}{
		{version: "0.1.0", action: cnab.ActionInstall},
		{version: "0.2.0", action: cnab.ActionUpgrade},
	} {
		publishVersion(ctx, t, p, "workflow-producer", filepath.Join(bunDir, "db-"+step.version), step.version)
		publishVersion(ctx, t, p, "workflow-app", filepath.Join(bunDir, "app-"+step.version), step.version)

		appRef := "localhost:5000/workflow-app:v" + step.version
		app, err := p.PullBundle(ctx, BundlePullOptions{Reference: appRef})
		require.NoError(t, err)

		w := planWorkflow(t, p, app.Definition, step.action, appRef)
		require.NoError(t, p.RunWorkflow(ctx, w), "running the %s plan failed", step.action)

		db, err := p.Installations.GetInstallation(ctx, "dev", "db")
		require.NoError(t, err, "the dependency was not installed under its alias")
		require.Equal(t, step.action, db.Status.Action)
		require.Equal(t, cnab.StatusSucceeded, db.Status.ResultStatus)
		require.Equal(t, step.version, db.Status.BundleVersion)
	}
}

// publishVersion publishes a bundle from build/testdata/bundles as the given
// version, along with the references that it has to other such bundles.
func publishVersion(ctx context.Context, t *testing.T, p *TestPorter, name string, dir string, version string) {
	require.NoError(t, p.FileSystem.MkdirAll(dir, 0o755))
	p.TestConfig.TestContext.AddTestDirectory(filepath.Join(p.RepoRoot, "build/testdata/bundles", name), dir)
	p.Chdir(dir)

	manifestPath := filepath.Join(dir, "porter.yaml")
	contents, err := p.FileSystem.ReadFile(manifestPath)
	require.NoError(t, err)
	manifest := strings.ReplaceAll(string(contents), "0.1.0", version)
	require.NoError(t, p.FileSystem.WriteFile(manifestPath, []byte(manifest), 0o644))

	opts := PublishOptions{}
	opts.Force = true
	require.NoError(t, opts.Validate(p.Config), "validation of publish opts for %s failed", name)
	require.NoError(t, p.Publish(ctx, opts), "publish of %s failed", name)
}
