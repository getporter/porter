package porter

import (
	"testing"
	"time"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/storage"
	"github.com/stretchr/testify/assert"
)

const (
	testDigestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDigestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestResolveNodeActions(t *testing.T) {
	t.Parallel()

	tg := newTestGraph()
	newDep := tg.addNode("localhost:5000/new-dep@" + testDigestA)
	inSyncDep := tg.addNode("localhost:5000/mysql@" + testDigestA)
	tg.g.Nodes[inSyncDep].ResolvedInstallation = &storage.Installation{}
	installedAt := time.Now()
	outOfSyncDep := tg.addNode("localhost:5000/redis@" + testDigestA)
	tg.g.Nodes[outOfSyncDep].ChangedInstallation = &storage.Installation{
		Status: storage.InstallationStatus{Installed: &installedAt},
	}
	failedDep := tg.addNode("localhost:5000/failed@" + testDigestA)
	tg.g.Nodes[failedDep].ChangedInstallation = &storage.Installation{}

	actions := ResolveNodeActions(tg.g, cnab.ActionUpgrade)

	assert.Equal(t, cnab.ActionUpgrade, actions[tg.g.Root], "root action should pass through unchanged")
	assert.Equal(t, cnab.ActionInstall, actions[newDep], "a node with no resolved installation should be installed")
	assert.Equal(t, JobActionSkip, actions[inSyncDep], "a resolved installation should be skipped")
	assert.Equal(t, cnab.ActionUpgrade, actions[outOfSyncDep], "an existing installation should be upgraded")
	assert.Equal(t, cnab.ActionInstall, actions[failedDep], "a failed install should be installed again")
}
