package porter

import (
	"context"
	"testing"
	"time"

	"get.porter.sh/porter/pkg/cnab"
	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	cnabprovider "get.porter.sh/porter/pkg/cnab/provider"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/cnabio/cnab-go/bundle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mysqlV1 = "localhost:5000/mysql:v1.0.0"
	mysqlV2 = "localhost:5000/mysql:v2.0.0"
)

var sharedDB = v2.SharingCriteria{Mode: true, Group: v2.SharingGroup{Name: "app-db"}}

// versionedBundle is a bundle without dependencies at the given version.
func versionedBundle(name string, version string) cnab.ExtendedBundle {
	b := leafTestBundle(name)
	b.Version = version
	return b
}

// installedMysql is a successfully installed installation running the given
// mysql reference, in the "app-db" sharing group and used by usedBy.
func installedMysql(name string, version string, usedBy ...string) storage.Installation {
	i := storage.NewInstallation("dev", name)
	i.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Version: version}
	now := time.Now()
	i.Status.Installed = &now
	i.Status.Action = cnab.ActionInstall
	i.Status.ResultStatus = cnab.StatusSucceeded
	i.Status.BundleReference = "localhost:5000/mysql:v" + version
	i.Status.BundleVersion = version
	i.SetLabel(sharingGroupLabel, "app-db")
	for _, installation := range usedBy {
		i.AddReference(installation, "db")
	}
	return i
}

type plannedJob struct {
	Action       string
	Installation storage.Installation
}

// planDependencies plans rootAction for the installation dev/myapp of root,
// returning what is planned for each dependency alias.
func planDependencies(t *testing.T, p *TestPorter, root cnab.ExtendedBundle, rootAction string) (map[string]plannedJob, error) {
	t.Helper()
	ctx := context.Background()
	rootInst := storage.NewInstallation("dev", "myapp")

	opts := ExplainOpts{MaxDependencyDepth: 10}
	opts.Namespace = rootInst.Namespace
	g, err := NewGraphBuilder(p.Porter, 10).WithRootAction(rootAction).BuildDependencyGraph(ctx, root, opts)
	require.NoError(t, err)
	if err := matchDependencyInstallations(ctx, p.Porter, g, rootInst, rootAction); err != nil {
		return nil, err
	}
	actions := ResolveNodeActions(g, rootAction)
	order, err := g.TopologicalOrder()
	require.NoError(t, err)
	installations, err := buildJobInstallations(g, order, rootInst.Namespace, rootInst)
	require.NoError(t, err)

	jobs := make(map[string]plannedJob, len(order))
	for _, node := range order {
		if !node.Key.IsRoot {
			jobs[nodeAlias(g, node.Key)] = plannedJob{Action: actions[node.Key], Installation: installations[node.Key]}
		}
	}
	return jobs, nil
}

// requiresMysql is a root bundle with a shared mysql dependency.
func requiresMysql(ref string) cnab.ExtendedBundle {
	return v2TestBundle("myapp", map[string]v2.Dependency{"db": {Bundle: ref, Sharing: sharedDB}})
}

// newUpgradeTestPorter has both mysql versions in the registry.
func newUpgradeTestPorter(t *testing.T, installations ...storage.Installation) *TestPorter {
	p, _ := newWorkflowTestPorter(t, map[string]cnab.ExtendedBundle{
		mysqlV1: versionedBundle("mysql", "1.0.0"),
		mysqlV2: versionedBundle("mysql", "2.0.0"),
	})
	for _, i := range installations {
		p.TestInstallations.CreateInstallation(i)
	}
	return p
}

func TestPlanDependencies_Shared(t *testing.T) {
	t.Parallel()

	t.Run("upgrades an older installation that only this root uses", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0", "dev/myapp"))

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, cnab.ActionUpgrade, db.Action)
		assert.Equal(t, "mysql", db.Installation.Name)
		assert.Equal(t, storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Tag: "v2.0.0"}, db.Installation.Bundle)
	})

	t.Run("fails when another installation uses the dependency too", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0", "dev/myapp", "dev/otherapp"))

		_, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: installation dev/mysql is used by dev/myapp, dev/otherapp")
	})

	t.Run("fails when the dependency was installed by hand", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0"))

		_, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: installation dev/mysql was not installed as a dependency")
	})

	t.Run("skips an installation whose version satisfies the constraint", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0", "dev/otherapp"))
		root := v2TestBundle("myapp", map[string]v2.Dependency{
			"db": {Bundle: "localhost:5000/mysql:v1.1.0", Version: "^1.0", Sharing: sharedDB},
		})

		jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, JobActionSkip, jobs["db"].Action)
		assert.Equal(t, "mysql", jobs["db"].Installation.Name)
	})

	t.Run("upgrades when an installation is outside another consumer's constraint", func(t *testing.T) {
		t.Parallel()
		// "a-db" sorts first and picks z-new, which "b-db" accepts too. a-old
		// is only accepted by "b-db".
		p := newUpgradeTestPorter(t,
			installedMysql("a-old", "1.0.0", "dev/myapp"),
			installedMysql("z-new", "2.0.0", "dev/myapp"))
		root := v2TestBundle("myapp", map[string]v2.Dependency{
			"a-db": {Bundle: mysqlV2, Version: ">=2.0.0", Sharing: sharedDB},
			"b-db": {Bundle: mysqlV2, Version: ">=1.0.0", Sharing: sharedDB},
		})

		jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, "z-new", jobs["a-db"].Installation.Name)
	})

	t.Run("upgrades again after a failed upgrade", func(t *testing.T) {
		t.Parallel()
		failed := installedMysql("mysql", "2.0.0", "dev/myapp")
		failed.Status.Action = cnab.ActionUpgrade
		failed.Status.ResultStatus = cnab.StatusFailed
		p := newUpgradeTestPorter(t, failed)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
	})

	t.Run("judges by what ran instead of what was requested", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "1.0.0", "dev/myapp")
		// A run that never got as far as a result leaves only the request behind
		inst.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Version: "2.0.0"}
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
	})

	t.Run("fails instead of downgrading", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "2.0.0", "dev/myapp"))

		_, err := planDependencies(t, p, requiresMysql(mysqlV1), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: installation dev/mysql runs version 2.0.0, which is newer than 1.0.0")
	})

	t.Run("does not upgrade an installation in the global namespace", func(t *testing.T) {
		t.Parallel()
		global := installedMysql("mysql", "1.0.0", "dev/myapp")
		global.Namespace = ""
		p := newUpgradeTestPorter(t, global)

		_, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: installation /mysql is in the global namespace")
	})

	t.Run("upgrades the installation named after the alias when several are owned", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t,
			installedMysql("aaa", "1.0.0", "dev/myapp"),
			installedMysql("db", "1.0.0", "dev/myapp"))

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, "db", jobs["db"].Installation.Name)
	})

	t.Run("fails when it can't tell which of the owned installations to upgrade", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t,
			installedMysql("aaa", "1.0.0", "dev/myapp"),
			installedMysql("bbb", "1.0.0", "dev/myapp"))

		_, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: several installations could be upgraded: dev/aaa, dev/bbb")
	})

	t.Run("upgrades the owned installation when another one is used elsewhere", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t,
			installedMysql("aaa", "1.0.0", "dev/otherapp"),
			installedMysql("bbb", "1.0.0", "dev/myapp"))

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, "bbb", jobs["db"].Installation.Name)
	})

	t.Run("installs with the required bundle when there is no installation", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionInstall)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, cnab.ActionInstall, db.Action)
		assert.Equal(t, "db", db.Installation.Name)
		assert.Equal(t, storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Tag: "v2.0.0"}, db.Installation.Bundle)
	})

	t.Run("fails when an unrelated installation has the name", func(t *testing.T) {
		t.Parallel()
		unrelated := storage.NewInstallation("dev", "db")
		p := newUpgradeTestPorter(t, unrelated)

		_, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionInstall)

		require.ErrorContains(t, err, "cannot plan dependency db: installation dev/db already exists")
	})

	t.Run("installs again over its own failed install", func(t *testing.T) {
		t.Parallel()
		failed := installedMysql("db", "2.0.0", "dev/myapp")
		failed.Status.Installed = nil
		failed.Status.ResultStatus = cnab.StatusFailed
		failed.CredentialSets = []string{"mine"}
		p := newUpgradeTestPorter(t, failed)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionInstall)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, cnab.ActionInstall, db.Action)
		assert.Equal(t, failed.ID, db.Installation.ID)
		assert.Equal(t, []string{"mine"}, db.Installation.CredentialSets)
	})

	t.Run("upgrades an installation that porter install left without a tracked bundle", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "1.0.0", "dev/myapp")
		inst.Bundle = storage.OCIReferenceParts{}
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
		assert.Equal(t, "mysql", jobs["db"].Installation.Name)
	})

	t.Run("tracks the bundle of a skipped installation that had none", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "2.0.0", "dev/myapp")
		inst.Bundle = storage.OCIReferenceParts{}
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, JobActionSkip, db.Action)
		assert.Equal(t, storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Tag: "v2.0.0"}, db.Installation.Bundle)
	})

	t.Run("upgrades again after a failed upgrade and a failed uninstall", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "2.0.0", "dev/myapp")
		inst.Status.Action = cnab.ActionUninstall
		inst.Status.ResultStatus = cnab.StatusFailed
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
	})

	t.Run("tracks what ran for a skipped installation that requested another bundle", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "2.0.0", "dev/myapp")
		inst.Bundle = storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Version: "3.0.0"}
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, JobActionSkip, db.Action)
		assert.Equal(t, storage.OCIReferenceParts{Repository: "localhost:5000/mysql", Tag: "v2.0.0"}, db.Installation.Bundle)
	})

	t.Run("fails when it can't tell what the interface of the dependency requires", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "2.0.0", "dev/myapp"))
		root := v2TestBundle("myapp", map[string]v2.Dependency{"db": {
			Bundle:    mysqlV2,
			Sharing:   sharedDB,
			Interface: &v2.DependencyInterface{Reference: "localhost:5000/missing-interface:v1.0.0"},
		}})

		_, err := planDependencies(t, p, root, cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: could not determine what the dependency requires")
	})

	t.Run("keeps the earlier matching for other root actions", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "2.0.0", "dev/myapp")
		inst.Status.Action = cnab.ActionUpgrade
		inst.Status.ResultStatus = cnab.StatusFailed
		inst.Status.BundleDigest = testDigestA
		p := newUpgradeTestPorter(t, inst)

		jobs, err := planDependencies(t, p, requiresMysql("localhost:5000/mysql@"+testDigestA), cnab.ActionUninstall)
		require.NoError(t, err)

		assert.Equal(t, JobActionSkip, jobs["db"].Action)
	})

	t.Run("upgrades when a required output is missing from a satisfying version", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "2.0.0", "dev/myapp"))
		root := v2TestBundle("myapp", map[string]v2.Dependency{"db": {
			Bundle: mysqlV2, Sharing: sharedDB, Outputs: map[string]string{"connstr": "${outputs.connstr}"},
		}})

		jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
	})

	t.Run("compares the digest of a pinned reference", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "2.0.0", "dev/myapp")
		inst.Status.BundleDigest = testDigestA

		for digest, action := range map[string]string{testDigestA: JobActionSkip, testDigestB: cnab.ActionUpgrade} {
			p := newUpgradeTestPorter(t, inst)

			jobs, err := planDependencies(t, p, requiresMysql("localhost:5000/mysql@"+digest), cnab.ActionUpgrade)
			require.NoError(t, err)

			assert.Equal(t, action, jobs["db"].Action, digest)
		}
	})
}

// privateMysql is a mysql dependency that isn't shared, installed by parent.
func privateMysql(name string, version string, parent string) storage.Installation {
	i := installedMysql(name, version)
	i.Labels = map[string]string{parentInstallationLabel: parent}
	return i
}

func requiresPrivateMysql(ref string) cnab.ExtendedBundle {
	return v2TestBundle("myapp", map[string]v2.Dependency{"db": {Bundle: ref}})
}

func TestPlanDependencies_NotShared(t *testing.T) {
	t.Parallel()

	t.Run("names a new installation after its parent and alias", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t)

		jobs, err := planDependencies(t, p, requiresPrivateMysql(mysqlV2), cnab.ActionInstall)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionInstall, jobs["db"].Action)
		assert.Equal(t, "myapp-db", jobs["db"].Installation.Name)
	})

	t.Run("upgrades its earlier installation", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, privateMysql("myapp-db", "1.0.0", "dev/myapp"))

		jobs, err := planDependencies(t, p, requiresPrivateMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		db := jobs["db"]
		assert.Equal(t, cnab.ActionUpgrade, db.Action)
		assert.Equal(t, "myapp-db", db.Installation.Name)
		assert.Equal(t, "v2.0.0", db.Installation.Bundle.Tag)
	})

	t.Run("skips its earlier installation when it is up to date", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, privateMysql("myapp-db", "2.0.0", "dev/myapp"))

		jobs, err := planDependencies(t, p, requiresPrivateMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, JobActionSkip, jobs["db"].Action)
		assert.Equal(t, "myapp-db", jobs["db"].Installation.Name)
	})

	t.Run("fails when the name belongs to someone else", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, privateMysql("myapp-db", "1.0.0", "dev/otherapp"))

		_, err := planDependencies(t, p, requiresPrivateMysql(mysqlV2), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "cannot plan dependency db: installation dev/myapp-db already exists")
	})

	t.Run("fails instead of downgrading", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, privateMysql("myapp-db", "2.0.0", "dev/myapp"))

		_, err := planDependencies(t, p, requiresPrivateMysql(mysqlV1), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "which is newer than 1.0.0")
	})

	t.Run("names a nested dependency after its parent's installation", func(t *testing.T) {
		t.Parallel()
		app := v2TestBundle("app", map[string]v2.Dependency{"db": {Bundle: mysqlV2}})
		app.Version = "2.0.0"
		installedApp := privateMysql("myapp-app", "1.0.0", "dev/myapp")
		installedApp.Bundle.Repository = "localhost:5000/app"
		installedApp.Status.BundleReference = "localhost:5000/app:v1.0.0"
		p, _ := newWorkflowTestPorter(t, map[string]cnab.ExtendedBundle{
			"localhost:5000/app:v2.0.0": app,
			mysqlV2:                     versionedBundle("mysql", "2.0.0"),
		})
		p.TestInstallations.CreateInstallation(installedApp)
		p.TestInstallations.CreateInstallation(privateMysql("myapp-app-db", "1.0.0", "dev/myapp-app"))
		root := v2TestBundle("myapp", map[string]v2.Dependency{"app": {Bundle: "localhost:5000/app:v2.0.0"}})

		jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionUpgrade, jobs["app"].Action)
		assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
		assert.Equal(t, "myapp-app-db", jobs["db"].Installation.Name)
	})
}

// twoVersions requires mysql twice, in the same sharing group, through two
// dependencies that accept different versions.
func twoVersions(first v2.Dependency, second v2.Dependency) cnab.ExtendedBundle {
	return v2TestBundle("myapp", map[string]v2.Dependency{"a": first, "b": second})
}

func TestPlanDependencies_Conflicts(t *testing.T) {
	t.Parallel()

	v1 := v2.Dependency{Bundle: mysqlV1, Sharing: sharedDB}
	v2Dep := v2.Dependency{Bundle: mysqlV2, Sharing: sharedDB}

	t.Run("fails when one dependency would upgrade what another keeps", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0", "dev/myapp"))

		_, err := planDependencies(t, p, twoVersions(v1, v2Dep), cnab.ActionUpgrade)

		require.ErrorContains(t, err, "dependencies a and b need installation dev/mysql in different states")
	})

	t.Run("fails when two new dependencies would get the same name", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t)
		root := v2TestBundle("myapp", map[string]v2.Dependency{
			"app": {Bundle: "localhost:5000/app:v1.0.0", Sharing: sharedDB},
			"db":  v1,
		})
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{
			mysqlV1:                     versionedBundle("mysql", "1.0.0"),
			mysqlV2:                     versionedBundle("mysql", "2.0.0"),
			"localhost:5000/app:v1.0.0": v2TestBundle("app", map[string]v2.Dependency{"db": v2Dep}),
		})

		_, err := planDependencies(t, p, root, cnab.ActionInstall)

		require.ErrorContains(t, err, "need installation dev/db in different states")
	})

	t.Run("does not upgrade dependencies for other root actions", func(t *testing.T) {
		t.Parallel()
		p := newUpgradeTestPorter(t, installedMysql("mysql", "1.0.0", "dev/otherapp"))

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUninstall)
		require.NoError(t, err)

		assert.Equal(t, cnab.ActionInstall, jobs["db"].Action)
		assert.Equal(t, "db", jobs["db"].Installation.Name)
	})

	t.Run("leaves out parameters that the new version dropped", func(t *testing.T) {
		t.Parallel()
		inst := installedMysql("mysql", "1.0.0", "dev/myapp")
		inst.Parameters.Parameters = secrets.StrategyList{
			storage.ValueStrategy("color", "red"),
			storage.ValueStrategy("size", "large"),
		}
		p := newUpgradeTestPorter(t, inst)
		upgraded := versionedBundle("mysql", "2.0.0")
		upgraded.Parameters = map[string]bundle.Parameter{"size": {}}
		p.TestRegistry.MockPullBundle = newMockPullBundle(map[string]cnab.ExtendedBundle{mysqlV2: upgraded})

		jobs, err := planDependencies(t, p, requiresMysql(mysqlV2), cnab.ActionUpgrade)
		require.NoError(t, err)

		params := jobs["db"].Installation.Parameters.Parameters
		require.Len(t, params, 1)
		assert.Equal(t, "size", params[0].Name)
	})
}

// planWorkflow builds the workflow that brings the installation dev/myapp, and
// the dependencies of root, to the bundle in rootRef.
func planWorkflow(t *testing.T, p *TestPorter, root cnab.ExtendedBundle, rootAction string, rootRef string) storage.Workflow {
	t.Helper()
	ctx := context.Background()
	rootInst := storage.NewInstallation("dev", "myapp")
	if saved, err := p.Installations.GetInstallation(ctx, "dev", "myapp"); err == nil {
		rootInst = saved
	}
	require.NoError(t, retargetBundle(&rootInst, rootRef))

	opts := ExplainOpts{MaxDependencyDepth: 10}
	opts.Namespace = rootInst.Namespace
	g, err := NewGraphBuilder(p.Porter, 10).WithRootAction(rootAction).BuildDependencyGraph(ctx, root, opts)
	require.NoError(t, err)
	require.NoError(t, matchDependencyInstallations(ctx, p.Porter, g, rootInst, rootAction))
	actions := ResolveNodeActions(g, rootAction)
	order, err := g.TopologicalOrder()
	require.NoError(t, err)
	installations, err := buildJobInstallations(g, order, rootInst.Namespace, rootInst)
	require.NoError(t, err)
	spec, jobIDs, err := buildWorkflowSpec(g)
	require.NoError(t, err)

	w := storage.NewWorkflow(rootInst.Namespace)
	w.Root, w.Stages = spec.Root, spec.Stages
	for key, id := range jobIDs {
		for _, stage := range w.Stages {
			if job, ok := stage.Jobs[id]; ok {
				job.Action, job.Installation = actions[key], installations[key]
				stage.Jobs[id] = job
			}
		}
	}
	return w
}

func TestPorter_RunWorkflow_DependencyVersions(t *testing.T) {
	t.Parallel()

	const appRef = "localhost:5000/myapp:v2.0.0"
	ctx := context.Background()

	// setup has an installed myapp, and a mysql that it shares
	setup := func(t *testing.T, mysql storage.Installation) (*TestPorter, *fakeCNAB, cnab.ExtendedBundle) {
		root := requiresMysql(mysqlV2)
		p, f := newWorkflowTestPorter(t, map[string]cnab.ExtendedBundle{
			appRef:  root,
			mysqlV2: versionedBundle("mysql", "2.0.0"),
		})
		initStorage(p)
		app := storage.NewInstallation("dev", "myapp")
		now := time.Now()
		app.Status.Installed = &now
		p.TestInstallations.CreateInstallation(app)
		p.TestInstallations.CreateInstallation(mysql)
		f.onRun = func(args cnabprovider.ActionArguments) error {
			recordSuccess(t, p, args)
			return nil
		}
		return p, f, root
	}

	t.Run("upgrades a dependency before the bundle that requires it", func(t *testing.T) {
		t.Parallel()
		p, f, root := setup(t, installedMysql("mysql", "1.0.0", "dev/myapp"))

		require.NoError(t, p.RunWorkflow(ctx, planWorkflow(t, p, root, cnab.ActionUpgrade, appRef)))

		require.Len(t, f.ran, 2)
		assert.Equal(t, "mysql", f.ran[0].Installation.Name)
		assert.Equal(t, cnab.ActionUpgrade, f.ran[0].Run.Action)
		assert.Equal(t, mysqlV2, f.ran[0].BundleReference.Reference.String())

		again := planWorkflow(t, p, root, cnab.ActionUpgrade, appRef)
		for _, job := range jobsInRunOrder(again) {
			if job.Alias == "db" {
				assert.Equal(t, JobActionSkip, job.Action, "the upgraded dependency should be up to date")
			}
		}
	})

	t.Run("does not upgrade a dependency that others started to use after planning", func(t *testing.T) {
		t.Parallel()
		p, f, root := setup(t, installedMysql("mysql", "1.0.0", "dev/myapp"))
		w := planWorkflow(t, p, root, cnab.ActionUpgrade, appRef)
		mysql, err := p.Installations.GetInstallation(ctx, "dev", "mysql")
		require.NoError(t, err)
		mysql.AddReference("dev/otherapp", "db")
		require.NoError(t, p.Installations.UpdateInstallation(ctx, mysql))

		err = p.RunWorkflow(ctx, w)

		require.ErrorContains(t, err, "cannot upgrade dev/mysql, which is used by dev/otherapp")
		assert.Empty(t, f.ran)
	})

	t.Run("records who uses a dependency that needed no change", func(t *testing.T) {
		t.Parallel()
		p, f, root := setup(t, installedMysql("mysql", "2.0.0", "dev/otherapp"))

		require.NoError(t, p.RunWorkflow(ctx, planWorkflow(t, p, root, cnab.ActionUpgrade, appRef)))

		require.Len(t, f.ran, 1)
		saved, err := p.Installations.GetInstallation(ctx, "dev", "mysql")
		require.NoError(t, err)
		assert.Equal(t, []storage.InstallationReference{
			{Installation: "dev/otherapp", Dependency: "db"},
			{Installation: "dev/myapp", Dependency: "db"},
		}, saved.Status.References)
	})
}

// installedFrom is installedMysql, but of another repository.
func installedFrom(repository string, name string, version string, usedBy ...string) storage.Installation {
	i := installedMysql(name, version, usedBy...)
	i.Bundle.Repository = repository
	i.Status.BundleReference = repository + ":v" + version
	return i
}

// What is planned must not depend on the order that the graph lists siblings in.
func TestPlanDependencies_SkippedSiblingIsPartOfThePlan(t *testing.T) {
	t.Parallel()

	for _, repository := range []string{"localhost:5000/aaa", "localhost:5000/zzz"} {
		t.Run(repository, func(t *testing.T) {
			t.Parallel()
			svcRef := repository + ":v1.0.0"
			p := newUpgradeTestPorter(t,
				installedFrom(repository, "svc", "1.0.0", "dev/myapp"),
				installedMysql("mysql", "1.0.0", "dev/myapp", "dev/svc"))
			root := v2TestBundle("myapp", map[string]v2.Dependency{
				"db":  {Bundle: mysqlV2, Sharing: sharedDB},
				"svc": {Bundle: svcRef, Sharing: sharedDB},
			})

			jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
			require.NoError(t, err)

			assert.Equal(t, JobActionSkip, jobs["svc"].Action)
			assert.Equal(t, cnab.ActionUpgrade, jobs["db"].Action)
		})
	}
}

func TestPlanDependencies_SkippedParentKeepsItsOwnDependencies(t *testing.T) {
	t.Parallel()

	newer := v2TestBundle("app", map[string]v2.Dependency{"db": {Bundle: mysqlV2}})
	newer.Version = "1.5.0"
	p, _ := newWorkflowTestPorter(t, map[string]cnab.ExtendedBundle{
		"localhost:5000/app:v1.5.0": newer,
		mysqlV2:                     versionedBundle("mysql", "2.0.0"),
	})
	app := installedFrom("localhost:5000/app", "myapp-app", "1.0.0")
	app.Labels = map[string]string{parentInstallationLabel: "dev/myapp"}
	p.TestInstallations.CreateInstallation(app)
	p.TestInstallations.CreateInstallation(privateMysql("myapp-app-db", "1.0.0", "dev/myapp-app"))
	root := v2TestBundle("myapp", map[string]v2.Dependency{"app": {Bundle: "localhost:5000/app:v1.5.0", Version: "^1.0"}})

	jobs, err := planDependencies(t, p, root, cnab.ActionUpgrade)
	require.NoError(t, err)

	assert.Equal(t, JobActionSkip, jobs["app"].Action)
	assert.NotContains(t, jobs, "db", "the dependencies of the newer version must not be planned")
}

func TestPlanDependencies_RootNameIsTaken(t *testing.T) {
	t.Parallel()

	p := newUpgradeTestPorter(t)
	root := v2TestBundle("myapp", map[string]v2.Dependency{"myapp": {Bundle: mysqlV2, Sharing: sharedDB}})

	_, err := planDependencies(t, p, root, cnab.ActionInstall)

	require.ErrorContains(t, err, "dependency myapp needs installation dev/myapp, which is the installation of the bundle itself")
}
