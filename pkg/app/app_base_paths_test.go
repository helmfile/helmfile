package app

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/helmfile/helmfile/pkg/state"
	"github.com/helmfile/helmfile/pkg/testhelper"
)

// loadWithBases loads /path/to/helmfile.yaml and returns its state and the
// warnings logged while loading it.
func loadWithBases(t *testing.T, files map[string]string) (*state.HelmState, []string) {
	t.Helper()
	core, recorded := observer.New(zapcore.WarnLevel)
	app := &App{
		OverrideHelmBinary:              DefaultHelmBinary,
		OverrideKubeContext:             "default",
		DisableKubeVersionAutoDetection: true,
		Env:                             "default",
		FileOrDir:                       "helmfile.yaml",
		Logger:                          zap.New(core).Sugar(),
	}
	app = injectFs(app, testhelper.NewTestFs(files))
	expectNoCallsToHelm(app)

	var loaded *state.HelmState
	visit := func(run *Run) (bool, []error) {
		loaded = run.state
		return false, []error{}
	}
	require.NoError(t, app.ForEachState(visit, false, SetFilter(true)))
	require.NotNil(t, loaded)

	var warnings []string
	for _, e := range recorded.All() {
		warnings = append(warnings, e.Message)
	}
	return loaded, warnings
}

func basePathWarnings(warnings []string) []string {
	var found []string
	for _, w := range warnings {
		if strings.Contains(w, "the directory of the helmfile that includes this base") {
			found = append(found, w)
		}
	}
	return found
}

func TestBasePaths_EnvironmentValuesRelativeToTheBase(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
---
releases:
- name: main
  chart: stable/main
`,
		"/path/to/shared/base.yaml": `
environments:
  default:
    values:
    - values/common.yaml
`,
		"/path/to/shared/values/common.yaml": `greeting: from-base-dir
`,
	})

	assert.Equal(t, "from-base-dir", st.RenderedValues["greeting"])
	assert.Empty(t, basePathWarnings(warnings))
}

func TestBasePaths_LegacyPathRelativeToTheIncludingHelmfileWarns(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
---
releases:
- name: main
  chart: stable/main
`,
		"/path/to/shared/base.yaml": `
environments:
  default:
    values:
    - shared/values/common.yaml
`,
		"/path/to/shared/values/common.yaml": `greeting: written-against-the-main-dir
`,
	})

	assert.Equal(t, "written-against-the-main-dir", st.RenderedValues["greeting"])
	found := basePathWarnings(warnings)
	require.Len(t, found, 1)
	assert.Contains(t, found[0], `"shared/values/common.yaml"`)
	assert.Contains(t, found[0], "shared/base.yaml")
}

func TestBasePaths_SameDirectoryBaseIsUnchanged(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- base.yaml
`,
		"/path/to/base.yaml": `
environments:
  default:
    values:
    - values/common.yaml
---
releases:
- name: app
  chart: ./chart
  values:
  - values/app.yaml
`,
		"/path/to/values/common.yaml": `greeting: same-dir
`,
		"/path/to/values/app.yaml":  `{}`,
		"/path/to/chart/Chart.yaml": `name: chart`,
	})

	assert.Equal(t, "same-dir", st.RenderedValues["greeting"])
	require.Len(t, st.Releases, 1)
	assert.Equal(t, "./chart", st.Releases[0].Chart)
	assert.Equal(t, []any{"values/app.yaml"}, st.Releases[0].Values)
	assert.Empty(t, basePathWarnings(warnings))
}

func TestBasePaths_GlobRelativeToTheBase(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
---
releases:
- name: main
  chart: stable/main
`,
		"/path/to/shared/base.yaml": `
environments:
  default:
    values:
    - values/*.yaml
`,
		"/path/to/shared/values/a.yaml": `a: 1
`,
		"/path/to/shared/values/b.yaml": `b: 2
`,
	})

	assert.EqualValues(t, 1, st.RenderedValues["a"])
	assert.EqualValues(t, 2, st.RenderedValues["b"])
	assert.Empty(t, basePathWarnings(warnings))
}

func TestBasePaths_ReleaseFieldsRelativeToTheBase(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
`,
		"/path/to/shared/base.yaml": `
releases:
- name: app
  chart: ./chart
  values:
  - values/app.yaml
  - inline: value
  secrets:
  - secrets/app.yaml
  set:
  - name: config
    file: files/config.txt
  jsonPatches:
  - patches/patch.yaml
- name: remote
  chart: stable/nginx
`,
		"/path/to/shared/chart/Chart.yaml":   `name: chart`,
		"/path/to/shared/values/app.yaml":    `{}`,
		"/path/to/shared/secrets/app.yaml":   `{}`,
		"/path/to/shared/files/config.txt":   `x`,
		"/path/to/shared/patches/patch.yaml": `[]`,
	})

	require.Len(t, st.Releases, 2)
	app := st.Releases[0]
	assert.Equal(t, "./shared/chart", app.Chart)
	assert.Equal(t, []any{"shared/values/app.yaml", map[string]any{"inline": "value"}}, app.Values)
	assert.Equal(t, []any{"shared/secrets/app.yaml"}, app.Secrets)
	assert.Equal(t, "shared/files/config.txt", app.SetValues[0].File)
	assert.Equal(t, []any{"shared/patches/patch.yaml"}, app.JSONPatches)
	// A repository chart is not a path.
	assert.Equal(t, "stable/nginx", st.Releases[1].Chart)
	assert.Empty(t, basePathWarnings(warnings))
}

func TestBasePaths_ReleaseTemplateRelativeToTheBase(t *testing.T) {
	st, _ := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/templates.yaml
---
releases:
- name: app
  chart: stable/app
  inherit:
  - template: default
`,
		"/path/to/shared/templates.yaml": `
templates:
  default:
    values:
    - values/default.yaml
`,
		"/path/to/shared/values/default.yaml": `{}`,
	})

	require.Len(t, st.Releases, 1)
	assert.Equal(t, []any{"shared/values/default.yaml"}, st.Releases[0].Values)
}

func TestBasePaths_BaseRelativePathWinsOverTheIncludingDirectory(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
---
releases:
- name: main
  chart: stable/main
`,
		"/path/to/shared/base.yaml": `
environments:
  default:
    values:
    - values/common.yaml
`,
		"/path/to/shared/values/common.yaml": `greeting: from-base-dir
`,
		"/path/to/values/common.yaml": `greeting: from-main-dir
`,
	})

	assert.Equal(t, "from-base-dir", st.RenderedValues["greeting"])
	// The including directory's file used to win, so the change is reported.
	found := basePathWarnings(warnings)
	require.Len(t, found, 1)
	assert.Contains(t, found[0], `"values/common.yaml" exists both next to this base`)
}
