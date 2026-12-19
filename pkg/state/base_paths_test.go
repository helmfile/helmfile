package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/testhelper"
)

// Environment secrets are decrypted with helm once the state is loaded, so
// they cannot be loaded like values in an app test; the rewrite itself is
// checked on the parsed state, together with the top-level default values.
func TestRebaseBasePaths_RewritesEnvironmentSecretsAndDefaultValues(t *testing.T) {
	fs := testhelper.NewTestFs(map[string]string{
		"/path/to/helmfile.yaml":               "",
		"/path/to/shared/base.yaml":            "",
		"/path/to/shared/values/secret.yaml":   "",
		"/path/to/shared/values/defaults.yaml": "",
		"/path/to/shared/values/legacy.yaml":   "",
	})

	c := NewCreator(zap.NewNop().Sugar(), fs.ToFileSystem(), nil, nil, "", "", nil, false, "")
	st, err := c.Parse([]byte(`
values:
- values/defaults.yaml
- inline: value
environments:
  default:
    secrets:
    - values/secret.yaml
    - shared/values/legacy.yaml
`), "/path/to", "/path/to/shared/base.yaml")
	require.NoError(t, err)

	st.rebaseBasePaths("/path/to/shared")

	assert.Equal(t, []any{"shared/values/defaults.yaml", map[string]any{"inline": "value"}}, st.DefaultValues)
	assert.Equal(t, []string{"shared/values/secret.yaml", "shared/values/legacy.yaml"}, st.Environments["default"].Secrets)
}
