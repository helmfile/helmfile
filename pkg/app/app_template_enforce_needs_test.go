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

func TestTemplate_EnforceNeedsAreInstalled(t *testing.T) {
	type testcase struct {
		kubeContext  string
		namespace    string
		selectors    []string
		includeNeeds bool
		helmfile     string
		// wantErr is a substring of the expected error; empty means the command must succeed.
		wantErr string
		// wantTemplated is the list of release names expected to be rendered on success.
		wantTemplated []string
	}

	check := func(t *testing.T, tc testcase) {
		t.Helper()

		var helm = &exectest.Helm{
			DiffMutex:     &sync.Mutex{},
			ChartsMutex:   &sync.Mutex{},
			ReleasesMutex: &sync.Mutex{},
		}

		var tmplErr error
		runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
			t.Helper()

			valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
			require.NoError(t, err)

			app := appWithFs(&App{
				OverrideHelmBinary:              DefaultHelmBinary,
				fs:                              ffs.DefaultFileSystem(),
				OverrideKubeContext:             tc.kubeContext,
				DisableKubeVersionAutoDetection: true,
				Env:                             "default",
				Logger:                          logger,
				helms: map[helmKey]helmexec.Interface{
					createHelmKey("helm", tc.kubeContext): helm,
				},
				valsRuntime: valsRuntime,
				Selectors:   tc.selectors,
			}, map[string]string{"/path/to/helmfile.yaml": tc.helmfile})

			if tc.namespace != "" {
				app.Namespace = tc.namespace
			}

			tmplErr = app.Template(applyConfig{
				// concurrency must be 1 when log output is captured, otherwise the test becomes non-deterministic.
				concurrency:              1,
				logger:                   logger,
				enforceNeedsAreInstalled: true,
				includeNeeds:             tc.includeNeeds,
				// skipNeeds mirrors the `template` CLI default; the enforcement above applies regardless of it.
				skipNeeds: !tc.includeNeeds,
			})
		})

		if tc.wantErr != "" {
			require.ErrorContains(t, tmplErr, tc.wantErr)
			return
		}

		require.NoError(t, tmplErr)
		templated := make([]string, 0, len(helm.Templated))
		for _, r := range helm.Templated {
			templated = append(templated, r.Name)
		}
		require.Equal(t, tc.wantTemplated, templated)
	}

	const plain = `
releases:
- name: disabled
  chart: incubator/raw
  installed: false
- name: app
  chart: incubator/raw
  needs:
  - disabled
`

	const namespaced = `
releases:
- name: disabled
  chart: incubator/raw
  namespace: kube-system
  installed: false
- name: app
  chart: incubator/raw
  namespace: kube-system
  needs:
  - disabled
`

	const appNeedsDisabled = "Release app has a transitive dependency disabled marked as installed=false"

	t.Run("no namespace and no kube context", func(t *testing.T) {
		check(t, testcase{
			helmfile: plain,
			wantErr:  appNeedsDisabled,
		})
	})

	t.Run("releases have a namespace", func(t *testing.T) {
		check(t, testcase{
			helmfile: namespaced,
			wantErr:  appNeedsDisabled,
		})
	})

	t.Run("need written as namespace/name", func(t *testing.T) {
		check(t, testcase{
			helmfile: `
releases:
- name: disabled
  chart: incubator/raw
  namespace: kube-system
  installed: false
- name: app
  chart: incubator/raw
  needs:
  - kube-system/disabled
`,
			wantErr: appNeedsDisabled,
		})
	})

	t.Run("kube context set", func(t *testing.T) {
		check(t, testcase{
			kubeContext: "default",
			helmfile:    plain,
			wantErr:     appNeedsDisabled,
		})
	})

	t.Run("kube context and namespace set", func(t *testing.T) {
		check(t, testcase{
			kubeContext: "default",
			helmfile:    namespaced,
			wantErr:     appNeedsDisabled,
		})
	})

	t.Run("namespace override", func(t *testing.T) {
		check(t, testcase{
			namespace: "override-ns",
			helmfile:  plain,
			wantErr:   appNeedsDisabled,
		})
	})

	t.Run("transitive need with namespace", func(t *testing.T) {
		check(t, testcase{
			helmfile: `
releases:
- name: disabled
  chart: incubator/raw
  namespace: kube-system
  installed: false
- name: mid
  chart: incubator/raw
  namespace: kube-system
  needs:
  - disabled
- name: app
  chart: incubator/raw
  namespace: kube-system
  needs:
  - mid
`,
			wantErr: "Release mid has a transitive dependency disabled marked as installed=false",
		})
	})

	t.Run("selected release with include-needs", func(t *testing.T) {
		check(t, testcase{
			selectors:    []string{"name=app"},
			includeNeeds: true,
			helmfile:     namespaced,
			wantErr:      appNeedsDisabled,
		})
	})

	t.Run("same name in different namespaces is not conflated", func(t *testing.T) {
		check(t, testcase{
			// Only top is rendered, so a(ns1) and a(ns2) are only reached through top's traversal.
			// Visiting a(ns2) via ns2/x must not mark a(ns1) as visited, otherwise the needs of
			// a(ns1), and therefore the disabled release it needs, are never examined.
			selectors: []string{"name=top"},
			helmfile: `
releases:
- name: disabled
  chart: incubator/raw
  namespace: ns1
  installed: false
- name: a
  chart: incubator/raw
  namespace: ns1
  needs:
  - disabled
- name: a
  chart: incubator/raw
  namespace: ns2
- name: x
  chart: incubator/raw
  namespace: ns2
  needs:
  - a
- name: y
  chart: incubator/raw
  namespace: ns1
  needs:
  - a
- name: top
  chart: incubator/raw
  needs:
  - ns2/x
  - ns1/y
`,
			wantErr: "Release a has a transitive dependency disabled marked as installed=false",
		})
	})

	t.Run("need on an installed release sharing a name with a disabled one", func(t *testing.T) {
		check(t, testcase{
			helmfile: `
releases:
- name: db
  chart: incubator/raw
  namespace: ns2
  installed: false
- name: db
  chart: incubator/raw
  namespace: ns1
- name: app
  chart: incubator/raw
  namespace: ns1
  needs:
  - db
`,
			wantTemplated: []string{"db", "app"},
		})
	})
}

func TestSyncAndApply_EnforceNeedsAreInstalled(t *testing.T) {
	for name, run := range map[string]func(*App, applyConfig) error{
		"sync":  func(app *App, c applyConfig) error { return app.Sync(c) },
		"apply": func(app *App, c applyConfig) error { return app.Apply(c) },
	} {
		t.Run(name, func(t *testing.T) {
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
			}, map[string]string{"/path/to/helmfile.yaml": `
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
`})

			err = run(app, applyConfig{
				concurrency:              1,
				logger:                   app.Logger,
				skipNeeds:                true,
				enforceNeedsAreInstalled: true,
			})
			require.ErrorContains(t, err, "Release app has a transitive dependency disabled marked as installed=false")
			require.Empty(t, helm.Releases)
			require.Empty(t, helm.Deleted)
		})
	}
}
