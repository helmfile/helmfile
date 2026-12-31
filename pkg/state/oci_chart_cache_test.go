package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/envvar"
	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
)

// pullRefHelm writes the reference it is asked to pull into the chart, so that
// a test can tell which chart a path holds.
type pullRefHelm struct {
	*exectest.Helm
}

func (h *pullRefHelm) ChartPull(chart string, path string, _ ...string) error {
	dir := filepath.Join(path, "app")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("description: "+chart+"\n"), 0644)
}

// TestGetOCIChart_CacheTellsChartsApart checks that a release never gets a
// different chart that an earlier release or helmfile run left in the shared cache.
func TestGetOCIChart_CacheTellsChartsApart(t *testing.T) {
	type source struct {
		repoURL string
		version string
		want    string
	}
	tests := []struct {
		name          string
		first, second source
	}{
		{
			name:   "same repository name for different registries",
			first:  source{"dev.example.com/charts", "1.0.0", "dev.example.com/charts/app:1.0.0"},
			second: source{"prod.example.com/charts", "1.0.0", "prod.example.com/charts/app:1.0.0"},
		},
		{
			name:   "same version with different digests",
			first:  source{"example.com/charts", "1.0.0@sha256:aaa", "example.com/charts/app@sha256:aaa"},
			second: source{"example.com/charts", "1.0.0@sha256:bbb", "example.com/charts/app@sha256:bbb"},
		},
		{
			name:   "different digests without a version",
			first:  source{"example.com/charts", "@sha256:aaa", "example.com/charts/app@sha256:aaa"},
			second: source{"example.com/charts", "@sha256:bbb", "example.com/charts/app@sha256:bbb"},
		},
	}

	for _, tt := range tests {
		for _, newProcess := range []bool{false, true} {
			name := tt.name + " in one run"
			if newProcess {
				name = tt.name + " in separate runs"
			}
			t.Run(name, func(t *testing.T) {
				resetChartCacheForTest()
				t.Setenv(envvar.CacheHome, t.TempDir())

				for i, src := range []source{tt.first, tt.second} {
					if i > 0 && newProcess {
						resetChartCacheForTest()
					}
					st := &HelmState{
						Repositories: []RepositorySpec{{Name: "internal", URL: src.repoURL, OCI: true}},
						logger:       zap.NewNop().Sugar(),
						fs:           filesystem.DefaultFileSystem(),
					}
					release := &ReleaseSpec{Name: "app", Chart: "internal/app", Version: src.version}

					path, err := st.getOCIChart(release, "", &pullRefHelm{&exectest.Helm{Helm3: true}}, ChartPrepareOptions{})
					require.NoError(t, err)

					chartYaml, err := os.ReadFile(filepath.Join(*path, "Chart.yaml"))
					require.NoError(t, err)
					require.Equal(t, "description: "+src.want+"\n", string(chartYaml))
				}
			})
		}
	}
}
