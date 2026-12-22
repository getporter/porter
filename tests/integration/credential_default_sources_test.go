//go:build integration && !windows

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"get.porter.sh/porter/pkg/cnab"
	"get.porter.sh/porter/pkg/porter"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"get.porter.sh/porter/pkg/yaml"
	"get.porter.sh/porter/tests"
	"get.porter.sh/porter/tests/tester"
	"github.com/cnabio/cnab-go/secrets/host"
	"github.com/stretchr/testify/require"
	"github.com/uwu-tools/magex/shx"
)

// Build a bundle that suggests where its credentials are usually found, and
// check that the suggestions are explained and offered when generating a credential set.
func TestCredentialDefaultSources(t *testing.T) {
	test, err := tester.NewTest(t)
	defer test.Close()
	require.NoError(t, err, "test setup failed")

	require.NoError(t, shx.Copy(filepath.Join(test.RepoRoot, "tests/integration/testdata/bundles/bundle-with-credential-default-sources/porter.yaml"), test.TestDir))
	test.Chdir(test.TestDir)
	test.RequirePorter("build")

	// The suggestions are listed with the credentials, and not as custom data
	stdout, _ := test.RequirePorter("explain", "--output=json", "--verbosity=info")
	var explained porter.PrintableBundle
	require.NoError(t, json.Unmarshal([]byte(stdout), &explained), "could not unmarshal the explain output")
	require.Equal(t, []porter.PrintableCredential{
		{
			Name:          "kubeconfig",
			Description:   "A kubeconfig with cluster admin role",
			Required:      true,
			ApplyTo:       "All Actions",
			DefaultSource: &cnab.CredentialDefaultSource{Path: "~/.kube/config"},
		},
		{
			Name:          "token",
			Required:      true,
			ApplyTo:       "All Actions",
			DefaultSource: &cnab.CredentialDefaultSource{EnvironmentVariable: "GITHUB_TOKEN"},
		},
	}, explained.Credentials)
	require.Empty(t, explained.Custom, "the suggestions should not be listed as custom data")

	// Pressing enter selects the suggested source, and then accepts the suggested value
	output, err := test.RunPorterInTerminal([]tester.PromptAnswer{
		{Prompt: "Suggested source: file path ~/.kube/config", Keys: "\r"},
		{Prompt: `Enter the path that will be used to set credential "kubeconfig"`, Keys: "\r"},
		{Prompt: "Suggested source: environment variable GITHUB_TOKEN", Keys: "\r"},
		{Prompt: `Enter the environment variable that will be used to set credential "token"`, Keys: "\r"},
	}, "credentials", "generate", "mycreds")
	require.NoError(t, err, "credentials generate failed:\n%s", output)
	tests.RequireOutputContains(t, output, "(~/.kube/config)", "expected the suggested path to be offered as the default answer")
	tests.RequireOutputContains(t, output, "(GITHUB_TOKEN)", "expected the suggested environment variable to be offered as the default answer")

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	stdout, _ = test.RequirePorter("credentials", "show", "mycreds", "--output=json", "--verbosity=info")
	var creds storage.CredentialSet
	require.NoError(t, json.Unmarshal([]byte(stdout), &creds), "could not unmarshal the credential set")
	require.Equal(t, secrets.StrategyList{
		{Name: "kubeconfig", Source: secrets.Source{Strategy: host.SourcePath, Hint: filepath.Join(home, ".kube/config")}},
		{Name: "token", Source: secrets.Source{Strategy: host.SourceEnv, Hint: "GITHUB_TOKEN"}},
	}, creds.Credentials)

	// A bundle can't suggest a source that runs a command on the user's machine
	test.EditYaml("porter.yaml", func(yq *yaml.Editor) error {
		return yq.SetValue("credentials[1].defaultSource.command", "cat token.txt")
	})
	_, _, err = test.RunPorter("build")
	require.ErrorContains(t, err, `unsupported credential default source "command", only env or path can be set`)
}
