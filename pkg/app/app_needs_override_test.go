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

// TestNeedsWithOverrides verifies that needs written with a namespace or a kube context
// still find their release when --namespace, --kube-context or the top-level namespace and
// kubeContext move every release elsewhere.
func TestNeedsWithOverrides(t *testing.T) {
	const releases = `
releases:
- name: web
  namespace: apps
  kubeContext: ctx1
  chart: incubator/raw
  needs:
  - ctx1/data/db
- name: db
  namespace: data
  kubeContext: ctx1
  chart: incubator/raw
`

	testcases := []struct {
		name        string
		kubeContext string
		namespace   string
		selectors   []string
		// includeNeeds is only used together with selectors.
		includeNeeds bool
		helmfile     string
		// wantErr is a substring of the expected error; empty means the command must succeed.
		wantErr string
		// want is the list of releases expected to be processed, in order.
		want []string
	}{
		{
			name:     "no override",
			helmfile: releases,
			want:     []string{"db", "web"},
		},
		{
			name:      "--namespace",
			namespace: "over",
			helmfile:  releases,
			want:      []string{"db", "web"},
		},
		{
			name:        "--kube-context",
			kubeContext: "ctx2",
			helmfile:    releases,
			want:        []string{"db", "web"},
		},
		{
			name:        "--namespace and --kube-context",
			kubeContext: "ctx2",
			namespace:   "over",
			helmfile:    releases,
			want:        []string{"db", "web"},
		},
		{
			name:     "top-level namespace and kubeContext",
			helmfile: "namespace: over\nkubeContext: ctx2\n" + releases,
			want:     []string{"db", "web"},
		},
		{
			name:      "--namespace and a selector without the need",
			namespace: "over",
			selectors: []string{"name=web"},
			helmfile:  releases,
			want:      []string{"web"},
		},
		{
			name:         "--namespace and a selector with --include-needs",
			namespace:    "over",
			selectors:    []string{"name=web"},
			includeNeeds: true,
			helmfile:     releases,
			want:         []string{"db", "web"},
		},
		{
			name:      "needs on one release per namespace, of which one is enabled",
			namespace: "over",
			helmfile: `
releases:
- name: web
  namespace: apps
  chart: incubator/raw
  needs:
  - data1/db
  - data2/db
- name: db
  namespace: data1
  chart: incubator/raw
  condition: "false"
- name: db
  namespace: data2
  chart: incubator/raw
`,
			want: []string{"db", "web"},
		},
		{
			name:      "need on a release that is not defined",
			namespace: "over",
			helmfile: `
releases:
- name: web
  namespace: apps
  chart: incubator/raw
  needs:
  - data/typo
- name: db
  namespace: data
  chart: incubator/raw
`,
			wantErr: `depend(s) on an undefined release "over/typo"`,
		},
	}

	commands := []struct {
		name      string
		run       func(app *App, c applyConfig) error
		processed func(helm *exectest.Helm) []exectest.Release
	}{
		{
			name:      "template",
			run:       func(app *App, c applyConfig) error { return app.Template(c) },
			processed: func(helm *exectest.Helm) []exectest.Release { return helm.Templated },
		},
		{
			name:      "sync",
			run:       func(app *App, c applyConfig) error { return app.Sync(c) },
			processed: func(helm *exectest.Helm) []exectest.Release { return helm.Releases },
		},
	}

	for _, cmd := range commands {
		for _, tc := range testcases {
			t.Run(cmd.name+" "+tc.name, func(t *testing.T) {
				helm := &exectest.Helm{
					DiffMutex:     &sync.Mutex{},
					ChartsMutex:   &sync.Mutex{},
					ReleasesMutex: &sync.Mutex{},
				}

				var err error
				runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
					t.Helper()

					valsRuntime, valsErr := vals.New(vals.Options{CacheSize: 32})
					require.NoError(t, valsErr)

					app := appWithFs(&App{
						OverrideHelmBinary:              DefaultHelmBinary,
						fs:                              ffs.DefaultFileSystem(),
						OverrideKubeContext:             tc.kubeContext,
						DisableKubeVersionAutoDetection: true,
						Env:                             "default",
						Logger:                          logger,
						helms: map[helmKey]helmexec.Interface{
							createHelmKey("helm", ""):     helm,
							createHelmKey("helm", "ctx2"): helm,
						},
						valsRuntime: valsRuntime,
						Namespace:   tc.namespace,
						Selectors:   tc.selectors,
					}, map[string]string{"/path/to/helmfile.yaml": tc.helmfile})

					err = cmd.run(app, applyConfig{
						// concurrency must be 1 so that the order is deterministic.
						concurrency:  1,
						logger:       logger,
						includeNeeds: tc.includeNeeds,
						// skipNeeds mirrors the CLI default, which only applies to selectors.
						skipNeeds: len(tc.selectors) > 0 && !tc.includeNeeds,
					})
				})

				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, exectestReleaseNames(cmd.processed(helm)))
			})
		}
	}
}
