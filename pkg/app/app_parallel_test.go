package app

import (
	"bytes"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	ffs "github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/testhelper"
	"github.com/helmfile/helmfile/pkg/testutil"
)

// TestParallelProcessingDeterministicOutput verifies that ListReleases produces
// consistent sorted output even with parallel processing of multiple helmfile.d files
func TestParallelProcessingDeterministicOutput(t *testing.T) {
	files := map[string]string{
		"/path/to/helmfile.d/z-last.yaml": `
releases:
- name: zulu-release
  chart: stable/chart-z
  namespace: ns-z
`,
		"/path/to/helmfile.d/a-first.yaml": `
releases:
- name: alpha-release
  chart: stable/chart-a
  namespace: ns-a
`,
		"/path/to/helmfile.d/m-middle.yaml": `
releases:
- name: mike-release
  chart: stable/chart-m
  namespace: ns-m
`,
	}

	// Run ListReleases multiple times to verify consistent ordering
	var outputs []string
	for i := range 5 {
		var buffer bytes.Buffer
		syncWriter := testhelper.NewSyncWriter(&buffer)
		logger := helmexec.NewLogger(syncWriter, "debug")

		valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
		if err != nil {
			t.Fatalf("unexpected error creating vals runtime: %v", err)
		}

		app := appWithFs(&App{
			OverrideHelmBinary:              DefaultHelmBinary,
			fs:                              ffs.DefaultFileSystem(),
			OverrideKubeContext:             "default",
			DisableKubeVersionAutoDetection: true,
			Env:                             "default",
			Logger:                          logger,
			valsRuntime:                     valsRuntime,
			FileOrDir:                       "/path/to/helmfile.d",
		}, files)

		expectNoCallsToHelm(app)

		err = app.ListReleases(configImpl{
			skipCharts: false,
			output:     "table",
		})

		if err != nil {
			t.Fatalf("unexpected error on iteration %d: %v", i, err)
		}

		outputs = append(outputs, buffer.String())
	}

	// Verify all outputs are identical (deterministic)
	firstOutput := outputs[0]
	for i, output := range outputs[1:] {
		if output != firstOutput {
			t.Errorf("output %d differs from first output (non-deterministic ordering)", i+1)
			t.Logf("First output:\n%s", firstOutput)
			t.Logf("Output %d:\n%s", i+1, output)
		}
	}
}

// TestMultipleHelmfileDFiles verifies that all files in helmfile.d are processed
func TestMultipleHelmfileDFiles(t *testing.T) {
	files := map[string]string{
		"/path/to/helmfile.d/001-app.yaml": `
releases:
- name: app1
  chart: stable/app1
  namespace: default
`,
		"/path/to/helmfile.d/002-db.yaml": `
releases:
- name: db1
  chart: stable/postgresql
  namespace: default
`,
		"/path/to/helmfile.d/003-cache.yaml": `
releases:
- name: cache1
  chart: stable/redis
  namespace: default
`,
	}

	var buffer bytes.Buffer
	syncWriter := testhelper.NewSyncWriter(&buffer)
	logger := helmexec.NewLogger(syncWriter, "debug")

	valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
	if err != nil {
		t.Fatalf("unexpected error creating vals runtime: %v", err)
	}

	app := appWithFs(&App{
		OverrideHelmBinary:              DefaultHelmBinary,
		fs:                              ffs.DefaultFileSystem(),
		OverrideKubeContext:             "default",
		DisableKubeVersionAutoDetection: true,
		Env:                             "default",
		Logger:                          logger,
		valsRuntime:                     valsRuntime,
		FileOrDir:                       "/path/to/helmfile.d",
	}, files)

	expectNoCallsToHelm(app)

	// Capture stdout since ListReleases outputs to stdout
	out, err := testutil.CaptureStdout(func() {
		err := app.ListReleases(configImpl{
			skipCharts: false,
			output:     "json",
		})
		if err != nil {
			t.Logf("ListReleases error: %v", err)
		}
	})

	if err != nil {
		t.Fatalf("unexpected error capturing output: %v", err)
	}

	// Verify all three releases are present in output (JSON format)
	if !bytes.Contains([]byte(out), []byte("app1")) {
		t.Errorf("app1 release not found in output:\n%s", out)
	}
	if !bytes.Contains([]byte(out), []byte("db1")) {
		t.Errorf("db1 release not found in output:\n%s", out)
	}
	if !bytes.Contains([]byte(out), []byte("cache1")) {
		t.Errorf("cache1 release not found in output:\n%s", out)
	}
}

// runWithParallelHelmfiles runs do against an App reading the helmfile.d
// files, which ForEachState visits on one goroutine per file. Run the tests
// using it with -race to catch unsynchronized writes to the results that the
// per-file callbacks gather.
func runWithParallelHelmfiles(t *testing.T, helm helmexec.Interface, files map[string]string, do func(app *App)) {
	t.Helper()

	runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
		t.Helper()

		valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
		require.NoError(t, err)

		app := appWithFs(&App{
			OverrideHelmBinary:              DefaultHelmBinary,
			fs:                              ffs.DefaultFileSystem(),
			OverrideKubeContext:             "default",
			DisableKubeVersionAutoDetection: true,
			Env:                             "default",
			Logger:                          logger,
			helms: map[helmKey]helmexec.Interface{
				createHelmKey("helm", "default"): helm,
			},
			valsRuntime: valsRuntime,
			FileOrDir:   "/path/to/helmfile.d",
		}, files)

		do(app)
	})
}

// parallelHelmfiles returns the files of a helmfile.d directory holding
// numFiles state files, each with a single release, along with the names of
// those releases. The release of the i-th file is named app<i><nameSuffix> and
// backed by the local chart charts/<name>; extra holds the indented YAML
// lines appended to its spec.
func parallelHelmfiles(numFiles int, nameSuffix, extra string) (map[string]string, []string) {
	files := make(map[string]string, numFiles)
	names := make([]string, 0, numFiles)
	for i := range numFiles {
		name := fmt.Sprintf("app%d%s", i, nameSuffix)
		names = append(names, name)
		files[fmt.Sprintf("/path/to/helmfile.d/%02d.yaml", i)] = fmt.Sprintf("releases:\n- name: %s\n  chart: charts/%s\n%s", name, name, extra)
	}
	return files, names
}

// TestDiffDetailedExitcodeWithParallelHelmfiles diffs a helmfile.d directory,
// whose files are processed concurrently, and checks that the changes found
// in every file are reported.
func TestDiffDetailedExitcodeWithParallelHelmfiles(t *testing.T) {
	const numFiles = 8

	files, names := parallelHelmfiles(numFiles, "", "")
	diffs := map[exectest.DiffKey]error{}
	for _, name := range names {
		diffs[exectest.DiffKey{Name: name, Chart: "charts/" + name, Flags: "--kube-context default --reset-values --detailed-exitcode"}] = helmexec.ExitError{Code: 2}
	}

	helm := &exectest.Helm{
		FailOnUnexpectedDiff: true,
		Diffs:                diffs,
		DiffMutex:            &sync.Mutex{},
		ChartsMutex:          &sync.Mutex{},
		ReleasesMutex:        &sync.Mutex{},
	}

	runWithParallelHelmfiles(t, helm, files, func(app *App) {
		diffErr := app.Diff(diffConfig{
			concurrency:      1,
			detailedExitcode: true,
		})

		require.Error(t, diffErr)
		require.Equal(t, "Identified at least one change", diffErr.Error())
		require.Equal(t, 2, diffErr.(*Error).Code())
		require.Len(t, helm.Diffed, numFiles)
	})
}

// TestDeferredErrorsWithParallelHelmfiles runs lint and unittest against a
// helmfile.d directory, whose files are processed concurrently, and checks
// that the failures reported by every file are collected.
func TestDeferredErrorsWithParallelHelmfiles(t *testing.T) {
	const numFiles = 8

	tests := []struct {
		name  string
		extra string
		run   func(app *App) error
	}{
		{
			name: "lint",
			run: func(app *App) error {
				return app.Lint(applyConfig{concurrency: 1})
			},
		},
		{
			name:  "unittest",
			extra: "  unitTests:\n  - tests/*_test.yaml\n",
			run: func(app *App) error {
				return app.Unittest(applyConfig{concurrency: 1})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The fake helm fails lint and unittest with an exit error for
			// every release whose name contains "exiterror".
			helm := &exectest.Helm{}
			files, _ := parallelHelmfiles(numFiles, "-exiterror", tt.extra)

			runWithParallelHelmfiles(t, helm, files, func(app *App) {
				err := tt.run(app)

				var multiErr *MultiError
				require.ErrorAs(t, err, &multiErr)
				require.Len(t, multiErr.Errors, numFiles)
				for _, err := range multiErr.Errors {
					require.Equal(t, helmexec.ExitError{Code: 1}, err)
				}
			})
		})
	}
}

// cloningHelm is an exectest fake that supports helmexec.Cloner like the real
// executor does. Clone hands out a copy with extra args of its own, so a test
// can tell whether the Runs share an executor: on a shared one, the extra args
// set by the last Run overwrite those of the others.
type cloningHelm struct {
	*exectest.Helm

	// extraArgs is written by the Run working with this executor only.
	extraArgs []string

	// clones is guarded by mu; only the executor handed to the App is cloned.
	mu     sync.Mutex
	clones []*cloningHelm
}

func (h *cloningHelm) Clone() helmexec.Interface {
	clone := &cloningHelm{Helm: h.Helm}
	h.mu.Lock()
	h.clones = append(h.clones, clone)
	h.mu.Unlock()
	return clone
}

func (h *cloningHelm) SetExtraArgs(args ...string) {
	h.extraArgs = args
}

// TestForEachStateGivesEachRunItsOwnHelmExecutor checks that the Runs of the
// concurrently processed state files don't share an executor: the settings a
// Run applies to its executor must not be visible to the other Runs.
func TestForEachStateGivesEachRunItsOwnHelmExecutor(t *testing.T) {
	const numFiles = 3
	files, _ := parallelHelmfiles(numFiles, "", "")
	helm := &cloningHelm{Helm: &exectest.Helm{}}

	runWithParallelHelmfiles(t, helm, files, func(app *App) {
		require.NoError(t, app.ForEachState(func(run *Run) (bool, []error) {
			// Each Run tags its executor with its own state file.
			run.helm.SetExtraArgs(filepath.Base(run.state.FilePath))
			return true, nil
		}, false, false))

		helm.mu.Lock()
		defer helm.mu.Unlock()
		require.Len(t, helm.clones, numFiles)
		seen := map[string]bool{}
		for _, clone := range helm.clones {
			require.Len(t, clone.extraArgs, 1)
			seen[clone.extraArgs[0]] = true
		}
		for path := range files {
			require.True(t, seen[filepath.Base(path)], "no Run kept the extra args set for %s", path)
		}
	})
}

// sequentialProbeHelm records, from within TemplateRelease, whether the App is
// processing its state files one after another.
type sequentialProbeHelm struct {
	*exectest.Helm

	app *App
	mu  sync.Mutex
	// sequential holds the value of app.SequentialHelmfiles observed by each
	// TemplateRelease call, in call order.
	sequential []bool
}

func (h *sequentialProbeHelm) TemplateRelease(name, chart string, flags ...string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sequential = append(h.sequential, h.app.SequentialHelmfiles)
	return nil
}

// TestTemplateProcessesStatesSequentiallyWhenWritingToStdout checks that
// `helmfile template` processes the state files one after another unless the
// manifests are written to an output directory, so that the blocks of the
// releases reach stdout in file order and well-formed.
func TestTemplateProcessesStatesSequentiallyWhenWritingToStdout(t *testing.T) {
	const numFiles = 3
	files, names := parallelHelmfiles(numFiles, "", "")

	tests := []struct {
		name              string
		outputDir         func(t *testing.T) string
		outputDirTemplate string
		wantSequential    bool
	}{
		{name: "stdout", wantSequential: true},
		{name: "output dir", outputDir: func(t *testing.T) string { return t.TempDir() }, wantSequential: false},
		{name: "output dir template", outputDirTemplate: filepath.Join(t.TempDir(), "{{ .Release.Name }}"), wantSequential: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var outputDir string
			if tt.outputDir != nil {
				outputDir = tt.outputDir(t)
			}

			helm := &sequentialProbeHelm{Helm: &exectest.Helm{ChartsMutex: &sync.Mutex{}}}

			runWithParallelHelmfiles(t, helm, files, func(app *App) {
				helm.app = app
				require.NoError(t, app.Template(applyConfig{concurrency: 1, outputDir: outputDir, outputDirTemplate: tt.outputDirTemplate}))

				helm.mu.Lock()
				defer helm.mu.Unlock()
				require.Len(t, helm.sequential, len(names))
				for _, sequential := range helm.sequential {
					assert.Equal(t, tt.wantSequential, sequential)
				}
				// The App is left as configured.
				assert.False(t, app.SequentialHelmfiles)
			})
		})
	}
}
