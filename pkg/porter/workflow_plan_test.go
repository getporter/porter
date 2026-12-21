package porter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/printer"
	"get.porter.sh/porter/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testPlan is a two-stage plan: mysql (stage 0) then wordpress (stage 1).
func testPlan() storage.Workflow {
	w := storage.NewWorkflow("dev")
	w.Root = "01WORDPRESS"

	mysql := storage.Job{ID: "01MYSQL", Alias: "db", Action: cnab.ActionInstall}
	mysql.Installation.Bundle = storage.OCIReferenceParts{Repository: "example.com/mysql", Version: "5.7.0"}

	wordpress := storage.Job{ID: "01WORDPRESS", Action: cnab.ActionInstall, DependsOn: []string{"01MYSQL"}}
	wordpress.Installation.Bundle = storage.OCIReferenceParts{Repository: "example.com/wordpress", Version: "1.0.0"}

	w.Stages = []storage.Stage{
		{Jobs: map[string]storage.Job{mysql.ID: mysql}},
		{Jobs: map[string]storage.Job{wordpress.ID: wordpress}},
	}
	return w
}

func TestPorter_PrintWorkflowPlan(t *testing.T) {
	t.Run("plaintext lists each job by stage without ids", func(t *testing.T) {
		p := NewTestPorter(t)
		w := testPlan()

		require.NoError(t, p.PrintWorkflowPlan(w, printer.FormatPlaintext))

		out := p.TestConfig.TestContext.GetOutput()
		var rows [][]string
		for line := range strings.SplitSeq(out, "\n") {
			if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "─") {
				rows = append(rows, f)
			}
		}
		require.Len(t, rows, 3, "expected a header and one row per job: %s", out)
		assert.Equal(t, []string{"STAGE", "ALIAS", "ACTION", "REFERENCE"}, rows[0])
		assert.Equal(t, []string{"0", "db", "install", "example.com/mysql:v5.7.0"}, rows[1])
		assert.Equal(t, []string{"1", "install", "example.com/wordpress:v1.0.0"}, rows[2], "root job has no alias")
		assert.NotContains(t, out, "01MYSQL")
	})

	t.Run("shows the digest when the job runs by digest", func(t *testing.T) {
		p := NewTestPorter(t)
		w := testPlan()
		job := w.Stages[0].Jobs["01MYSQL"]
		job.Installation.Bundle.Digest = "sha256:" + strings.Repeat("a", 64)
		w.Stages[0].Jobs["01MYSQL"] = job

		require.NoError(t, p.PrintWorkflowPlan(w, printer.FormatPlaintext))

		out := p.TestConfig.TestContext.GetOutput()
		assert.Contains(t, out, "example.com/mysql@sha256:"+strings.Repeat("a", 64), "the digest is what runs, so it is what the plan shows")
		assert.NotContains(t, out, "5.7.0", "the version is shown only when there is no digest")
	})

	t.Run("json includes job ids and dependencies", func(t *testing.T) {
		p := NewTestPorter(t)

		require.NoError(t, p.PrintWorkflowPlan(testPlan(), printer.FormatJson))

		var got storage.Workflow
		require.NoError(t, json.Unmarshal([]byte(p.TestConfig.TestContext.GetOutput()), &got))
		require.Len(t, got.Stages, 2)
		assert.Contains(t, got.Stages[0].Jobs, "01MYSQL")
		assert.Equal(t, []string{"01MYSQL"}, got.Stages[1].Jobs["01WORDPRESS"].DependsOn)
		assert.Equal(t, "01WORDPRESS", got.Root)
	})

	t.Run("prints the plan without any run status", func(t *testing.T) {
		p := NewTestPorter(t)
		w := testPlan()
		w.Status.Status = "running"

		require.NoError(t, p.PrintWorkflowPlan(w, printer.FormatJson))

		var got storage.Workflow
		require.NoError(t, json.Unmarshal([]byte(p.TestConfig.TestContext.GetOutput()), &got))
		assert.Empty(t, got.Status.Status)
		assert.True(t, got.Status.Created.IsZero())
	})

	t.Run("yaml includes job ids", func(t *testing.T) {
		p := NewTestPorter(t)

		require.NoError(t, p.PrintWorkflowPlan(testPlan(), printer.FormatYaml))

		out := p.TestConfig.TestContext.GetOutput()
		assert.Contains(t, out, "01MYSQL")
		assert.Contains(t, out, "01WORDPRESS")
	})

	t.Run("does not persist the workflow", func(t *testing.T) {
		p := NewTestPorter(t)
		w := testPlan()

		require.NoError(t, p.PrintWorkflowPlan(w, printer.FormatPlaintext))

		_, err := p.Workflows.GetWorkflow(context.Background(), w.Namespace, w.ID)
		require.Error(t, err, "dry-run must not save the workflow")
	})
}
