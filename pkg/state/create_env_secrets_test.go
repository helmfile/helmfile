package state

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

// reverseDecryptHelm finishes decrypting the secret files in the reverse order.
type reverseDecryptHelm struct {
	*exectest.Helm
	dir string
	// done[i] is closed once file i is decrypted
	done []chan struct{}
}

func (h *reverseDecryptHelm) DecryptSecret(_ helmexec.HelmContext, name string, _ ...string) (string, error) {
	var i int
	if _, err := fmt.Sscanf(filepath.Base(name), "secrets%d.hcl", &i); err != nil {
		return "", err
	}
	if i+1 < len(h.done) {
		<-h.done[i+1]
	}
	defer close(h.done[i])

	content, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	decrypted := filepath.Join(h.dir, filepath.Base(name))
	return decrypted, os.WriteFile(decrypted, content, 0o600)
}

func TestEnvironmentHCLSecretsLoadedInOrder(t *testing.T) {
	const count = 10

	dir := t.TempDir()
	helm := &reverseDecryptHelm{Helm: &exectest.Helm{}, dir: t.TempDir()}
	content := "environments:\n  default:\n    secrets:\n"
	expected := map[string]any{"shared": fmt.Sprintf("from-%d", count-1)}

	for i := range count {
		helm.done = append(helm.done, make(chan struct{}))
		file := filepath.Join(dir, fmt.Sprintf("secrets%d.hcl", i))
		hcl := fmt.Sprintf("values {\n  shared = \"from-%d\"\n  key%d = \"value%d\"\n}\n", i, i, i)
		require.NoError(t, os.WriteFile(file, []byte(hcl), 0o600))
		content += fmt.Sprintf("    - %s\n", file)
		expected[fmt.Sprintf("key%d", i)] = fmt.Sprintf("value%d", i)
	}

	c := &StateCreator{
		logger:  logger,
		fs:      filesystem.DefaultFileSystem(),
		Strict:  true,
		getHelm: func(*HelmState) (helmexec.Interface, error) { return helm, nil },
	}
	file := filepath.Join(dir, "helmfile.yaml")
	st, err := c.ParseAndLoad([]byte(content), dir, file, DefaultEnv, false, true, true, nil, nil)
	require.NoError(t, err)
	require.Equal(t, expected, st.Env.Values)

	left, err := os.ReadDir(helm.dir)
	require.NoError(t, err)
	require.Empty(t, left, "decrypted files must be removed")
}
