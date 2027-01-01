package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/config"
)

// TestConcurrencyFlagDefault checks that every command accepting --concurrency
// defaults to the "not specified" sentinel, without which HELMFILE_CONCURRENCY
// would be ignored.
func TestConcurrencyFlagDefault(t *testing.T) {
	root, err := NewRootCmd(&config.GlobalOptions{})
	require.NoError(t, err)

	var names []string
	for _, c := range root.Commands() {
		f := c.Flags().Lookup("concurrency")
		if f == nil {
			continue
		}
		names = append(names, c.Name())
		assert.Equal(t, "-1", f.Value.String(), "%s: actual default", c.Name())
		assert.Equal(t, "0", f.DefValue, "%s: default displayed in --help", c.Name())
	}

	assert.ElementsMatch(t, []string{
		"apply", "deps", "destroy", "diff", "doctor", "fetch", "lint", "status",
		"sync", "template", "test", "unittest", "write-values",
	}, names)
}
