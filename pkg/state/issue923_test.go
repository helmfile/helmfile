package state

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
)

// cleanupLeakedChartDirs removes chart directories and lock files that
// PrepareCharts may leak into the CWD when OutputDirTemplate does not include
// {{ .OutputDir }}. This is a safety net; the proper fix is to always
// include {{ .OutputDir }}.
func cleanupLeakedChartDirs(t *testing.T, dirs ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.RemoveAll(d)
			_ = os.Remove(d + ".lock")
		}
	})
}

// TestIssue923_OCIChartPreparedForNeededRelease verifies that OCI charts are
// prepared (pulled) for releases that are included via --include-needs.
// See https://github.com/helmfile/helmfile/issues/923
func TestIssue923_OCIChartPreparedForNeededRelease(t *testing.T) {
	resetChartCacheForTest()
	cleanupLeakedChartDirs(t, "argocd", "argocd-secrets")
	helmfileContent := []byte(`
repositories:
  - name: huma
    url: ghcr.io/huma-engineering/helm-charts
    oci: true
  - name: argo
    url: https://argoproj.github.io/argo-helm

releases:
  - name: argocd
    namespace: argocd
    chart: argo/argo-cd
    labels:
      app: argocd
    needs:
      - argocd/argocd-secrets
    version: ~5.37.1

  - name: argocd-secrets
    namespace: argocd
    chart: huma/external-secret-resources
    labels:
      app: secrets
    version: ~0.1.0
`)

	logger := zap.NewExample().Sugar()

	st, err := createFromYaml(helmfileContent, "example/path/to/helmfile.yaml", DefaultEnv, logger)
	require.NoError(t, err)

	// Simulate: helmfile -l app=argocd --include-needs
	st.Selectors = []string{"app=argocd"}

	tempDir := t.TempDir()

	helm := &exectest.Helm{
		Helm3:       true,
		ChartsMutex: &sync.Mutex{},
	}

	// PrepareCharts uses opts.IncludeNeeds / opts.IncludeTransitiveNeeds to determine
	// which releases to prepare charts for. With --include-needs only the direct
	// needs are included (IncludeNeeds=true), matching what the app layer passes
	// for c.IncludeNeeds() and c.IncludeTransitiveNeeds().
	// OutputDirTemplate includes .OutputDir so charts go into tempDir (auto-cleaned
	// by t.TempDir), not the global cache or CWD.
	opts := ChartPrepareOptions{
		SkipResolve:            true,
		IncludeNeeds:           true,
		IncludeTransitiveNeeds: false,
		Concurrency:            1,
		OutputDirTemplate:      "{{ .OutputDir }}/{{ .Release.Name }}",
	}

	releaseToChart, _, errs := st.PrepareCharts(helm, tempDir, 1, "apply", opts)
	require.Empty(t, errs, "PrepareCharts should not return errors")

	// Verify both releases have prepared charts
	assert.Contains(t, releaseToChart, PrepareChartKey{Name: "argocd", Namespace: "argocd"},
		"argocd chart should be prepared")
	assert.Contains(t, releaseToChart, PrepareChartKey{Name: "argocd-secrets", Namespace: "argocd"},
		"argocd-secrets (needed OCI chart) should be prepared")

	// The OCI chart path should be a local path (pulled by ChartPull), not the
	// remote chart name. This confirms the OCI chart was actually prepared.
	chartPath := releaseToChart[PrepareChartKey{Name: "argocd-secrets", Namespace: "argocd"}]
	assert.NotEqual(t, "huma/external-secret-resources", chartPath,
		"argocd-secrets chart path should be a local path (pulled), not the remote chart name")
}

// TestIssue923_OCIChartNotPreparedWithoutIncludeNeeds verifies that without
// --include-needs, the OCI chart for the needed release is NOT prepared.
func TestIssue923_OCIChartNotPreparedWithoutIncludeNeeds(t *testing.T) {
	resetChartCacheForTest()
	cleanupLeakedChartDirs(t, "argocd", "argocd-secrets")
	helmfileContent := []byte(`
repositories:
  - name: huma
    url: ghcr.io/huma-engineering/helm-charts
    oci: true

releases:
  - name: argocd
    namespace: argocd
    chart: argo/argo-cd
    labels:
      app: argocd
    needs:
      - argocd/argocd-secrets

  - name: argocd-secrets
    namespace: argocd
    chart: huma/external-secret-resources
    labels:
      app: secrets
    version: ~0.1.0
`)

	logger := zap.NewExample().Sugar()

	st, err := createFromYaml(helmfileContent, "example/path/to/helmfile.yaml", DefaultEnv, logger)
	require.NoError(t, err)

	// Simulate: helmfile -l app=argocd (without --include-needs)
	st.Selectors = []string{"app=argocd"}

	tempDir := t.TempDir()

	helm := &exectest.Helm{
		Helm3:       true,
		ChartsMutex: &sync.Mutex{},
	}

	opts := ChartPrepareOptions{
		SkipResolve:            true,
		IncludeNeeds:           false,
		IncludeTransitiveNeeds: false,
		Concurrency:            1,
		OutputDirTemplate:      "{{ .OutputDir }}/{{ .Release.Name }}",
	}

	releaseToChart, _, errs := st.PrepareCharts(helm, tempDir, 1, "apply", opts)
	require.Empty(t, errs)

	// argocd-secrets should NOT have a prepared chart
	assert.NotContains(t, releaseToChart, PrepareChartKey{Name: "argocd-secrets", Namespace: "argocd"},
		"argocd-secrets chart should NOT be prepared without --include-needs")
	assert.Empty(t, helm.PulledCharts,
		"ChartPull should NOT have been called without --include-needs")
}

// TestIssue923_GetSelectedReleasesWithNeeds verifies the selection logic
// that PrepareCharts depends on.
func TestIssue923_GetSelectedReleasesWithNeeds(t *testing.T) {
	helmfileContent := []byte(`
repositories:
  - name: huma
    url: ghcr.io/huma-engineering/helm-charts
    oci: true

releases:
  - name: argocd
    namespace: argocd
    chart: argo/argo-cd
    labels:
      app: argocd
    needs:
      - argocd/argocd-secrets

  - name: argocd-secrets
    namespace: argocd
    chart: huma/external-secret-resources
    labels:
      app: secrets
`)

	logger := zap.NewExample().Sugar()
	st, err := createFromYaml(helmfileContent, filepath.Join("example", "path", "to", "helmfile.yaml"), DefaultEnv, logger)
	require.NoError(t, err)

	st.Selectors = []string{"app=argocd"}

	// With --include-needs (includeNeeds=true, includeTransitiveNeeds=false):
	// argocd-secrets is a direct need of argocd, so it is selected.
	selected, err := st.GetSelectedReleases(true, false)
	require.NoError(t, err)

	names := make([]string, len(selected))
	for i, r := range selected {
		names[i] = r.Name
	}
	assert.Contains(t, names, "argocd", "selected releases should include argocd")
	assert.Contains(t, names, "argocd-secrets", "selected releases should include the needed release argocd-secrets")

	// Without --include-needs (includeNeeds=false, includeTransitiveNeeds=false)
	selectedFalse, err := st.GetSelectedReleases(false, false)
	require.NoError(t, err)

	namesFalse := make([]string, len(selectedFalse))
	for i, r := range selectedFalse {
		namesFalse[i] = r.Name
	}
	assert.Contains(t, namesFalse, "argocd")
	assert.NotContains(t, namesFalse, "argocd-secrets",
		"needed release should NOT be selected without --include-needs")
}
