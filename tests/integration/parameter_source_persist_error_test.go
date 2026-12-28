//go:build integration

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	cnabprovider "get.porter.sh/porter/pkg/cnab/provider"
	"get.porter.sh/porter/pkg/porter"
	"get.porter.sh/porter/pkg/secrets"
	"get.porter.sh/porter/pkg/storage"
	"github.com/stretchr/testify/require"
)

type failingOutputSecrets struct {
	secrets.Store
	outputKeySuffix string
	err             error
}

func (s failingOutputSecrets) Create(ctx context.Context, keyName, keyValue, value string) error {
	if keyName == secrets.SourceSecret && strings.HasSuffix(keyValue, s.outputKeySuffix) {
		return s.err
	}
	return s.Store.Create(ctx, keyName, keyValue, value)
}

func TestUpgradeFailsWhenParameterSourceOutputCannotPersist(t *testing.T) {
	t.Parallel()

	p := porter.NewTestPorter(t)
	defer p.Close()
	ctx := p.SetupIntegrationTest()

	secretStoreErr := errors.New("secret store unavailable")
	failedStore := failingOutputSecrets{
		Store:           p.Secrets,
		outputKeySuffix: "-persisted-state",
		err:             secretStoreErr,
	}
	p.Secrets = failedStore
	p.Sanitizer = storage.NewSanitizer(p.Parameters, failedStore)
	p.CNAB = cnabprovider.NewRuntime(p.Config, p.Installations, p.Credentials, p.Parameters, failedStore, p.Sanitizer)

	bundleName := p.AddTestBundleDir("testdata/bundles/parameter-source-persist-error", true)

	installOpts := porter.NewInstallOptions()
	require.NoError(t, installOpts.Validate(ctx, []string{}, p.Porter))
	require.NoError(t, p.InstallBundle(ctx, installOpts))

	output, err := p.Installations.GetLastOutput(ctx, installOpts.Namespace, bundleName, "persisted-state")
	require.NoError(t, err)
	require.Contains(t, output.PersistError, secretStoreErr.Error())
	require.Empty(t, output.Key)
	require.Empty(t, output.Value)

	upgradeOpts := porter.NewUpgradeOptions()
	require.NoError(t, upgradeOpts.Validate(ctx, []string{}, p.Porter))
	err = p.UpgradeBundle(ctx, upgradeOpts)
	require.ErrorContains(t, err, `output "persisted-state" failed to persist`)
	require.ErrorContains(t, err, secretStoreErr.Error())

	_, err = p.Installations.GetLastOutput(ctx, installOpts.Namespace, bundleName, "upgrade-ran")
	require.ErrorIs(t, err, storage.ErrNotFound{}, "the upgrade bundle must not run with an empty parameter source")
}
