package porter

import (
	"testing"

	v2 "get.porter.sh/porter/pkg/cnab/extensions/dependencies/v2"
	"github.com/stretchr/testify/assert"
)

func TestRequiredOutputNames(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name  string
		value string
		want  []string
	}{
		{name: "exact", value: "${outputs.port}", want: []string{"port"}},
		{name: "embedded", value: "https://${ outputs.host }:${outputs.port}/app", want: []string{"host", "port"}},
		{name: "long form", value: "${bundle.dependencies.db.outputs.port}", want: []string{"port"}},
		{name: "sibling long form is not its own output", value: "${bundle.dependencies.infra.outputs.ip}"},
		{name: "hard-coded", value: "port"},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dep := v2.Dependency{Outputs: map[string]string{"promoted": tc.value}}
			assert.ElementsMatch(t, tc.want, requiredOutputNames("db", dep, nil))
		})
	}
}
