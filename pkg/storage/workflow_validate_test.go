package storage

import (
	"testing"

	"get.porter.sh/porter/pkg/secrets"
	"github.com/stretchr/testify/require"
)

// testWorkflow builds a workflow from stages of jobs, where each job is
// given as id -> dependsOn.
func testWorkflow(root string, stages ...map[string][]string) Workflow {
	w := NewWorkflow("dev")
	w.Root = root
	for _, jobs := range stages {
		s := Stage{Jobs: map[string]Job{}}
		for id, deps := range jobs {
			s.Jobs[id] = Job{ID: id, Action: "install", DependsOn: deps}
		}
		w.Stages = append(w.Stages, s)
	}
	return w
}

func TestWorkflow_Validate(t *testing.T) {
	t.Run("job id must match its key", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": nil})
		j := w.Stages[0].Jobs["a"]
		j.ID = "b"
		w.Stages[0].Jobs["a"] = j

		err := w.Validate()

		require.ErrorContains(t, err, "job a has a mismatched id b")
	})

	t.Run("job id must not be empty", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": nil})
		w.Stages[0].Jobs[""] = Job{Action: "install"}

		err := w.Validate()

		require.ErrorContains(t, err, "job id must not be empty")
	})

	t.Run("job id must be unique across stages", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"a": nil},
			map[string][]string{"a": nil})

		err := w.Validate()

		require.ErrorContains(t, err, "job a is defined in more than one stage")
	})

	t.Run("root must be a job in the workflow", func(t *testing.T) {
		w := testWorkflow("missing", map[string][]string{"a": nil})

		err := w.Validate()

		require.ErrorContains(t, err, "root job missing")
	})

	t.Run("dependsOn must reference a job in the workflow", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": {"ghost"}})

		err := w.Validate()

		require.ErrorContains(t, err, "job a depends on unknown job ghost")
	})

	t.Run("dependency must be in an earlier stage", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"a": {"b"}, "b": nil})

		err := w.Validate()

		require.ErrorContains(t, err, "job a depends on job b, which is not in an earlier stage")
	})

	t.Run("action must be supported", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": nil})
		j := w.Stages[0].Jobs["a"]
		j.Action = "bogus"
		w.Stages[0].Jobs["a"] = j

		err := w.Validate()

		require.ErrorContains(t, err, "job a has unsupported action bogus")
	})

	t.Run("parameter wiring must reference an earlier job", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"b": nil},
			map[string][]string{"a": {"b"}})
		j := w.Stages[0].Jobs["b"]
		j.Installation.Parameters.Parameters = append(j.Installation.Parameters.Parameters, secrets.SourceMap{
			Name:   "conn",
			Source: secrets.Source{Strategy: "porter", Hint: "workflow.jobs.a.outputs.connstr"},
		})
		w.Stages[0].Jobs["b"] = j

		err := w.Validate()

		require.ErrorContains(t, err, "job b parameter conn is wired to job a, which is not in an earlier stage")
	})

	t.Run("credential wiring must reference a known job", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": nil})
		j := w.Stages[0].Jobs["a"]
		j.Credentials = secrets.StrategyList{{
			Name:   "kubeconfig",
			Source: secrets.Source{Strategy: "porter", Hint: "workflow.jobs.ghost.outputs.kubeconfig"},
		}}
		w.Stages[0].Jobs["a"] = j

		err := w.Validate()

		require.ErrorContains(t, err, "job a credential kubeconfig is wired to unknown job ghost")
	})

	t.Run("parameter wiring must reference a parameter the job has", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"b": nil},
			map[string][]string{"a": {"b"}})
		j := w.Stages[1].Jobs["a"]
		j.Installation.Parameters.Parameters = secrets.StrategyList{{
			Name:   "color",
			Source: secrets.Source{Strategy: "porter", Hint: "workflow.jobs.b.parameters.color"},
		}}
		w.Stages[1].Jobs["a"] = j

		err := w.Validate()
		require.ErrorContains(t, err, "job a parameter color is wired to parameter color of job b, which does not define it")

		b := w.Stages[0].Jobs["b"]
		b.Installation.Parameters.Parameters = secrets.StrategyList{{Name: "color", Source: secrets.Source{Strategy: "value", Hint: "red"}}}
		w.Stages[0].Jobs["b"] = b
		require.NoError(t, w.Validate())
	})

	t.Run("credential wiring must reference a credential the job has", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"b": nil},
			map[string][]string{"a": {"b"}})
		j := w.Stages[1].Jobs["a"]
		j.Credentials = secrets.StrategyList{{
			Name:   "kubeconfig",
			Source: secrets.Source{Strategy: "porter", Hint: "workflow.jobs.b.credentials.kubeconfig"},
		}}
		w.Stages[1].Jobs["a"] = j

		err := w.Validate()
		require.ErrorContains(t, err, "job a credential kubeconfig is wired to credential kubeconfig of job b, which does not define it")

		b := w.Stages[0].Jobs["b"]
		b.Credentials = secrets.StrategyList{{Name: "kubeconfig", Source: secrets.Source{Strategy: "env", Hint: "KUBECONFIG"}}}
		w.Stages[0].Jobs["b"] = b
		require.NoError(t, w.Validate())
	})

	t.Run("a wiring reference must be well-formed", func(t *testing.T) {
		w := testWorkflow("a", map[string][]string{"a": nil})
		j := w.Stages[0].Jobs["a"]
		j.Credentials = secrets.StrategyList{{
			Name:   "kubeconfig",
			Source: secrets.Source{Strategy: "porter", Hint: "workflow.jobs.b.logs.kubeconfig"},
		}}
		w.Stages[0].Jobs["a"] = j

		err := w.Validate()

		require.ErrorContains(t, err, "job a credential kubeconfig has an invalid wiring reference workflow.jobs.b.logs.kubeconfig")
	})

	t.Run("valid workflow", func(t *testing.T) {
		w := testWorkflow("a",
			map[string][]string{"b": nil, "c": nil},
			map[string][]string{"a": {"b", "c"}})

		require.NoError(t, w.Validate())
	})
}
