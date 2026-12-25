package state

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
)

// With several files in helmfile.d, the working directory is not the directory
// of the state file, so local charts have to be found from the latter.
func TestLocalChartIsFoundFromStateFileDirectory(t *testing.T) {
	dir := t.TempDir()
	chartDir := filepath.Join(dir, "charts", "app")
	// "stable/app" is also a directory, but "stable" is a declared repository.
	for _, d := range []string{chartDir, filepath.Join(dir, "stable", "app")} {
		require.NoError(t, os.MkdirAll(d, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(d, "Chart.yaml"),
			[]byte("apiVersion: v2\nname: app\nversion: 0.1.0\n"), 0o644))
	}

	tests := []struct {
		name  string
		chart string
		want  string
		built []string
	}{
		{name: "with ./", chart: "./charts/app", want: chartDir, built: []string{chartDir}},
		{name: "without ./", chart: "charts/app", want: chartDir, built: []string{chartDir}},
		{name: "no such directory", chart: "incubator/app", want: "incubator/app"},
		{name: "declared repository", chart: "stable/app", want: "stable/app"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := fmt.Sprintf("repositories:\n- name: stable\n  url: https://example.com\n"+
				"releases:\n- name: app\n  chart: %s\n", tt.chart)
			st, err := createFromYaml([]byte(content), filepath.Join(dir, "helmfile.yaml"), DefaultEnv, zap.NewNop().Sugar())
			require.NoError(t, err)
			st.valsRuntime = valsRuntime
			st.RenderedValues = map[string]any{}

			helm := &exectest.Helm{Helm3: true, ChartsMutex: &sync.Mutex{}}
			charts, _, errs := st.PrepareCharts(helm, t.TempDir(), 1, "template", ChartPrepareOptions{SkipResolve: true})
			require.Empty(t, errs)
			assert.Equal(t, tt.want, charts[PrepareChartKey{Name: "app"}])
			// Dependencies are built for local charts only.
			assert.Equal(t, tt.built, helm.Charts)

			release := &ReleaseSpec{Name: "app", Chart: "stable/app", Dependencies: []Dependency{{Chart: tt.chart}}}
			chartification, clean, err := st.PrepareChartify(helm, release, release.Chart, 0)
			require.NoError(t, err)
			defer clean()
			require.Len(t, chartification.Opts.AdhocChartDependencies, 1)
			assert.Equal(t, tt.want, chartification.Opts.AdhocChartDependencies[0].Chart)
		})
	}
}

// forceNamespace makes chartify process the chart. It needs the directory too,
// as it pulls what is not one from a repository.
func TestLocalChartWithoutDotSlashIsChartified(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not found on PATH, skipping")
	}

	dir := t.TempDir()
	chartDir := filepath.Join(dir, "charts", "app")
	require.NoError(t, os.MkdirAll(chartDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"),
		[]byte("apiVersion: v2\nname: app\nversion: 0.1.0\n"), 0o644))

	content := "releases:\n- name: app\n  chart: charts/app\n  forceNamespace: ns\n"
	st, err := createFromYaml([]byte(content), filepath.Join(dir, "helmfile.yaml"), DefaultEnv, zap.NewNop().Sugar())
	require.NoError(t, err)
	st.valsRuntime = valsRuntime
	st.RenderedValues = map[string]any{}

	helm := &exectest.Helm{Helm3: true, ChartsMutex: &sync.Mutex{}}
	charts, _, errs := st.PrepareCharts(helm, t.TempDir(), 1, "template", ChartPrepareOptions{SkipResolve: true})
	t.Cleanup(st.CleanupChartifyTempDirs)
	require.Empty(t, errs)
	// The release must run on the chartified chart, not on the source directory.
	assert.NotEqual(t, chartDir, charts[PrepareChartKey{Name: "app"}])
}

// A directory that only holds values is not a chart. A kustomization is built as one.
func TestValuesDirectoryIsNotTakenForAChart(t *testing.T) {
	dir := t.TempDir()
	chartDir := filepath.Join(dir, "myrepo", "app")
	require.NoError(t, os.MkdirAll(chartDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("# defaults\n"), 0o644))

	st, err := createFromYaml([]byte("releases:\n- name: app\n  chart: myrepo/app\n"),
		filepath.Join(dir, "helmfile.yaml"), DefaultEnv, zap.NewNop().Sugar())
	require.NoError(t, err)
	assert.Equal(t, "myrepo/app", st.resolveLocalChart("myrepo/app"))

	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "kustomization.yaml"), []byte("resources: []\n"), 0o644))
	assert.Equal(t, chartDir, st.resolveLocalChart("myrepo/app"))
}
