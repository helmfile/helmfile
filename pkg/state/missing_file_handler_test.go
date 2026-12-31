package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
)

// TestStateMissingFileHandlerAppliesToSecrets verifies that the missingFileHandler set
// at the top of a helmfile covers the secrets files of releases as it covers their
// values files, both when the releases are processed and in build --embed-values.
func TestStateMissingFileHandlerAppliesToSecrets(t *testing.T) {
	warn := "Warn"
	release := ReleaseSpec{Name: "example", Values: []any{"values.yaml"}, Secrets: []any{"secrets.yaml"}}
	st := &HelmState{
		ReleaseSetSpec: ReleaseSetSpec{MissingFileHandler: &warn},
		basePath:       t.TempDir(),
		logger:         logger,
		fs:             filesystem.DefaultFileSystem(),
		valsRuntime:    valsRuntime,
		RenderedValues: map[string]any{},
	}

	files, err := st.generateValuesFiles(&exectest.Helm{}, &release, 0, false)
	require.NoError(t, err)
	assert.Empty(t, files)

	for tpe, entries := range map[string][]any{"values": release.Values, "secrets": release.Secrets} {
		got, err := st.LoadYAMLForEmbedding(&release, entries, release.MissingFileHandler, tpe, "")
		require.NoError(t, err, tpe)
		assert.Empty(t, got, tpe)
	}
}
