package app

import (
	"fmt"
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	ffs "github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

// TestDiffDetailedExitcodeWithParallelHelmfiles diffs a helmfile.d directory,
// whose files are processed concurrently, and checks that the changes found
// in every file are reported. Run it with -race to catch unsynchronized
// writes to the results shared by the per-file callbacks.
func TestDiffDetailedExitcodeWithParallelHelmfiles(t *testing.T) {
	const numFiles = 8

	files := map[string]string{}
	diffs := map[exectest.DiffKey]error{}
	for i := range numFiles {
		name := fmt.Sprintf("app%d", i)
		files[fmt.Sprintf("/path/to/helmfile.d/%02d.yaml", i)] = fmt.Sprintf(`
releases:
- name: %s
  chart: charts/%s
`, name, name)
		diffs[exectest.DiffKey{Name: name, Chart: "charts/" + name, Flags: "--kube-context default --reset-values --detailed-exitcode"}] = helmexec.ExitError{Code: 2}
	}

	helm := &exectest.Helm{
		FailOnUnexpectedDiff: true,
		Diffs:                diffs,
		DiffMutex:            &sync.Mutex{},
		ChartsMutex:          &sync.Mutex{},
		ReleasesMutex:        &sync.Mutex{},
	}

	runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
		t.Helper()

		valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
		require.NoError(t, err)

		app := appWithFs(&App{
			OverrideHelmBinary:              DefaultHelmBinary,
			fs:                              ffs.DefaultFileSystem(),
			OverrideKubeContext:             "default",
			DisableKubeVersionAutoDetection: true,
			Env:                             "default",
			Logger:                          logger,
			helms: map[helmKey]helmexec.Interface{
				createHelmKey("helm", "default"): helm,
			},
			valsRuntime: valsRuntime,
			FileOrDir:   "/path/to/helmfile.d",
		}, files)

		diffErr := app.Diff(diffConfig{
			concurrency:      1,
			logger:           logger,
			detailedExitcode: true,
		})

		require.Error(t, diffErr)
		require.Equal(t, "Identified at least one change", diffErr.Error())
		require.Equal(t, 2, diffErr.(*Error).Code())
	})
}
