package app

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/helmfile/helmfile/pkg/exectest"
	ffs "github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/state"
	"github.com/helmfile/helmfile/pkg/testutil"
)

func TestDiff_Summary(t *testing.T) {
	// diffFlags returns the flags helmfile passes to helm-diff for a release.
	diffFlags := func(version, namespace string) string {
		var flags []string
		if version != "" {
			flags = append(flags, "--version", version)
		}
		flags = append(flags, "--kube-context", "default")
		if namespace != "" {
			flags = append(flags, "--namespace", namespace)
		}
		return strings.Join(append(flags, "--reset-values", "--detailed-exitcode"), " ")
	}

	testcases := []struct {
		name             string
		files            map[string]string
		detailedExitcode bool
		diffs            map[exectest.DiffKey]error
		lists            map[exectest.ListKey]helmexec.HelmReleaseOutput
		wantTable        string
		// wantErr is a substring of the returned error, or empty for no error.
		wantErr string
	}{
		{
			name: "each action apply would take",
			files: map[string]string{
				"/path/to/helmfile.yaml": `
releases:
- name: logging
  namespace: infra
  chart: charts/fluent-bit
  version: 3.2.0
- name: database
  namespace: data
  chart: charts/mysql
  version: 9.0.0
- name: frontend
  namespace: web
  chart: charts/frontend
  version: 1.0.0
- name: retired
  namespace: web
  chart: charts/retired
  installed: false
- name: never
  namespace: web
  chart: charts/never
  installed: false
- name: stuck
  namespace: web
  chart: charts/stuck
  version: 2.0.0
`,
			},
			diffs: map[exectest.DiffKey]error{
				{Name: "logging", Chart: "charts/fluent-bit", Flags: diffFlags("3.2.0", "infra")}: helmexec.ExitError{Code: 2},
				{Name: "database", Chart: "charts/mysql", Flags: diffFlags("9.0.0", "data")}:      helmexec.ExitError{Code: 2},
				{Name: "frontend", Chart: "charts/frontend", Flags: diffFlags("1.0.0", "web")}:    nil,
				// No diff, but the latest revision failed: apply upgrades it again.
				{Name: "stuck", Chart: "charts/stuck", Flags: diffFlags("2.0.0", "web")}: nil,
			},
			lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
				{Filter: "^logging$", Flags: listFlags("infra", "default")}: {Chart: "fluent-bit-3.1.0", Status: "deployed"},
				{Filter: "^database$", Flags: listFlags("data", "default")}: {},
				{Filter: "^frontend$", Flags: listFlags("web", "default")}:  {Chart: "frontend-1.0.0", Status: "deployed"},
				{Filter: "^retired$", Flags: listFlags("web", "default")}:   {Chart: "retired-0.4.2", Status: "deployed"},
				{Filter: "^never$", Flags: listFlags("web", "default")}:     {},
				{Filter: "^stuck$", Flags: listFlags("web", "default")}:     {Chart: "stuck-2.0.0", Status: "failed"},
			},
			wantTable: `NAME    	NAMESPACE	CHART            	VERSION	INSTALLED	ACTION
database	data     	charts/mysql     	9.0.0  	         	install
logging 	infra    	charts/fluent-bit	3.2.0  	3.1.0    	upgrade
frontend	web      	charts/frontend  	1.0.0  	1.0.0    	no change
never   	web      	charts/never     	       	         	no change
retired 	web      	charts/retired   	       	0.4.2    	delete
stuck   	web      	charts/stuck     	2.0.0  	2.0.0    	upgrade
`,
		},
		{
			name: "a failing release does not stop the others",
			files: map[string]string{
				"/path/to/helmfile.yaml": `
releases:
- name: broken
  namespace: web
  chart: charts/broken
- name: unrenderable
  namespace: web
  chart: charts/unrenderable
  values:
  - does-not-exist.yaml
- name: fine
  namespace: web
  chart: charts/fine
`,
			},
			diffs: map[exectest.DiffKey]error{
				{Name: "broken", Chart: "charts/broken", Flags: diffFlags("", "web")}: helmexec.ExitError{Code: 1},
				{Name: "fine", Chart: "charts/fine", Flags: diffFlags("", "web")}:     helmexec.ExitError{Code: 2},
			},
			lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
				{Filter: "^broken$", Flags: listFlags("web", "default")}: {Chart: "broken-1.0.0", Status: "deployed"},
				{Filter: "^fine$", Flags: listFlags("web", "default")}:   {Chart: "fine-1.0.0", Status: "deployed"},
			},
			wantTable: `NAME        	NAMESPACE	CHART              	VERSION	INSTALLED	ACTION
broken      	web      	charts/broken      	       	1.0.0    	error
fine        	web      	charts/fine        	       	1.0.0    	upgrade
unrenderable	web      	charts/unrenderable	       	         	error
`,
			wantErr: "does-not-exist.yaml",
		},
		{
			name: "detailed exit code reports the changes after the table",
			files: map[string]string{
				"/path/to/helmfile.yaml": `
releases:
- name: app
  chart: charts/app
`,
			},
			detailedExitcode: true,
			diffs: map[exectest.DiffKey]error{
				{Name: "app", Chart: "charts/app", Flags: diffFlags("", "")}: helmexec.ExitError{Code: 2},
			},
			lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
				{Filter: "^app$", Flags: listFlags("", "default")}: {Chart: "app-0.1.0", Status: "deployed"},
			},
			wantTable: `NAME	NAMESPACE	CHART     	VERSION	INSTALLED	ACTION
app 	         	charts/app	       	0.1.0    	upgrade
`,
			wantErr: "Identified at least one change",
		},
		{
			name: "no change without detailed exit code succeeds",
			files: map[string]string{
				"/path/to/helmfile.yaml": `
releases:
- name: app
  chart: charts/app
`,
			},
			diffs: map[exectest.DiffKey]error{
				{Name: "app", Chart: "charts/app", Flags: diffFlags("", "")}: nil,
			},
			lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
				{Filter: "^app$", Flags: listFlags("", "default")}: {Chart: "app-0.1.0", Status: "deployed"},
			},
			wantTable: `NAME	NAMESPACE	CHART     	VERSION	INSTALLED	ACTION
app 	         	charts/app	       	0.1.0    	no change
`,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			helm := &exectest.Helm{
				FailOnUnexpectedList: true,
				FailOnUnexpectedDiff: true,
				Lists:                tc.lists,
				Diffs:                tc.diffs,
				DiffMutex:            &sync.Mutex{},
				ChartsMutex:          &sync.Mutex{},
				ReleasesMutex:        &sync.Mutex{},
			}

			var diffErr error
			_ = runWithLogCapture(t, "debug", func(t *testing.T, logger *zap.SugaredLogger) {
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
				}, tc.files)

				out, err := testutil.CaptureStdout(func() {
					diffErr = app.Diff(diffConfig{
						concurrency:      1,
						logger:           logger,
						detailedExitcode: tc.detailedExitcode,
						skipNeeds:        true,
						summary:          true,
					})
				})
				require.NoError(t, err)

				// The helm-diff output of the fake helm is empty, so stdout holds only the table.
				assert.Equal(t, tc.wantTable, out)
			})

			if tc.wantErr == "" {
				require.NoError(t, diffErr)
			} else {
				require.Error(t, diffErr)
				assert.Contains(t, diffErr.Error(), tc.wantErr)
			}
		})
	}
}

func TestDiffSummaryAction(t *testing.T) {
	disabled := false

	tests := []struct {
		name     string
		release  state.ReleaseSpec
		entry    state.DiffSummaryEntry
		recorded bool
		want     string
	}{
		{name: "nothing recorded", want: DiffSummaryActionUnknown},
		{name: "error wins", entry: state.DiffSummaryEntry{Changed: true, Err: errors.New("boom")}, recorded: true, want: DiffSummaryActionError},
		{name: "changed and installed", entry: state.DiffSummaryEntry{Diffed: true, Changed: true, Installed: true}, recorded: true, want: DiffSummaryActionUpgrade},
		{name: "changed and absent", entry: state.DiffSummaryEntry{Diffed: true, Changed: true}, recorded: true, want: DiffSummaryActionInstall},
		{name: "unchanged", entry: state.DiffSummaryEntry{Diffed: true, Installed: true}, recorded: true, want: DiffSummaryActionNoChange},
		{name: "undesired and installed", release: state.ReleaseSpec{Installed: &disabled}, entry: state.DiffSummaryEntry{Installed: true, ToBeDeleted: true}, recorded: true, want: DiffSummaryActionDelete},
		{name: "undesired and absent", release: state.ReleaseSpec{Installed: &disabled}, recorded: true, want: DiffSummaryActionNoChange},
		{name: "desired but never diffed", entry: state.DiffSummaryEntry{Installed: true}, recorded: true, want: DiffSummaryActionUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, diffSummaryAction(&tt.release, tt.entry, tt.recorded))
		})
	}
}

func TestInstalledChartVersion(t *testing.T) {
	tests := []struct {
		name           string
		chartRef       string
		installedChart string
		want           string
	}{
		{name: "not installed", chartRef: "bitnami/redis", installedChart: "", want: ""},
		{name: "repo chart", chartRef: "bitnami/redis", installedChart: "redis-19.0.1", want: "19.0.1"},
		{name: "dashed chart name", chartRef: "prometheus-community/kube-prometheus-stack", installedChart: "kube-prometheus-stack-58.1.0", want: "58.1.0"},
		{name: "pre-release version", chartRef: "jetstack/cert-manager", installedChart: "cert-manager-v1.15.0-rc.1", want: "v1.15.0-rc.1"},
		{name: "oci chart", chartRef: "oci://registry.example.com/charts/podinfo", installedChart: "podinfo-6.5.0", want: "6.5.0"},
		{name: "local chart with trailing slash", chartRef: "./charts/app/", installedChart: "app-0.1.0", want: "0.1.0"},
		{name: "chart named differently than its directory", chartRef: "./charts/x", installedChart: "my-app-2.3.4", want: "2.3.4"},
		{name: "installed chart whose name extends the chart name", chartRef: "bitnami/redis", installedChart: "redis-ha-5.0.0", want: "5.0.0"},
		{name: "installed chart whose name starts with v", chartRef: "kubevela/vela", installedChart: "vela-core-1.2.3", want: "1.2.3"},
		{name: "no version found", chartRef: "./charts/x", installedChart: "weird", want: "weird"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, installedChartVersion(tt.chartRef, tt.installedChart))
		})
	}
}

func TestFormatDiffSummary(t *testing.T) {
	t.Run("kube context column only when used", func(t *testing.T) {
		rows := []diffSummaryRow{
			{Name: "b", Namespace: "ns", KubeContext: "prod", Chart: "c/b", Version: "1.0.0", InstalledVersion: "0.9.0", Action: DiffSummaryActionUpgrade},
			{Name: "a", Namespace: "ns", Chart: "c/a", Action: DiffSummaryActionInstall},
		}
		sortDiffSummaryRows(rows)

		want := strings.Join([]string{
			"NAME\tNAMESPACE\tKUBECONTEXT\tCHART\tVERSION\tINSTALLED\tACTION",
			"a   \tns       \t           \tc/a  \t       \t         \tinstall",
			"b   \tns       \tprod       \tc/b  \t1.0.0  \t0.9.0    \tupgrade",
		}, "\n")
		assert.Equal(t, want, formatDiffSummary(rows))
	})

	t.Run("no rows", func(t *testing.T) {
		assert.Equal(t, "", formatDiffSummary(nil))
		assert.Equal(t, "", formatDiffSummary([]diffSummaryRow{}))
	})
}

func TestDiffSummaryRows(t *testing.T) {
	st := &state.HelmState{HelmDefaults: state.HelmSpec{KubeContext: "shared"}}
	releases := []state.ReleaseSpec{
		{Name: "pinned", Namespace: "web", Chart: "charts/pinned", Version: "1.0.0", KubeContext: "pinned"},
		{Name: "inherited", Namespace: "web", Chart: "charts/inherited"},
	}

	// Nothing was recorded for the releases, so their action is unknown.
	rows := diffSummaryRows(st, releases, state.NewDiffSummary())

	assert.Equal(t, []diffSummaryRow{
		{Name: "pinned", Namespace: "web", KubeContext: "pinned", Chart: "charts/pinned", Version: "1.0.0", Action: DiffSummaryActionUnknown},
		{Name: "inherited", Namespace: "web", KubeContext: "shared", Chart: "charts/inherited", Action: DiffSummaryActionUnknown},
	}, rows)
}

func TestDiffSummaryFailedPrepareRows(t *testing.T) {
	st := &state.HelmState{OverrideNamespace: "forced"}
	failures := []ReleasePrepareFailure{
		{Release: state.ReleaseSpec{Name: "app", Namespace: "original", Chart: "repo/app", Version: "1.2.3"}, Err: errors.New("pull failed")},
	}

	rows := diffSummaryFailedPrepareRows(st, failures)

	assert.Equal(t, []diffSummaryRow{
		{Name: "app", Namespace: "forced", Chart: "repo/app", Version: "1.2.3", Action: DiffSummaryActionError},
	}, rows)
	assert.Equal(t, "original", failures[0].Release.Namespace, "the recorded release must not be modified")
}
