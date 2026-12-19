package app

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	ffs "github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

// TestDiffPassesTemplateArgsToChartify checks that `helmfile diff --template-args`
// reaches the helm template run by chartify, as it does for apply and sync.
// The release uses forceNamespace, so chartify renders it before helm-diff runs.
// The helm binary is a script that answers chartify's `helm version`, records
// the args of its `helm template` run and fails it, which ends the diff there.
func TestDiffPassesTemplateArgsToChartify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake helm binary is a shell script")
	}

	tempDir := t.TempDir()
	argsFile := filepath.Join(tempDir, "template-args")
	fakeHelm := filepath.Join(tempDir, "helm")
	require.NoError(t, os.WriteFile(fakeHelm, []byte(`#!/bin/sh
case "$1" in
version) echo "v3.18.4+g0000000" ;;
template) echo "$*" > "`+argsFile+`"; exit 1 ;;
esac
`), 0755))

	chartDir := filepath.Join(tempDir, "chart")
	require.NoError(t, os.MkdirAll(filepath.Join(chartDir, "templates"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: chart\nversion: 0.1.0\n"), 0644))

	helmfilePath := filepath.Join(tempDir, "helmfile.yaml")
	require.NoError(t, os.WriteFile(helmfilePath, []byte(`
releases:
- name: app
  chart: ./chart
  namespace: default
  forceNamespace: other
`), 0644))

	valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
	require.NoError(t, err)

	app := &App{
		OverrideHelmBinary:              fakeHelm,
		OverrideKubeContext:             "default",
		DisableKubeVersionAutoDetection: true,
		Env:                             "default",
		FileOrDir:                       helmfilePath,
		Logger:                          zap.NewNop().Sugar(),
		fs:                              ffs.DefaultFileSystem(),
		Set:                             map[string]any{},
		helms: map[helmKey]helmexec.Interface{
			createHelmKey(fakeHelm, "default"): &exectest.Helm{
				ChartsMutex:   &sync.Mutex{},
				DiffMutex:     &sync.Mutex{},
				ReleasesMutex: &sync.Mutex{},
			},
		},
		valsRuntime: valsRuntime,
	}

	diffErr := app.Diff(diffConfig{
		concurrency:  1,
		skipDeps:     true,
		templateArgs: "--api-versions helmfile.test/v1",
		logger:       zap.NewNop().Sugar(),
	})
	require.Error(t, diffErr, "the fake helm template run by chartify fails")

	args, err := os.ReadFile(argsFile)
	require.NoError(t, err, "chartify did not run helm template")
	require.Contains(t, string(args), "--api-versions helmfile.test/v1")
}
