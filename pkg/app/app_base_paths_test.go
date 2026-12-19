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
	return loadWithBasesConfiguring(t, files, nil)
}

// loadWithBasesConfiguring is loadWithBases with a hook that may adjust the
// in-memory filesystem, such as registering glob fixtures, before the load.
func loadWithBasesConfiguring(
	t *testing.T, files map[string]string, configure func(*testhelper.TestFs),
) (*state.HelmState, []string) {
	t.Helper()
	fs := testhelper.NewTestFs(files)
	if configure != nil {
		configure(fs)
	}
	core, recorded := observer.New(zapcore.WarnLevel)
	app := &App{
		OverrideHelmBinary:              DefaultHelmBinary,
		OverrideKubeContext:             "default",
		DisableKubeVersionAutoDetection: true,
		Env:                             "default",
		FileOrDir:                       "helmfile.yaml",
		Logger:                          zap.New(core).Sugar(),
	}
	app = injectFs(app, fs)
	expectNoCallsToHelm(app)

	var loaded *state.HelmState
	visit := func(run *Run) (bool, []error) {
		loaded = run.state
		return false, []error{}
	}
	require.NoError(t, app.ForEachState(visit, false, false, SetFilter(true)))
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

func TestBasePaths_DefaultValuesRelativeToTheBase(t *testing.T) {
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
values:
- values/defaults.yaml
- inline: value
`,
		"/path/to/shared/values/defaults.yaml": `greeting: from-default-values
`,
	})

	assert.Equal(t, "from-default-values", st.RenderedValues["greeting"])
	assert.Equal(t, "value", st.RenderedValues["inline"])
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

func TestBasePaths_HelmfilesPathRelativeToTheBase(t *testing.T) {
	// ExpandedHelmfiles replaces the path with what it resolves to, so the
	// entries show where the sub-helmfile was looked up.
	subHelmfile := `
releases:
- name: sub
  chart: stable/sub
`
	tests := []struct {
		name     string
		path     string
		subFile  string
		dirEntry bool
		want     string
		warnings int
	}{
		{
			name:    "file next to the base",
			path:    "sub/helmfile.yaml",
			subFile: "/path/to/shared/sub/helmfile.yaml",
			want:    "/path/to/shared/sub/helmfile.yaml",
		},
		{
			name:     "directory next to the base",
			path:     "subdir",
			subFile:  "/path/to/shared/subdir/helmfile.yaml",
			dirEntry: true,
			want:     "/path/to/shared/subdir",
		},
		{
			name:     "directory with a trailing slash next to the base",
			path:     "subdir/",
			subFile:  "/path/to/shared/subdir/helmfile.yaml",
			dirEntry: true,
			want:     "/path/to/shared/subdir",
		},
		{
			name:     "file only next to the including helmfile",
			path:     "sub/helmfile.yaml",
			subFile:  "/path/to/sub/helmfile.yaml",
			want:     "/path/to/sub/helmfile.yaml",
			warnings: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, warnings := loadWithBasesConfiguring(t, map[string]string{
				"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
---
releases:
- name: main
  chart: stable/main
`,
				"/path/to/shared/base.yaml": "helmfiles:\n- " + tt.path + "\n",
				tt.subFile:                  subHelmfile,
			}, func(fs *testhelper.TestFs) {
				if tt.dirEntry {
					// The in-memory Glob only knows files; a directory entry
					// matches itself, as filepath.Glob does with Lstat.
					fs.GlobFixtures[tt.want] = []string{tt.want}
				}
			})
			require.Len(t, st.Helmfiles, 1)
			assert.Equal(t, tt.want, st.Helmfiles[0].Path)
			found := basePathWarnings(warnings)
			if tt.warnings == 0 {
				assert.Empty(t, found)
				return
			}
			require.Len(t, found, tt.warnings)
			assert.Contains(t, found[0], `"sub/helmfile.yaml"`)
		})
	}
}

func TestBasePaths_MoreReleaseFieldsRelativeToTheBase(t *testing.T) {
	tests := []struct {
		name    string
		release string
		assert  func(t *testing.T, release *state.ReleaseSpec)
	}{
		{
			name: "dependency chart",
			release: `  dependencies:
  - chart: ./lib
    version: 0.1.0
`,
			assert: func(t *testing.T, release *state.ReleaseSpec) {
				require.Len(t, release.Dependencies, 1)
				assert.Equal(t, "./shared/lib", release.Dependencies[0].Chart)
			},
		},
		{
			name: "setString file",
			release: `  setString:
  - name: config
    file: files/config.txt
`,
			assert: func(t *testing.T, release *state.ReleaseSpec) {
				require.Len(t, release.SetStringValues, 1)
				assert.Equal(t, "shared/files/config.txt", release.SetStringValues[0].File)
			},
		},
		{
			name: "strategic merge patches and transformers",
			release: `  strategicMergePatches:
  - patches/smp.yaml
  transformers:
  - patches/tr.yaml
`,
			assert: func(t *testing.T, release *state.ReleaseSpec) {
				assert.Equal(t, []any{"shared/patches/smp.yaml"}, release.StrategicMergePatches)
				assert.Equal(t, []any{"shared/patches/tr.yaml"}, release.Transformers)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, warnings := loadWithBases(t, map[string]string{
				"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
`,
				"/path/to/shared/base.yaml":        "releases:\n- name: app\n  chart: stable/app\n" + tt.release,
				"/path/to/shared/lib/Chart.yaml":   `name: lib`,
				"/path/to/shared/files/config.txt": `config`,
				"/path/to/shared/patches/smp.yaml": `apiVersion: v1`,
				"/path/to/shared/patches/tr.yaml":  `apiVersion: v1`,
			})
			require.Len(t, st.Releases, 1)
			tt.assert(t, &st.Releases[0])
			assert.Empty(t, basePathWarnings(warnings))
		})
	}
}

func TestBasePaths_RebasedChartKeepsReadingAsLocal(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		baseFile string
		chart    string
		chartDir string
		want     string
	}{
		{
			name:     "sibling directory named ..foo",
			base:     "shared/base.yaml",
			baseFile: "/path/to/shared/base.yaml",
			chart:    "../..foo/chart",
			chartDir: "/path/to/..foo/chart",
			want:     "./..foo/chart",
		},
		{
			name:     "base in the parent directory",
			base:     "../base/helmfile.yaml",
			baseFile: "/path/base/helmfile.yaml",
			chart:    "./chart",
			chartDir: "/path/base/chart",
			want:     "../base/chart",
		},
		{
			name:     "base in the parent directory, chart beyond it",
			base:     "../base/helmfile.yaml",
			baseFile: "/path/base/helmfile.yaml",
			chart:    "../../lib/chart",
			chartDir: "/lib/chart",
			want:     "../../lib/chart",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, warnings := loadWithBases(t, map[string]string{
				"/path/to/helmfile.yaml": "bases:\n- " + tt.base + "\n",
				// The base is read from the cleaned path, as filepath.Join does.
				tt.baseFile:                 "releases:\n- name: app\n  chart: " + tt.chart + "\n",
				tt.chartDir + "/Chart.yaml": `name: chart`,
			})
			require.Len(t, st.Releases, 1)
			assert.Equal(t, tt.want, st.Releases[0].Chart)
			assert.Empty(t, basePathWarnings(warnings))
		})
	}
}

func TestBasePaths_PathToTheIncludingDirectoryItselfIsNotASecondCopy(t *testing.T) {
	tests := []struct {
		name  string
		chart string
	}{
		{name: "dot", chart: "."},
		{name: "dot slash", chart: "./"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, warnings := loadWithBases(t, map[string]string{
				"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
`,
				"/path/to/shared/base.yaml": "releases:\n- name: app\n  chart: " + tt.chart + "\n",
			})
			require.Len(t, st.Releases, 1)
			// The chart is the base's directory, inside the directory of the including
			// helmfile; that directory is not a second copy of the chart.
			assert.Equal(t, "./shared", st.Releases[0].Chart)
			assert.Empty(t, basePathWarnings(warnings))
		})
	}
}

func TestBasePaths_ValuesPathPrefixKeepsPathsRelativeToTheIncludingHelmfile(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
`,
		"/path/to/shared/base.yaml": `
releases:
- name: app
  chart: stable/app
  valuesPathPrefix: shared/values/
  values:
  - app.yaml
  secrets:
  - app.yaml
`,
		// What the paths would be rebased to, and where they are read from.
		"/path/to/shared/app.yaml":        `{}`,
		"/path/to/shared/values/app.yaml": `{}`,
	})
	require.Len(t, st.Releases, 1)
	// The prefix is prepended when the files are read.
	assert.Equal(t, []any{"app.yaml"}, st.Releases[0].Values)
	assert.Equal(t, []any{"app.yaml"}, st.Releases[0].Secrets)
	assert.Empty(t, basePathWarnings(warnings))
}

func TestBasePaths_LegacyPathRepeatedInSeveralFieldsWarnsOnce(t *testing.T) {
	st, warnings := loadWithBases(t, map[string]string{
		"/path/to/helmfile.yaml": `
bases:
- shared/base.yaml
`,
		"/path/to/shared/base.yaml": `
releases:
- name: app
  chart: stable/app
  values:
  - values/common.yaml
- name: other
  chart: stable/other
  values:
  - values/common.yaml
`,
		"/path/to/values/common.yaml": `greeting: written-against-the-main-dir
`,
	})
	// Both keep the path as written, read from the including helmfile's directory.
	require.Len(t, st.Releases, 2)
	assert.Equal(t, []any{"values/common.yaml"}, st.Releases[0].Values)
	assert.Equal(t, []any{"values/common.yaml"}, st.Releases[1].Values)
	found := basePathWarnings(warnings)
	require.Len(t, found, 1)
	assert.Contains(t, found[0], `"values/common.yaml" is resolved from`)
	assert.Contains(t, found[0], "shared/base.yaml")
}
