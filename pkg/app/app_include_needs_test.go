package app

import (
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

// TestApplyAndSyncIncludeNeedsOnlyIncludesDirectNeeds verifies that apply and sync, like
// diff/lint/template, honor --include-needs by processing the selected releases plus their
// direct needs only. The needs of needs are only included by --include-transitive-needs.
//
// Dependency graph: serviceA -> serviceB -> serviceC (serviceD is not part of the chain)
func TestApplyAndSyncIncludeNeedsOnlyIncludesDirectNeeds(t *testing.T) {
	files := map[string]string{
		"/path/to/helmfile.yaml.gotmpl": `
{{ $mark := "a" }}

releases:
- name: serviceA
  chart: my/chart
  needs:
  - serviceB

- name: serviceB
  chart: my/chart
  needs:
  - serviceC

- name: serviceC
  chart: my/chart

- name: serviceD
  chart: my/chart
`,
	}

	// processed returns the names of the releases the fake helm was asked to act on, in order.
	// Concurrency is 1 so that the order is deterministic (needs are processed first).
	commands := []struct {
		name      string
		run       func(app *App, logger *zap.SugaredLogger, includeTransitiveNeeds bool) error
		processed func(helm *exectest.Helm) []string
	}{
		{
			name: "apply",
			run: func(app *App, logger *zap.SugaredLogger, includeTransitiveNeeds bool) error {
				return app.Apply(applyConfig{
					concurrency:            1,
					logger:                 logger,
					includeNeeds:           true,
					includeTransitiveNeeds: includeTransitiveNeeds,
				})
			},
			processed: func(helm *exectest.Helm) []string {
				return exectestReleaseNames(helm.Diffed)
			},
		},
		{
			name: "sync",
			run: func(app *App, logger *zap.SugaredLogger, includeTransitiveNeeds bool) error {
				return app.Sync(applyConfig{
					concurrency:            1,
					logger:                 logger,
					includeNeeds:           true,
					includeTransitiveNeeds: includeTransitiveNeeds,
				})
			},
			processed: func(helm *exectest.Helm) []string {
				return exectestReleaseNames(helm.Releases)
			},
		},
	}

	testcases := []struct {
		name                   string
		includeTransitiveNeeds bool
		want                   []string
	}{
		{
			name: "include-needs processes the direct needs only",
			want: []string{"serviceB", "serviceA"},
		},
		{
			name:                   "include-transitive-needs processes the whole chain",
			includeTransitiveNeeds: true,
			want:                   []string{"serviceC", "serviceB", "serviceA"},
		},
	}

	for _, cmd := range commands {
		for _, tc := range testcases {
			t.Run(cmd.name+" "+tc.name, func(t *testing.T) {
				helm := &exectest.Helm{
					FailOnUnexpectedList: true,
					Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
						{Filter: "^serviceA$", Flags: listFlags("", "default")}: {Chart: "chart-3.1.0", Status: "deployed"},
						{Filter: "^serviceB$", Flags: listFlags("", "default")}: {Chart: "chart-3.1.0", Status: "deployed"},
						{Filter: "^serviceC$", Flags: listFlags("", "default")}: {Chart: "chart-3.1.0", Status: "deployed"},
					},
					DiffMutex:     &sync.Mutex{},
					ChartsMutex:   &sync.Mutex{},
					ReleasesMutex: &sync.Mutex{},
				}

				runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
					valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
					require.NoError(t, err)

					app := appWithFs(&App{
						OverrideHelmBinary:              DefaultHelmBinary,
						fs:                              filesystem.DefaultFileSystem(),
						OverrideKubeContext:             "default",
						DisableKubeVersionAutoDetection: true,
						Env:                             "default",
						Logger:                          logger,
						helms: map[helmKey]helmexec.Interface{
							createHelmKey("helm", "default"): helm,
						},
						valsRuntime: valsRuntime,
					}, files)
					app.Selectors = []string{"name=serviceA"}

					require.NoError(t, cmd.run(app, logger, tc.includeTransitiveNeeds))
				})

				require.Equal(t, tc.want, cmd.processed(helm))
			})
		}
	}
}

func exectestReleaseNames(releases []exectest.Release) []string {
	names := make([]string, 0, len(releases))
	for _, r := range releases {
		names = append(names, r.Name)
	}
	return names
}
