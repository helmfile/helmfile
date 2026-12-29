package app

import (
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	ffs "github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

// TestSyncAndApply_EnforceNeedsAreInstalled verifies that sync and apply, like template, diff and lint,
// fail on --enforce-needs-are-installed, before handling any release, when a selected release to install
// needs a release marked installed: false, and proceed when the needed release is installed.
func TestSyncAndApply_EnforceNeedsAreInstalled(t *testing.T) {
	// handled returns the names of the releases that helm was asked to handle, in order.
	// apply records them in Diffed: the fake helm reports no change, so apply stops after diffing.
	commands := []struct {
		name    string
		run     func(*App, applyConfig) error
		handled func(helm *exectest.Helm) []string
	}{
		{
			name:    "sync",
			run:     func(app *App, c applyConfig) error { return app.Sync(c) },
			handled: func(helm *exectest.Helm) []string { return exectestReleaseNames(helm.Releases) },
		},
		{
			name:    "apply",
			run:     func(app *App, c applyConfig) error { return app.Apply(c) },
			handled: func(helm *exectest.Helm) []string { return exectestReleaseNames(helm.Diffed) },
		},
	}

	testcases := []struct {
		name string
		// helmfile is selected with name=app.
		helmfile string
		// wantErr is a substring of the expected error; empty means the command must succeed.
		wantErr string
		// wantHandled is the list of release names expected to be handled on success.
		wantHandled []string
	}{
		{
			name: "a selected release needs a disabled one",
			// not-selected needs the disabled release too, but only the selected releases are checked.
			helmfile: `
releases:
- name: disabled
  chart: incubator/raw
  installed: false
- name: not-selected
  chart: incubator/raw
  needs:
  - disabled
- name: app
  chart: incubator/raw
  needs:
  - disabled
`,
			wantErr: "Release app has a transitive dependency disabled marked as installed=false",
		},
		{
			name: "the needed release is installed",
			helmfile: `
releases:
- name: need
  chart: incubator/raw
- name: app
  chart: incubator/raw
  needs:
  - need
`,
			// skipNeeds mirrors the sync and apply CLI default, so the need is not planned.
			wantHandled: []string{"app"},
		},
	}

	for _, cmd := range commands {
		t.Run(cmd.name, func(t *testing.T) {
			for _, tc := range testcases {
				t.Run(tc.name, func(t *testing.T) {
					helm := &exectest.Helm{
						DiffMutex:     &sync.Mutex{},
						ChartsMutex:   &sync.Mutex{},
						ReleasesMutex: &sync.Mutex{},
					}
					valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
					require.NoError(t, err)

					app := appWithFs(&App{
						OverrideHelmBinary:              DefaultHelmBinary,
						fs:                              ffs.DefaultFileSystem(),
						DisableKubeVersionAutoDetection: true,
						Env:                             "default",
						Logger:                          zap.NewNop().Sugar(),
						helms: map[helmKey]helmexec.Interface{
							createHelmKey("helm", ""): helm,
						},
						valsRuntime: valsRuntime,
						Selectors:   []string{"name=app"},
					}, map[string]string{"/path/to/helmfile.yaml": tc.helmfile})

					err = cmd.run(app, applyConfig{
						concurrency:              1,
						logger:                   app.Logger,
						skipNeeds:                true,
						enforceNeedsAreInstalled: true,
					})

					if tc.wantErr != "" {
						require.ErrorContains(t, err, tc.wantErr)
						require.Empty(t, helm.Releases)
						require.Empty(t, helm.Deleted)
						require.Empty(t, helm.Diffed)
						return
					}

					require.NoError(t, err)
					require.Equal(t, tc.wantHandled, cmd.handled(helm))
				})
			}
		})
	}
}
