package state

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/helmfile/vals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"

	"github.com/helmfile/helmfile/pkg/environment"
	"github.com/helmfile/helmfile/pkg/envvar"
	"github.com/helmfile/helmfile/pkg/event"
	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/runtime"
	"github.com/helmfile/helmfile/pkg/testhelper"
	"github.com/helmfile/helmfile/pkg/yaml"
)

var logger = helmexec.NewLogger(io.Discard, "warn")
var valsRuntime, _ = vals.New(vals.Options{CacheSize: 32})

func injectFs(st *HelmState, fs *testhelper.TestFs) *HelmState {
	st.fs = fs.ToFileSystem()
	return st
}

func TestLabelParsing(t *testing.T) {
	cases := []struct {
		labelString    string
		expectedFilter LabelFilter
		errorExected   bool
	}{
		{"foo=bar", LabelFilter{positiveLabels: [][]string{{"foo", "bar"}}, negativeLabels: [][]string{}}, false},
		{"foo!=bar", LabelFilter{positiveLabels: [][]string{}, negativeLabels: [][]string{{"foo", "bar"}}}, false},
		{"foo!=bar,baz=bat", LabelFilter{positiveLabels: [][]string{{"baz", "bat"}}, negativeLabels: [][]string{{"foo", "bar"}}}, false},
		{"foo", LabelFilter{positiveLabels: [][]string{}, negativeLabels: [][]string{}}, true},
		{"foo!=bar=baz", LabelFilter{positiveLabels: [][]string{}, negativeLabels: [][]string{}}, true},
		{"=bar", LabelFilter{positiveLabels: [][]string{}, negativeLabels: [][]string{}}, true},
	}
	for idx, c := range cases {
		filter, err := ParseLabels(c.labelString)
		if err != nil && !c.errorExected {
			t.Errorf("[%d] Didn't expect an error parsing labels: %s", idx, err)
		} else if err == nil && c.errorExected {
			t.Errorf("[%d] Expected %s to result in an error but got none", idx, c.labelString)
		} else if !reflect.DeepEqual(filter, c.expectedFilter) {
			t.Errorf("[%d] parsed label did not result in expected filter: %v, expected: %v", idx, filter, c.expectedFilter)
		}
	}
}

func TestHelmState_applyDefaultsTo(t *testing.T) {
	type fields struct {
		BaseChartPath string
		Context       string
		Namespace     string
		Repositories  []RepositorySpec
		Releases      []ReleaseSpec
	}
	type args struct {
		spec ReleaseSpec
	}
	verify := false
	specWithNamespace := ReleaseSpec{
		Chart:     "test/chart",
		Version:   "0.1",
		Verify:    &verify,
		Name:      "test-charts",
		Namespace: "test-namespace",
		Values:    nil,
		SetValues: nil,
		EnvValues: nil,
	}

	specWithoutNamespace := specWithNamespace
	specWithoutNamespace.Namespace = ""
	specWithNamespaceFromFields := specWithNamespace
	specWithNamespaceFromFields.Namespace = "test-namespace-field"

	fieldsWithNamespace := fields{
		BaseChartPath: ".",
		Context:       "test_context",
		Namespace:     specWithNamespaceFromFields.Namespace,
		Repositories:  nil,
		Releases: []ReleaseSpec{
			specWithNamespace,
		},
	}

	fieldsWithoutNamespace := fieldsWithNamespace
	fieldsWithoutNamespace.Namespace = ""

	tests := []struct {
		name   string
		fields fields
		args   args
		want   ReleaseSpec
	}{
		{
			name:   "Has a namespace from spec",
			fields: fieldsWithoutNamespace,
			args: args{
				spec: specWithNamespace,
			},
			want: specWithNamespace,
		},
		{
			name:   "Has a namespace from flags and from spec",
			fields: fieldsWithNamespace,
			args: args{
				spec: specWithNamespace,
			},
			want: specWithNamespaceFromFields,
		},
		{
			name:   "Spec and flag Has no a namespace",
			fields: fieldsWithoutNamespace,
			args: args{
				spec: specWithoutNamespace,
			},
			want: specWithoutNamespace,
		},
		{
			name:   "Spec has no a namespace but from flag",
			fields: fieldsWithNamespace,
			args: args{
				spec: specWithoutNamespace,
			},
			want: specWithNamespaceFromFields,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				basePath:          tt.fields.BaseChartPath,
				OverrideNamespace: tt.fields.Namespace,
				Repositories:      tt.fields.Repositories,
				Releases:          tt.fields.Releases,
			}
			if state.ApplyOverrides(&tt.args.spec); !reflect.DeepEqual(tt.args.spec, tt.want) {
				t.Errorf("HelmState.ApplyOverrides() = %v, want %v", tt.args.spec, tt.want)
			}
		})
	}
}

func TestHelmState_ApplyOverrides_Needs(t *testing.T) {
	tests := []struct {
		name        string
		kubeContext string
		namespace   string
		needs       []string
		want        []string
	}{
		{
			name:  "no override",
			needs: []string{"db", "data/db", "ctx1/data/db", "ctx1//db"},
			want:  []string{"ctx0/apps/db", "ctx0/data/db", "ctx1/data/db", "ctx1//db"},
		},
		{
			name:  "the same need listed twice",
			needs: []string{"db", "db", "data/db", "data/db"},
			want:  []string{"ctx0/apps/db", "ctx0/data/db"},
		},
		{
			name:      "namespace override",
			namespace: "over",
			needs:     []string{"data/db", "ctx1/data/cache", "ctx1//queue"},
			want:      []string{"ctx0/over/db", "ctx1/over/cache", "ctx1/over/queue"},
		},
		{
			name:        "kube context override",
			kubeContext: "ctx2",
			needs:       []string{"data/db", "ctx1/data/cache", "ctx1//queue", "arn:aws:eks:cluster/ctx1/data/search"},
			want:        []string{"ctx2/data/db", "ctx2/data/cache", "ctx2//queue", "ctx2/data/search"},
		},
		{
			name:        "namespace and kube context override",
			kubeContext: "ctx2",
			namespace:   "over",
			needs:       []string{"db", "data/cache", "ctx1/data/queue"},
			want:        []string{"ctx2/over/db", "ctx2/over/cache", "ctx2/over/queue"},
		},
		{
			name:        "needs that become the same release are listed once",
			kubeContext: "ctx2",
			namespace:   "over",
			needs:       []string{"data1/db", "data2/db", "ctx1/data1/db", "over/db"},
			want:        []string{"ctx2/over/db"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				logger:              logger,
				OverrideKubeContext: tt.kubeContext,
				OverrideNamespace:   tt.namespace,
			}
			spec := ReleaseSpec{Name: "web", Namespace: "apps", KubeContext: "ctx0", Needs: tt.needs}

			state.ApplyOverrides(&spec)
			require.Equal(t, tt.want, spec.Needs)

			// Several commands apply the overrides more than once.
			state.ApplyOverrides(&spec)
			require.Equal(t, tt.want, spec.Needs)
		})
	}
}

func TestHelmState_flagsForUpgrade(t *testing.T) {
	enable := true
	disable := false
	postRendererDefault := "foo-default.sh"
	postRendererRelease := "foo-release.sh"
	some := func(v int) *int {
		return &v
	}

	tests := []struct {
		name     string
		version  *semver.Version
		defaults HelmSpec
		release  *ReleaseSpec
		syncOpts *SyncOpts
		want     []string
		wantErr  string
	}{
		{
			name: "no-options",
			defaults: HelmSpec{
				Verify: false,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "verify",
			defaults: HelmSpec{
				Verify: false,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &enable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--verify",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "verify-from-default",
			defaults: HelmSpec{
				Verify: true,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "enable-dns",
			defaults: HelmSpec{
				EnableDNS: false,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				EnableDNS: &enable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--enable-dns",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "enable-dns-from-default",
			defaults: HelmSpec{
				EnableDNS: true,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				EnableDNS: &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-helm3",
			defaults: HelmSpec{
				Force:           false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Force:     &enable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-helm4",
			defaults: HelmSpec{
				Force:           false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Force:     &enable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force-replace",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-from-default-helm3",
			defaults: HelmSpec{
				Force:           true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Force:     &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-from-default-helm4",
			defaults: HelmSpec{
				Force:           true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Force:     &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-from-default-nil-force-helm3",
			defaults: HelmSpec{
				Force:           true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-from-default-nil-force-helm4",
			defaults: HelmSpec{
				Force:           true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force-replace",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-conflicts-helm4",
			defaults: HelmSpec{
				ForceConflicts:  false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:          "test/chart",
				Version:        "0.1",
				ForceConflicts: &enable,
				Name:           "test-charts",
				Namespace:      "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force-conflicts",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-conflicts-from-default-helm4",
			defaults: HelmSpec{
				ForceConflicts:  true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--force-conflicts",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "force-conflicts-helm3-error",
			defaults: HelmSpec{
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:          "test/chart",
				Version:        "0.1",
				ForceConflicts: &enable,
				Name:           "test-charts",
				Namespace:      "test-namespace",
			},
			wantErr: "forceConflicts requires Helm 4 or greater (set via releases[].forceConflicts or helmDefaults.forceConflicts)",
		},
		{
			name: "force-conflicts-from-default-helm3-error",
			defaults: HelmSpec{
				ForceConflicts:  true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			wantErr: "forceConflicts requires Helm 4 or greater (set via releases[].forceConflicts or helmDefaults.forceConflicts)",
		},
		{
			name: "force-and-force-conflicts-mutually-exclusive-helm4",
			defaults: HelmSpec{
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:          "test/chart",
				Version:        "0.1",
				Force:          &enable,
				ForceConflicts: &enable,
				Name:           "test-charts",
				Namespace:      "test-namespace",
			},
			wantErr: "force and forceConflicts are mutually exclusive (check both releases[].force/forceConflicts and helmDefaults.force/forceConflicts)",
		},
		{
			name: "recreate-pods-helm3",
			defaults: HelmSpec{
				RecreatePods:    false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:        "test/chart",
				Version:      "0.1",
				RecreatePods: &enable,
				Name:         "test-charts",
				Namespace:    "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--recreate-pods",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "recreate-pods-from-default-helm3",
			defaults: HelmSpec{
				RecreatePods:    true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:        "test/chart",
				Version:      "0.1",
				RecreatePods: &disable,
				Name:         "test-charts",
				Namespace:    "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "recreate-pods-helm4",
			defaults: HelmSpec{
				RecreatePods:    false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:        "test/chart",
				Version:      "0.1",
				RecreatePods: &enable,
				Name:         "test-charts",
				Namespace:    "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "recreate-pods-from-default-helm4",
			defaults: HelmSpec{
				RecreatePods:    true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "wait",
			defaults: HelmSpec{
				Wait: false,
			},
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Wait:            &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--wait",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "wait-for-jobs",
			defaults: HelmSpec{
				WaitForJobs: false,
			},
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				WaitForJobs:     &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--wait-for-jobs",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "devel",
			defaults: HelmSpec{
				Devel: true,
			},
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Wait:            &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--devel",
				"--wait",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "devel-release",
			defaults: HelmSpec{
				Devel: true,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Devel:     &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "wait-from-default",
			defaults: HelmSpec{
				Wait: true,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Wait:      &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "timeout",
			defaults: HelmSpec{
				Timeout: 0,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Timeout:   some(123),
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--timeout", "123s",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "timeout-from-default",
			defaults: HelmSpec{
				Timeout: 123,
			},
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Timeout:         nil,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--timeout", "123s",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "timeout-from-cli-flag",
			defaults: HelmSpec{
				Timeout: 123,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Timeout:   some(456),
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			syncOpts: &SyncOpts{
				Timeout: 789,
			},
			want: []string{
				"--version", "0.1",
				"--timeout", "789s",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "atomic",
			defaults: HelmSpec{
				Atomic:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Atomic:          &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--atomic",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "atomic-helm4",
			defaults: HelmSpec{
				Atomic:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Atomic:          &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--rollback-on-failure",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "atomic-override-default",
			defaults: HelmSpec{
				Atomic:          true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Atomic:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "atomic-from-default",
			defaults: HelmSpec{
				Atomic:          true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--atomic",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "atomic-from-default-helm4",
			defaults: HelmSpec{
				Atomic:          true,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--rollback-on-failure",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "rollback-on-failure",
			defaults: HelmSpec{
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:             "test/chart",
				Version:           "0.1",
				RollbackOnFailure: &enable,
				ContinueOnError:   &enable,
				Name:              "test-charts",
				Namespace:         "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--rollback-on-failure",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "rollback-on-failure-from-default",
			defaults: HelmSpec{
				RollbackOnFailure: true,
				CreateNamespace:   &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--rollback-on-failure",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "rollback-on-failure-override-default",
			defaults: HelmSpec{
				RollbackOnFailure: true,
				CreateNamespace:   &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:             "test/chart",
				Version:           "0.1",
				RollbackOnFailure: &disable,
				Name:              "test-charts",
				Namespace:         "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "rollback-on-failure-helm3-error",
			defaults: HelmSpec{
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:             "test/chart",
				Version:           "0.1",
				RollbackOnFailure: &enable,
				ContinueOnError:   &enable,
				Name:              "test-charts",
				Namespace:         "test-namespace",
			},
			wantErr: "rollbackOnFailure requires Helm 4 or greater (set via releases[].rollbackOnFailure or helmDefaults.rollbackOnFailure)",
		},
		{
			name: "rollback-on-failure-from-default-helm3-error",
			defaults: HelmSpec{
				RollbackOnFailure: true,
				CreateNamespace:   &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			wantErr: "rollbackOnFailure requires Helm 4 or greater (set via releases[].rollbackOnFailure or helmDefaults.rollbackOnFailure)",
		},
		{
			name: "atomic-and-rollback-on-failure-mutually-exclusive-helm4",
			defaults: HelmSpec{
				CreateNamespace: &disable,
			},
			version: semver.MustParse("4.0.0"),
			release: &ReleaseSpec{
				Chart:             "test/chart",
				Version:           "0.1",
				Atomic:            &enable,
				RollbackOnFailure: &enable,
				Name:              "test-charts",
				Namespace:         "test-namespace",
			},
			wantErr: "atomic and rollbackOnFailure are mutually exclusive (check both releases[].atomic/rollbackOnFailure and helmDefaults.atomic/rollbackOnFailure)",
		},
		{
			name: "cleanup-on-fail",
			defaults: HelmSpec{
				CleanupOnFail: false,
			},
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				CleanupOnFail:   &enable,
				ContinueOnError: &enable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--cleanup-on-fail",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "cleanup-on-fail-override-default",
			defaults: HelmSpec{
				CleanupOnFail: true,
			},
			release: &ReleaseSpec{
				Chart:         "test/chart",
				Version:       "0.1",
				CleanupOnFail: &disable,
				Name:          "test-charts",
				Namespace:     "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "cleanup-on-fail-from-default",
			defaults: HelmSpec{
				CleanupOnFail: true,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--cleanup-on-fail",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "create-namespace-default-helm3.2",
			defaults: HelmSpec{
				Verify: false,
			},
			version: semver.MustParse("3.2.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--create-namespace",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "create-namespace-disabled-helm3.2",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.2.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "create-namespace-release-override-enabled-helm3.2",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.2.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &enable,
			},
			want: []string{
				"--version", "0.1",
				"--create-namespace",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "create-namespace-release-override-disabled-helm3.2",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.2.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "create-namespace-unsupported",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("2.16.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			wantErr: "releases[].createNamespace requires Helm 3.2.0 or greater",
		},
		{
			name: "post-renderer-flags-use-helmdefault",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				PostRenderer:    &postRendererDefault,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererDefault,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-flags-use-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
				PostRenderer:    &postRendererRelease,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererRelease,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-flags-use-release-prior-helmdefault",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				PostRenderer:    &postRendererDefault,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
				PostRenderer:    &postRendererRelease,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererRelease,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--arg1", "--arg2"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--arg1",
				"--post-renderer-args=--arg2",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-release-prior-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--default-arg"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-cli-overrides-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--default-arg"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			syncOpts: &SyncOpts{
				PostRendererArgs: []string{"--cli-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--cli-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-release-overrides-cli",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			syncOpts: &SyncOpts{
				PostRendererArgs: []string{"--cli-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-short-flag-value",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"-v"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=-v",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-helmdefault-templated-with-release-name",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"{{ .Release.Name }}", "--chart={{ .Release.Chart }}"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "my-release",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=my-release",
				"--post-renderer-args=--chart=test/chart",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-helmdefault-templated-with-namespace",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"{{ .Release.Namespace }}/{{ .Release.Name }}"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "my-release",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=test-namespace/my-release",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "description-from-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "Release description from config",
			},
			syncOpts: &SyncOpts{},
			want: []string{
				"--version", "0.1",
				"--description", "Release description from config",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "description-from-cli",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			syncOpts: &SyncOpts{
				Description: "CLI description from --description flag",
			},
			want: []string{
				"--version", "0.1",
				"--description", "CLI description from --description flag",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "description-cli-overrides-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "Release description from config",
			},
			syncOpts: &SyncOpts{
				Description: "CLI description overrides config",
			},
			want: []string{
				"--version", "0.1",
				"--description", "CLI description overrides config",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "description-empty-string-not-passed",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "",
			},
			syncOpts: &SyncOpts{
				Description: "",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "description-from-config-unsupported-version-3.1.0",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.1.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "Release description from config",
			},
			syncOpts: &SyncOpts{},
			wantErr:  "releases[].description requires Helm 3.3.0 or greater",
		},
		{
			name: "description-from-config-unsupported-version-3.2.4",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.2.4"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "Release description from config",
			},
			syncOpts: &SyncOpts{},
			wantErr:  "releases[].description requires Helm 3.3.0 or greater",
		},
		{
			name: "description-from-cli-unsupported-version",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.2.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			syncOpts: &SyncOpts{
				Description: "CLI description from --description flag",
			},
			wantErr: "--description flag requires Helm 3.3.0 or greater",
		},
		{
			name: "description-empty-on-old-version",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.1.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
				// No description set
			},
			syncOpts: &SyncOpts{},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
				// No --description flag should appear
			},
		},
		{
			name: "description-from-config-supported-version-3.3.0",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &disable,
			},
			version: semver.MustParse("3.3.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Name:        "test-charts",
				Namespace:   "test-namespace",
				Description: "Release description from config",
			},
			syncOpts: &SyncOpts{},
			want: []string{
				"--version", "0.1",
				"--description", "Release description from config",
				"--namespace", "test-namespace",
			},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				basePath:     "./",
				Releases:     []ReleaseSpec{*tt.release},
				HelmDefaults: tt.defaults,
				logger:       logger,
				valsRuntime:  valsRuntime,
			}
			helm := &exectest.Helm{
				Version: tt.version,
			}

			args, _, err := state.flagsForUpgrade(helm, tt.release, 0, tt.syncOpts)
			if err != nil && tt.wantErr == "" {
				t.Errorf("unexpected error flagsForUpgrade: %v", err)
			}
			if tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr) {
				t.Errorf("expected error '%v'; got '%v'", err, tt.wantErr)
			}
			if !reflect.DeepEqual(args, tt.want) {
				t.Errorf("flagsForUpgrade returned = %v, want %v", args, tt.want)
			}
		})
	}
}

func TestHelmState_flagsForUpgrade_RecreatePodsWarning(t *testing.T) {
	enable := true
	disable := false
	tests := []struct {
		name     string
		version  *semver.Version
		wantWarn bool
	}{
		{name: "helm4", version: semver.MustParse("4.0.0"), wantWarn: true},
		{name: "helm3", version: semver.MustParse("3.10.0"), wantWarn: false},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			release := &ReleaseSpec{
				Chart:        "test/chart",
				RecreatePods: &enable,
				Name:         "test-charts",
				Namespace:    "test-namespace",
			}
			state := &HelmState{
				basePath:     "./",
				Releases:     []ReleaseSpec{*release},
				HelmDefaults: HelmSpec{CreateNamespace: &disable},
				logger:       helmexec.NewLogger(&logs, "warn"),
				valsRuntime:  valsRuntime,
			}

			if _, _, err := state.flagsForUpgrade(&exectest.Helm{Version: tt.version}, release, 0, &SyncOpts{}); err != nil {
				t.Fatalf("unexpected error flagsForUpgrade: %v", err)
			}

			warned := strings.Contains(logs.String(), "recreatePods is not supported by Helm 4, ignoring it for release test-charts")
			if warned != tt.wantWarn {
				t.Errorf("warning logged = %v, want %v; logs: %q", warned, tt.wantWarn, logs.String())
			}
		})
	}
}

func TestHelmState_flagsForTemplate(t *testing.T) {
	enable := true
	disable := false
	postRendererDefault := "foo-default.sh"
	postRendererRelease := "foo-release.sh"

	tests := []struct {
		name         string
		version      *semver.Version
		defaults     HelmSpec
		release      *ReleaseSpec
		templateOpts TemplateOpts
		environments map[string]EnvironmentSpec
		envName      string
		want         []string
		wantErr      string
	}{
		{
			name: "post-renderer-flags-use-helmdefault",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				PostRenderer:    &postRendererDefault,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererDefault,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-flags-use-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
				PostRenderer:    &postRendererRelease,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererRelease,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-flags-use-release-prior-helmdefault",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				PostRenderer:    &postRendererDefault,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
				PostRenderer:    &postRendererRelease,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer", postRendererRelease,
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--arg1", "--arg2"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--arg1",
				"--post-renderer-args=--arg2",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-flags-use-release-prior-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--default-arg"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-cli-overrides-helmdefault",
			defaults: HelmSpec{
				Verify:           false,
				CreateNamespace:  &enable,
				PostRendererArgs: []string{"--default-arg"},
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			templateOpts: TemplateOpts{
				PostRendererArgs: []string{"--cli-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--cli-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-release-overrides-cli",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"--release-arg"},
			},
			templateOpts: TemplateOpts{
				PostRendererArgs: []string{"--cli-arg"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=--release-arg",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "post-renderer-args-short-flag-value",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:            "test/chart",
				Version:          "0.1",
				Verify:           &disable,
				Name:             "test-charts",
				Namespace:        "test-namespace",
				CreateNamespace:  &disable,
				PostRendererArgs: []string{"-v"},
			},
			want: []string{
				"--version", "0.1",
				"--post-renderer-args=-v",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "kube-version-flag-should-be-used",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
			},
			templateOpts: TemplateOpts{
				KubeVersion: "1.100",
			},
			want: []string{
				"--version", "0.1",
				"--kube-version", "1.100",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "kube-version-flag-should-be-respected",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:           "test/chart",
				Version:         "0.1",
				Verify:          &disable,
				Name:            "test-charts",
				Namespace:       "test-namespace",
				CreateNamespace: &disable,
				KubeVersion:     "1.25",
			},
			templateOpts: TemplateOpts{
				KubeVersion: "1.100",
			},
			want: []string{
				"--version", "0.1",
				"--kube-version", "1.100",
				"--namespace", "test-namespace",
			},
		},
		// Issue #2309: kube-context tests
		{
			name: "kube-context-from-release",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Verify:      &disable,
				Name:        "test-charts",
				Namespace:   "test-namespace",
				KubeContext: "release-context",
			},
			want: []string{
				"--version", "0.1",
				"--kube-context", "release-context",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "kube-context-from-helmdefaults",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				KubeContext:     "default-context",
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--kube-context", "default-context",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "kube-context-release-overrides-helmdefaults",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
				KubeContext:     "default-context",
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:       "test/chart",
				Version:     "0.1",
				Verify:      &disable,
				Name:        "test-charts",
				Namespace:   "test-namespace",
				KubeContext: "release-context",
			},
			want: []string{
				"--version", "0.1",
				"--kube-context", "release-context",
				"--namespace", "test-namespace",
			},
		},
		{
			name: "kube-context-from-environment",
			defaults: HelmSpec{
				Verify:          false,
				CreateNamespace: &enable,
			},
			version: semver.MustParse("3.10.0"),
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Verify:    &disable,
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			environments: map[string]EnvironmentSpec{
				"production": {KubeContext: "env-context"},
			},
			envName: "production",
			want: []string{
				"--version", "0.1",
				"--kube-context", "env-context",
				"--namespace", "test-namespace",
			},
		},
		{
			name:    "template-args appended to helm template (issue #1833 lookup support)",
			version: semver.MustParse("3.10.0"),
			defaults: HelmSpec{
				Verify: false,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			templateOpts: TemplateOpts{
				TemplateArgs: "--dry-run=server --enable-dns",
			},
			want: []string{
				"--version", "0.1",
				"--dry-run=server",
				"--enable-dns",
				"--namespace", "test-namespace",
			},
		},
		{
			name:    "empty template-args are not appended",
			version: semver.MustParse("3.10.0"),
			defaults: HelmSpec{
				Verify: false,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--namespace", "test-namespace",
			},
		},
		{
			name:    "helmDefaults.templateArgs used when no CLI template-args",
			version: semver.MustParse("3.10.0"),
			defaults: HelmSpec{
				Verify:       false,
				TemplateArgs: []string{"--dry-run=server", "--enable-dns"},
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--version", "0.1",
				"--dry-run=server",
				"--enable-dns",
				"--namespace", "test-namespace",
			},
		},
		{
			name:    "CLI template-args overrides helmDefaults.templateArgs",
			version: semver.MustParse("3.10.0"),
			defaults: HelmSpec{
				Verify:       false,
				TemplateArgs: []string{"--enable-dns"},
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Version:   "0.1",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			templateOpts: TemplateOpts{
				TemplateArgs: "--dry-run=server",
			},
			want: []string{
				"--version", "0.1",
				"--dry-run=server",
				"--namespace", "test-namespace",
			},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			envName := tt.envName
			if envName == "" {
				envName = "default"
			}
			environments := tt.environments
			if environments == nil {
				environments = make(map[string]EnvironmentSpec)
			}
			state := &HelmState{
				basePath:     "./",
				Releases:     []ReleaseSpec{*tt.release},
				HelmDefaults: tt.defaults,
				Environments: environments,
				Env:          environment.Environment{Name: envName},
				valsRuntime:  valsRuntime,
			}
			helm := &exectest.Helm{
				Version: tt.version,
			}

			args, _, err := state.flagsForTemplate(helm, tt.release, 0, &(tt.templateOpts))
			if err != nil && tt.wantErr == "" {
				t.Errorf("unexpected error flagsForUpgrade: %v", err)
			}
			if tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr) {
				t.Errorf("expected error '%v'; got '%v'", err, tt.wantErr)
			}
			if !reflect.DeepEqual(args, tt.want) {
				t.Errorf("flagsForUpgrade returned = %v, want %v", args, tt.want)
			}
		})
	}
}

func TestHelmState_flagsForLint(t *testing.T) {
	enable := true
	disable := false

	tests := []struct {
		name     string
		defaults HelmSpec
		release  *ReleaseSpec
		want     []string
	}{
		{
			name: "skip-schema-validation-from-release",
			release: &ReleaseSpec{
				Chart:                "test/chart",
				Name:                 "test-charts",
				Namespace:            "test-namespace",
				SkipSchemaValidation: &enable,
			},
			want: []string{
				"--namespace", "test-namespace",
				"--skip-schema-validation",
			},
		},
		{
			name: "skip-schema-validation-from-helmdefaults",
			defaults: HelmSpec{
				SkipSchemaValidation: &enable,
			},
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--namespace", "test-namespace",
				"--skip-schema-validation",
			},
		},
		{
			name: "release-disables-skip-schema-validation-from-helmdefaults",
			defaults: HelmSpec{
				SkipSchemaValidation: &enable,
			},
			release: &ReleaseSpec{
				Chart:                "test/chart",
				Name:                 "test-charts",
				Namespace:            "test-namespace",
				SkipSchemaValidation: &disable,
			},
			want: []string{
				"--namespace", "test-namespace",
			},
		},
		{
			name: "no-skip-schema-validation",
			release: &ReleaseSpec{
				Chart:     "test/chart",
				Name:      "test-charts",
				Namespace: "test-namespace",
			},
			want: []string{
				"--namespace", "test-namespace",
			},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				basePath:     "./",
				Releases:     []ReleaseSpec{*tt.release},
				HelmDefaults: tt.defaults,
				Env:          environment.Environment{Name: "default"},
				valsRuntime:  valsRuntime,
			}
			helm := &exectest.Helm{
				Version: semver.MustParse("3.18.6"),
			}

			args, _, err := state.flagsForLint(helm, tt.release, 0)
			if err != nil {
				t.Fatalf("unexpected error flagsForLint: %v", err)
			}
			if !reflect.DeepEqual(args, tt.want) {
				t.Errorf("flagsForLint returned = %v, want %v", args, tt.want)
			}
		})
	}
}

func Test_isLocalChart(t *testing.T) {
	type args struct {
		chart string
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "local chart",
			args: args{
				chart: "./",
			},
			want: true,
		},
		{
			name: "repo chart",
			args: args{
				chart: "stable/genius",
			},
			want: false,
		},
		{
			name: "empty",
			args: args{
				chart: "",
			},
			want: true,
		},
		{
			name: "parent local path",
			args: args{
				chart: "../examples",
			},
			want: true,
		},
		{
			name: "parent-parent local path",
			args: args{
				chart: "../../",
			},
			want: true,
		},
		{
			name: "absolute path",
			args: args{
				chart: "/foo/bar/baz",
			},
			want: true,
		},
		{
			name: "remote chart in 3-level deep dir (e.g. ChartCenter)",
			args: args{
				chart: "center/bar/baz",
			},
			want: false,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if got := isLocalChart(tt.args.chart); got != tt.want {
				t.Errorf("%s(\"%s\") isLocalChart(): got %v, want %v", tt.name, tt.args.chart, got, tt.want)
			}
		})
	}
}

func Test_normalizeChart(t *testing.T) {
	type args struct {
		basePath string
		chart    string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "construct local chart path",
			args: args{
				basePath: "/src",
				chart:    "./app",
			},
			want: "/src/app",
		},
		{
			name: "construct local chart path, without leading dot",
			args: args{
				basePath: "/src",
				chart:    "published",
			},
			want: "/src/published",
		},
		{
			name: "repo path",
			args: args{
				basePath: "/src",
				chart:    "remote/app",
			},
			want: "remote/app",
		},
		{
			name: "chartcenter repo path",
			args: args{
				basePath: "/src",
				chart:    "center/stable/myapp",
			},
			want: "center/stable/myapp",
		},
		{
			name: "construct local chart path, sibling dir",
			args: args{
				basePath: "/src",
				chart:    "../app",
			},
			want: "/app",
		},
		{
			name: "construct local chart path, parent dir",
			args: args{
				basePath: "/src",
				chart:    "./..",
			},
			want: "/",
		},
		{
			name: "too much parent levels",
			args: args{
				basePath: "/src",
				chart:    "../../app",
			},
			want: "/app",
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeChart(tt.args.basePath, tt.args.chart); got != tt.want {
				t.Errorf("normalizeChart() = %v, want %v", got, tt.want)
			}
		})
	}
}

// mocking helmexec.Interface
func TestHelmState_SyncRepos(t *testing.T) {
	tests := []struct {
		name  string
		repos []RepositorySpec
		helm  *exectest.Helm
		envs  map[string]string
		want  []string
	}{
		{
			name: "normal repository",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CertFile: "",
					KeyFile:  "",
					Username: "",
					Password: "",
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "", "", "", "false", "false"},
		},
		{
			name: "ACR hosted repository",
			repos: []RepositorySpec{
				{
					Name:    "name",
					Managed: "acr",
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "", "", "", "", "", "", "acr", "false", "false"},
		},
		{
			name: "repository with cert and key",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CertFile: "certfile",
					KeyFile:  "keyfile",
					Username: "",
					Password: "",
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "certfile", "keyfile", "", "", "", "false", "false"},
		},
		{
			name: "repository with ca file",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CaFile:   "cafile",
					Username: "",
					Password: "",
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "cafile", "", "", "", "", "", "false", "false"},
		},
		{
			name: "repository with username and password",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CertFile: "",
					KeyFile:  "",
					Username: "example_user",
					Password: "example_password",
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "example_user", "example_password", "", "false", "false"},
		},
		{
			name: "repository with username and password and pass-credentials",
			repos: []RepositorySpec{
				{
					Name:            "name",
					URL:             "http://example.com/",
					CertFile:        "",
					KeyFile:         "",
					Username:        "example_user",
					Password:        "example_password",
					PassCredentials: true,
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "example_user", "example_password", "", "true", "false"},
		},
		{
			name: "repository without username and password and environment with username and password",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CertFile: "",
					KeyFile:  "",
					Username: "",
					Password: "",
				},
			},
			envs: map[string]string{
				"NAME_USERNAME": "example_user",
				"NAME_PASSWORD": "example_password",
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "example_user", "example_password", "", "false", "false"},
		},
		{
			name: "repository with username and password and environment with username and password",
			repos: []RepositorySpec{
				{
					Name:     "name",
					URL:      "http://example.com/",
					CertFile: "",
					KeyFile:  "",
					Username: "example_user1",
					Password: "example_password1",
				},
			},
			envs: map[string]string{
				"NAME_USERNAME": "example_user2",
				"NAME_PASSWORD": "example_password2",
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "example_user1", "example_password1", "", "false", "false"},
		},
		{
			name: "repository with skip-tls-verify",
			repos: []RepositorySpec{
				{
					Name:          "name",
					URL:           "http://example.com/",
					CertFile:      "",
					KeyFile:       "",
					Username:      "",
					Password:      "",
					SkipTLSVerify: true,
				},
			},
			helm: &exectest.Helm{},
			want: []string{"name", "http://example.com/", "", "", "", "", "", "", "false", "true"},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.envs {
				t.Setenv(k, v)
			}
			state := &HelmState{
				Repositories: tt.repos,
			}
			if _, _ = state.SyncRepos(tt.helm, map[string]bool{}); !reflect.DeepEqual(tt.helm.Repo, tt.want) {
				t.Errorf("HelmState.SyncRepos() for [%s] = %v, want %v", tt.name, tt.helm.Repo, tt.want)
			}
		})
	}
}

func TestHelmState_SyncReleases(t *testing.T) {
	postRenderer := "foo.sh"
	t.Setenv("HELMFILE_TEST_SET_PATH", `C:\temp\new`)
	tests := []struct {
		name          string
		releases      []ReleaseSpec
		helm          *exectest.Helm
		wantReleases  []exectest.Release
		wantErrorMsgs []string
	}{
		{
			name: "normal release",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--reset-values"}}},
		},
		{
			name: "escaped values",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  "someList",
							Value: new("a,b,c"),
						},
						{
							Name:  "json",
							Value: new("{\"name\": \"john\"}"),
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", "someList=a\\,b\\,c", "--set", "json=\\{\"name\": \"john\"\\}", "--reset-values"}}},
		},
		{
			name: "backslash in value",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  "path",
							Value: new(`C:\temp\new`),
						},
						{
							Name:  "trailing",
							Value: new(`trailing\`),
						},
						{
							Name:  "list",
							Value: new(`a\,b`),
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", `path=C:\\temp\\new`, "--set", `trailing=trailing\\`, "--set", `list=a\\\,b`, "--reset-values"}}},
		},
		{
			name: "backslash in value list item",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:   "list",
							Values: []any{`z\`, "second"},
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", `list={z\\,second}`, "--reset-values"}}},
		},
		{
			name: "backslash in name is kept",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  `a\.b`,
							Value: new("v"),
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", `a\.b=v`, "--reset-values"}}},
		},
		{
			name: "backslash in env value",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					EnvValues: []SetValue{
						{
							Name:  "path",
							Value: new("HELMFILE_TEST_SET_PATH"),
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", `path=C:\\temp\\new`, "--reset-values"}}},
		},
		{
			name: "set single value from file",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  "foo",
							Value: new("FOO"),
						},
						{
							Name: "bar",
							File: "path/to/bar",
						},
						{
							Name:  "baz",
							Value: new("BAZ"),
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", "foo=FOO", "--set-file", "bar=path/to/bar", "--set", "baz=BAZ", "--reset-values"}}},
		},
		{
			name: "set single array value in an array",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name: "foo.bar[0]",
							Values: []any{
								"A",
								"B",
							},
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", "foo.bar[0]={A,B}", "--reset-values"}}},
		},
		{
			name: "set array of map values",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name: "source.helm.parameters",
							Values: []any{
								map[string]any{"name": "demo"},
								map[string]any{"version": "v2"},
							},
						},
					},
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--set", "source.helm.parameters={\\{\"name\":\"demo\"\\},\\{\"version\":\"v2\"\\}}", "--reset-values"}}},
		},
		{
			name: "post renderer helm 3",
			releases: []ReleaseSpec{
				{
					Name:         "releaseName",
					Chart:        "foo",
					PostRenderer: &postRenderer,
				},
			},
			helm:         &exectest.Helm{Helm3: true}, // Helm 3 keeps script paths unchanged
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--post-renderer", postRenderer, "--reset-values"}}},
		},
		{
			name: "post renderer helm 4",
			releases: []ReleaseSpec{
				{
					Name:         "releaseName",
					Chart:        "foo",
					PostRenderer: &postRenderer,
				},
			},
			helm:         &exectest.Helm{Helm4: true},                                                                            // Helm 4 converts script paths to plugin names
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--post-renderer", "foo", "--reset-values"}}}, // "foo.sh" -> "foo"
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			if errs := state.SyncReleases(&AffectedReleases{}, tt.helm, []string{}, 1); len(errs) > 0 {
				if len(errs) != len(tt.wantErrorMsgs) {
					t.Fatalf("Unexpected errors: %v\nExpected: %v", errs, tt.wantErrorMsgs)
				}
				var mismatch int
				for i := range tt.wantErrorMsgs {
					expected := tt.wantErrorMsgs[i]
					actual := errs[i].Error()
					if !reflect.DeepEqual(actual, expected) {
						t.Errorf("Unexpected error: expected=%v, got=%v", expected, actual)
					}
				}
				if mismatch > 0 {
					t.Fatalf("%d unexpected errors detected", mismatch)
				}
			}
			if !reflect.DeepEqual(tt.helm.Releases, tt.wantReleases) {
				t.Errorf("HelmState.SyncReleases() for [%s] = %v, want %v", tt.name, tt.helm.Releases, tt.wantReleases)
			}
		})
	}
}

func TestHelmState_SyncReleases_MissingValuesFileForUndesiredRelease(t *testing.T) {
	no := false
	tests := []struct {
		name          string
		release       ReleaseSpec
		listResult    helmexec.HelmReleaseOutput
		expectedError string
	}{
		{
			name: "should install",
			release: ReleaseSpec{
				Name:  "foo",
				Chart: "../../foo-bar",
			},
			listResult:    helmexec.HelmReleaseOutput{},
			expectedError: ``,
		},
		{
			name: "should upgrade",
			release: ReleaseSpec{
				Name:  "foo",
				Chart: "../../foo-bar",
			},
			listResult:    helmexec.HelmReleaseOutput{Chart: "foo-bar-2.0.4", Status: "deployed"},
			expectedError: ``,
		},
		{
			name: "should uninstall",
			release: ReleaseSpec{
				Name:      "foo",
				Chart:     "../../foo-bar",
				Installed: &no,
			},
			listResult:    helmexec.HelmReleaseOutput{Chart: "foo-bar-2.0.4", Status: "deployed"},
			expectedError: ``,
		},
		{
			name: "should fail installing due to missing values file",
			release: ReleaseSpec{
				Name:   "foo",
				Chart:  "../../foo-bar",
				Values: []any{"noexistent.values.yaml"},
			},
			listResult:    helmexec.HelmReleaseOutput{},
			expectedError: `failed processing release foo: values file matching "noexistent.values.yaml" does not exist in "."`,
		},
		{
			name: "should fail upgrading due to missing values file",
			release: ReleaseSpec{
				Name:   "foo",
				Chart:  "../../foo-bar",
				Values: []any{"noexistent.values.yaml"},
			},
			listResult:    helmexec.HelmReleaseOutput{Chart: "foo-bar-2.0.4", Status: "deployed"},
			expectedError: `failed processing release foo: values file matching "noexistent.values.yaml" does not exist in "."`,
		},
		{
			name: "should uninstall even when there is a missing values file",
			release: ReleaseSpec{
				Name:      "foo",
				Chart:     "../../foo-bar",
				Values:    []any{"noexistent.values.yaml"},
				Installed: &no,
			},
			listResult:    helmexec.HelmReleaseOutput{Chart: "foo-bar-2.0.4", Status: "deployed"},
			expectedError: ``,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				basePath:       ".",
				Releases:       []ReleaseSpec{tt.release},
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			fs := testhelper.NewTestFs(map[string]string{})
			state = injectFs(state, fs)
			helm := &exectest.Helm{
				Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
			}
			//simulate the helm.list call result
			helm.Lists[exectest.ListKey{Filter: "^" + tt.release.Name + "$"}] = tt.listResult

			affectedReleases := AffectedReleases{}
			errs := state.SyncReleases(&affectedReleases, helm, []string{}, 1)

			if tt.expectedError != "" {
				if len(errs) == 0 {
					t.Fatalf("expected error not occurred: expected=%s, got none", tt.expectedError)
				}
				if len(errs) != 1 {
					t.Fatalf("too many errors: expected %d, got %d: %v", 1, len(errs), errs)
				}
				err := errs[0]
				if err.Error() != tt.expectedError {
					t.Fatalf("unexpected error: expected=%s, got=%v", tt.expectedError, err)
				}
			} else {
				if len(errs) > 0 {
					t.Fatalf("unexpected error(s): expected=0, got=%d: %v", len(errs), errs)
				}
			}
		})
	}
}

func TestHelmState_SyncReleasesAffectedRealeases(t *testing.T) {
	no := false
	tests := []struct {
		name         string
		releases     []ReleaseSpec
		installed    []bool
		wantAffected exectest.Affected
	}{
		{
			name: "2 release",
			releases: []ReleaseSpec{
				{
					Name:  "releaseNameFoo",
					Chart: "foo",
				},
				{
					Name:  "releaseNameBar",
					Chart: "bar",
				},
			},
			wantAffected: exectest.Affected{
				Upgraded: []*exectest.Release{
					{Name: "releaseNameFoo", Flags: []string{}},
					{Name: "releaseNameBar", Flags: []string{}},
				},
				Deleted: nil,
				Failed:  nil,
			},
		},
		{
			name: "2 removed",
			releases: []ReleaseSpec{
				{
					Name:      "releaseNameFoo",
					Chart:     "foo",
					Installed: &no,
				},
				{
					Name:      "releaseNameBar",
					Chart:     "foo",
					Installed: &no,
				},
			},
			installed: []bool{true, true},
			wantAffected: exectest.Affected{
				Upgraded: nil,
				Deleted: []*exectest.Release{
					{Name: "releaseNameFoo", Flags: []string{}},
					{Name: "releaseNameBar", Flags: []string{}},
				},
				Failed: nil,
			},
		},
		{
			name: "2 errors",
			releases: []ReleaseSpec{
				{
					Name:  "releaseNameFoo-error",
					Chart: "foo",
				},
				{
					Name:  "releaseNameBar-error",
					Chart: "foo",
				},
			},
			wantAffected: exectest.Affected{
				Upgraded: nil,
				Deleted:  nil,
				Failed: []*exectest.Release{
					{Name: "releaseNameFoo-error", Flags: []string{}},
					{Name: "releaseNameBar-error", Flags: []string{}},
				},
			},
		},
		{
			name: "1 removed, 1 new, 1 error",
			releases: []ReleaseSpec{
				{
					Name:  "releaseNameFoo",
					Chart: "foo",
				},
				{
					Name:      "releaseNameBar",
					Chart:     "foo",
					Installed: &no,
				},
				{
					Name:  "releaseNameFoo-error",
					Chart: "foo",
				},
			},
			installed: []bool{true, true, true},
			wantAffected: exectest.Affected{
				Upgraded: []*exectest.Release{
					{Name: "releaseNameFoo", Flags: []string{}},
				},
				Deleted: []*exectest.Release{
					{Name: "releaseNameBar", Flags: []string{}},
				},
				Failed: []*exectest.Release{
					{Name: "releaseNameFoo-error", Flags: []string{}},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			helm := &exectest.Helm{
				Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
			}
			//simulate the release is already installed
			for i, release := range tt.releases {
				if tt.installed != nil && tt.installed[i] {
					helm.Lists[exectest.ListKey{Filter: "^" + release.Name + "$", Flags: "--uninstalling --deployed --failed --pending -o yaml"}] = helmexec.HelmReleaseOutput{Chart: release.Name, Status: "deployed"}
				}
			}

			affectedReleases := AffectedReleases{}
			if err := state.SyncReleases(&affectedReleases, helm, []string{}, 1); err != nil {
				if !testEq(affectedReleases.Failed, tt.wantAffected.Failed) {
					t.Errorf("HelmState.SynchAffectedRelease() error failed for [%s] = %v, want %v", tt.name, affectedReleases.Failed, tt.wantAffected.Failed)
				} //else expected error
			}
			if !testEq(affectedReleases.Upgraded, tt.wantAffected.Upgraded) {
				t.Errorf("HelmState.SynchAffectedRelease() upgrade failed for [%s] = %v, want %v", tt.name, affectedReleases.Upgraded, tt.wantAffected.Upgraded)
			}
			if !testEq(affectedReleases.Deleted, tt.wantAffected.Deleted) {
				t.Errorf("HelmState.SynchAffectedRelease() deleted failed for [%s] = %v, want %v", tt.name, affectedReleases.Deleted, tt.wantAffected.Deleted)
			}
		})
	}
}

func TestHelmState_SyncReleasesAffectedReleasesWithReinstallIfForbidden(t *testing.T) {
	no := false
	tests := []struct {
		name         string
		releases     []ReleaseSpec
		installed    []bool
		wantAffected exectest.Affected
	}{
		{
			name: "2 new",
			releases: []ReleaseSpec{
				{
					Name:           "releaseNameFoo-forbidden",
					Chart:          "foo",
					UpdateStrategy: "reinstallIfForbidden",
				},
				{
					Name:           "releaseNameBar-forbidden",
					Chart:          "foo",
					UpdateStrategy: "reinstallIfForbidden",
				},
			},
			wantAffected: exectest.Affected{
				Upgraded: []*exectest.Release{
					{Name: "releaseNameFoo-forbidden", Flags: []string{}},
					{Name: "releaseNameBar-forbidden", Flags: []string{}},
				},
				Reinstalled: nil,
				Deleted:     nil,
				Failed:      nil,
			},
		},
		{
			name: "1 removed, 1 new, 1 reinstalled first new",
			releases: []ReleaseSpec{
				{
					Name:           "releaseNameFoo-forbidden",
					Chart:          "foo",
					UpdateStrategy: "reinstallIfForbidden",
				},
				{
					Name:           "releaseNameBar",
					Chart:          "foo",
					UpdateStrategy: "reinstallIfForbidden",
					Installed:      &no,
				},
				{
					Name:           "releaseNameFoo-forbidden",
					Chart:          "foo",
					UpdateStrategy: "reinstallIfForbidden",
				},
			},
			installed: []bool{true, true, true},
			wantAffected: exectest.Affected{
				Upgraded: []*exectest.Release{
					{Name: "releaseNameFoo-forbidden", Flags: []string{}},
				},
				Reinstalled: []*exectest.Release{
					{Name: "releaseNameFoo-forbidden", Flags: []string{}},
				},
				Deleted: []*exectest.Release{
					{Name: "releaseNameBar", Flags: []string{}},
				},
				Failed: nil,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			helm := &exectest.Helm{
				Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
			}
			//simulate the release is already installed
			for i, release := range tt.releases {
				if tt.installed != nil && tt.installed[i] {
					helm.Lists[exectest.ListKey{Filter: "^" + release.Name + "$", Flags: "--uninstalling --deployed --failed --pending -o yaml"}] = helmexec.HelmReleaseOutput{Chart: release.Name, Status: "deployed"}
				}
			}

			affectedReleases := AffectedReleases{}
			if err := state.SyncReleases(&affectedReleases, helm, []string{}, 1); err != nil {
				if !testEq(affectedReleases.Failed, tt.wantAffected.Failed) {
					t.Errorf("HelmState.SyncReleases() error failed for [%s] = %v, want %v", tt.name, affectedReleases.Failed, tt.wantAffected.Failed)
				} //else expected error
			}
			if !testEq(affectedReleases.Upgraded, tt.wantAffected.Upgraded) {
				t.Errorf("HelmState.SyncReleases() upgrade failed for [%s] = %v, want %v", tt.name, affectedReleases.Upgraded, tt.wantAffected.Upgraded)
			}
			if !testEq(affectedReleases.Reinstalled, tt.wantAffected.Reinstalled) {
				t.Errorf("HelmState.SyncReleases() reinstalled failed for [%s] = %v, want %v", tt.name, affectedReleases.Reinstalled, tt.wantAffected.Reinstalled)
			}
			if !testEq(affectedReleases.Deleted, tt.wantAffected.Deleted) {
				t.Errorf("HelmState.SyncReleases() deleted failed for [%s] = %v, want %v", tt.name, affectedReleases.Deleted, tt.wantAffected.Deleted)
			}
		})
	}
}

func TestHelmState_SyncReleasesContinuesAfterFailedReinstall(t *testing.T) {
	// The hook command does not exist, so the hook fails when its event fires.
	failingHook := func(evt string) []event.Hook {
		return []event.Hook{{Events: []string{evt}, Command: "no-such-hook-command"}}
	}

	tests := []struct {
		name    string
		release ReleaseSpec
	}{
		{
			name:    "uninstall fails",
			release: ReleaseSpec{Name: "a-forbidden-error"},
		},
		{
			name:    "preuninstall hook fails",
			release: ReleaseSpec{Name: "a-forbidden", Hooks: failingHook("preuninstall")},
		},
		{
			name:    "postuninstall hook fails",
			release: ReleaseSpec{Name: "a-forbidden", Hooks: failingHook("postuninstall")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.release.Chart = "foo"
			tt.release.UpdateStrategy = UpdateStrategyReinstallIfForbidden
			state := &HelmState{
				Releases:       []ReleaseSpec{tt.release, {Name: "b", Chart: "foo"}},
				logger:         logger,
				fs:             filesystem.DefaultFileSystem(),
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			// The release already exists, so its upgrade is forbidden.
			helm := &exectest.Helm{Releases: []exectest.Release{{Name: tt.release.Name}}}

			affectedReleases := AffectedReleases{}
			done := make(chan []error, 1)
			go func() {
				done <- state.SyncReleases(&affectedReleases, helm, []string{}, 1)
			}()

			select {
			case errs := <-done:
				require.Len(t, errs, 1)
				require.ErrorContains(t, errs[0], "failed processing release "+tt.release.Name)
			case <-time.After(10 * time.Second):
				t.Fatal("SyncReleases() did not return after a failed reinstall")
			}
			assert.True(t, testEq(affectedReleases.Failed, []*exectest.Release{{Name: tt.release.Name}}), "failed: %v", affectedReleases.Failed)
			assert.True(t, testEq(affectedReleases.Upgraded, []*exectest.Release{{Name: "b"}}), "upgraded: %v", affectedReleases.Upgraded)
			assert.Empty(t, affectedReleases.Reinstalled)
		})
	}
}

func testEq(a []*ReleaseSpec, b []*exectest.Release) bool {
	// If one is nil, the other must also be nil.
	if (a == nil) != (b == nil) {
		return false
	}

	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i].Name != b[i].Name {
			return false
		}
	}

	return true
}

func TestGetDeployedVersion(t *testing.T) {
	tests := []struct {
		name             string
		release          ReleaseSpec
		listResult       helmexec.HelmReleaseOutput
		installedVersion string
	}{
		{
			name: "chart version",
			release: ReleaseSpec{
				Name:  "foo",
				Chart: "../../foo-bar",
			},
			listResult:       helmexec.HelmReleaseOutput{Chart: "foo-bar-2.0.4", Status: "deployed"},
			installedVersion: "2.0.4",
		},
		{
			name: "chart version with a dash",
			release: ReleaseSpec{
				Name:  "foo-bar",
				Chart: "registry/foo-bar",
			},
			listResult:       helmexec.HelmReleaseOutput{Chart: "foo-bar-1.0.0-alpha.1", Status: "deployed"},
			installedVersion: "1.0.0-alpha.1",
		},
		{
			name: "chart version with dash and plus",
			release: ReleaseSpec{
				Name:  "foo-bar",
				Chart: "registry/foo-bar",
			},
			listResult:       helmexec.HelmReleaseOutput{Chart: "foo-bar-1.0.0-alpha+001", Status: "deployed"},
			installedVersion: "1.0.0-alpha+001",
		},
		{
			name: "chart version with dash and release with dash",
			release: ReleaseSpec{
				Name:  "foo-bar",
				Chart: "registry/foo-bar",
			},
			listResult:       helmexec.HelmReleaseOutput{Chart: "foo-bar-1.0.0-alpha+001", Status: "deployed"},
			installedVersion: "1.0.0-alpha+001",
		},
		{
			name: "chart version from helm show chart",
			release: ReleaseSpec{
				Name:  "foo",
				Chart: "../../foo-bar",
			},
			listResult:       helmexec.HelmReleaseOutput{Chart: "foo-bar", Status: "deployed"},
			installedVersion: "3.2.0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       []ReleaseSpec{tt.release},
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}

			helm := &exectest.Helm{
				Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
			}
			// simulate the helm.list call result
			helm.Lists[exectest.ListKey{Filter: "^" + tt.release.Name + "$", Flags: "--uninstalling --deployed --failed --pending -o yaml"}] = tt.listResult

			affectedReleases := AffectedReleases{}
			state.SyncReleases(&affectedReleases, helm, []string{}, 1)

			if state.Releases[0].installedVersion != tt.installedVersion {
				t.Errorf("HelmState.TestGetDeployedVersion() failed for [%s] = %v, want %v", tt.name, state.Releases[0].installedVersion, tt.installedVersion)
			}
		})
	}
}

// historyHelm adds helmexec.ReleaseHistoryReader to exectest.Helm, so that the
// post-sync version probe takes the `helm history` path instead of `helm list`.
type historyHelm struct {
	*exectest.Helm
	revisions map[string]helmexec.HelmReleaseOutput
	calls     []string
}

func (h *historyHelm) LatestRevision(_ helmexec.HelmContext, name string, flags ...string) (helmexec.HelmReleaseOutput, error) {
	h.calls = append(h.calls, strings.TrimSpace(name+" "+strings.Join(flags, " ")))
	return h.revisions[name], nil
}

func TestGetDeployedVersion_PrefersHelmHistory(t *testing.T) {
	tests := []struct {
		name             string
		release          ReleaseSpec
		revision         helmexec.HelmReleaseOutput
		installedVersion string
		wantCall         string
	}{
		{
			name:             "chart version from latest revision",
			release:          ReleaseSpec{Name: "foo", Chart: "registry/foo-bar", Namespace: "ns"},
			revision:         helmexec.HelmReleaseOutput{Chart: "foo-bar-1.2.3", Status: "deployed"},
			installedVersion: "1.2.3",
			wantCall:         "foo --namespace ns",
		},
		{
			name:             "kube context is passed through",
			release:          ReleaseSpec{Name: "foo", Chart: "registry/foo-bar", KubeContext: "ctx"},
			revision:         helmexec.HelmReleaseOutput{Chart: "foo-bar-1.0.0-alpha+001", Status: "deployed"},
			installedVersion: "1.0.0-alpha+001",
			wantCall:         "foo --kube-context ctx",
		},
		{
			name:             "falls back to helm show chart",
			release:          ReleaseSpec{Name: "foo", Chart: "../../foo-bar"},
			revision:         helmexec.HelmReleaseOutput{Chart: "foo-bar", Status: "deployed"},
			installedVersion: "3.2.0",
			wantCall:         "foo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       []ReleaseSpec{tt.release},
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}

			helm := &historyHelm{
				// Any `helm list` call fails: the version must come from `helm history`.
				Helm: &exectest.Helm{
					Lists:                map[exectest.ListKey]helmexec.HelmReleaseOutput{},
					FailOnUnexpectedList: true,
				},
				revisions: map[string]helmexec.HelmReleaseOutput{tt.release.Name: tt.revision},
			}

			affectedReleases := AffectedReleases{}
			if errs := state.SyncReleases(&affectedReleases, helm, []string{}, 1); len(errs) > 0 {
				t.Fatalf("unexpected sync errors: %v", errs)
			}

			if got := state.Releases[0].installedVersion; got != tt.installedVersion {
				t.Errorf("installedVersion = %q, want %q", got, tt.installedVersion)
			}
			if want := []string{tt.wantCall}; !reflect.DeepEqual(helm.calls, want) {
				t.Errorf("LatestRevision calls = %q, want %q", helm.calls, want)
			}
		})
	}
}

func TestHelmState_DiffReleases(t *testing.T) {
	tests := []struct {
		name         string
		releases     []ReleaseSpec
		helm         *exectest.Helm
		wantReleases []exectest.Release
	}{
		{
			name: "normal release",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:         &exectest.Helm{},
			wantReleases: []exectest.Release{{Name: "releaseName", Flags: []string{"--reset-values"}}},
		},
		{
			name: "escaped values",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  "someList",
							Value: new("a,b,c"),
						},
						{
							Name:  "json",
							Value: new("{\"name\": \"john\"}"),
						},
					},
				},
			},
			helm: &exectest.Helm{},
			wantReleases: []exectest.Release{
				{Name: "releaseName", Flags: []string{"--set", "someList=a\\,b\\,c", "--set", "json=\\{\"name\": \"john\"\\}", "--reset-values"}},
			},
		},
		{
			name: "set single value from file",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name:  "foo",
							Value: new("FOO"),
						},
						{
							Name: "bar",
							File: "path/to/bar",
						},
						{
							Name:  "baz",
							Value: new("BAZ"),
						},
					},
				},
			},
			helm: &exectest.Helm{},
			wantReleases: []exectest.Release{
				{Name: "releaseName", Flags: []string{"--set", "foo=FOO", "--set-file", "bar=path/to/bar", "--set", "baz=BAZ", "--reset-values"}},
			},
		},
		{
			name: "set single array value in an array",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					SetValues: []SetValue{
						{
							Name: "foo.bar[0]",
							Values: []any{
								"A",
								"B",
							},
						},
					},
				},
			},
			helm: &exectest.Helm{},
			wantReleases: []exectest.Release{
				{Name: "releaseName", Flags: []string{"--set", "foo.bar[0]={A,B}", "--reset-values"}},
			},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			_, errs := state.DiffReleases(tt.helm, []string{}, 1, false, false, false, []string{}, false, false, false, false, false)
			if len(errs) > 0 {
				t.Errorf("unexpected error: %v", errs)
			}
			if !reflect.DeepEqual(tt.helm.Diffed, tt.wantReleases) {
				t.Errorf("HelmState.DiffReleases() for [%s] = %v, want %v", tt.name, tt.helm.Releases, tt.wantReleases)
			}
		})
	}
}

func TestHelmState_DiffFlags(t *testing.T) {
	enable := true
	disable := false

	tests := []struct {
		name             string
		defaults         HelmSpec
		stateKubeVersion string
		releases         []ReleaseSpec
		helm             *exectest.Helm
		wantDiffFlags    []string
		diffOpts         *DiffOpts
	}{
		{
			name:     "release with api version and kubeversion",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:        "releaseName",
					Chart:       "foo",
					KubeVersion: "1.21",
					ApiVersions: []string{"helmfile.test/v1", "helmfile.test/v2"},
				},
			},
			helm:          &exectest.Helm{},
			wantDiffFlags: []string{"--api-versions", "helmfile.test/v1", "--api-versions", "helmfile.test/v2", "--kube-version", "1.21"},
		},
		{
			name:     "detected kubeversion is passed when none is configured",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.30.2"},
		},
		{
			name:     "release kubeversion beats the detected kubeversion",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:        "releaseName",
					Chart:       "foo",
					KubeVersion: "1.28",
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.28"},
		},
		{
			name:     "release disableAutoDetectedKubeVersionForDiff=true passes the release kubeversion, not the detected one",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:                                  "releaseName",
					Chart:                                 "foo",
					KubeVersion:                           "1.27",
					DisableAutoDetectedKubeVersionForDiff: &enable,
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.27"},
		},
		{
			name:             "release disableAutoDetectedKubeVersionForDiff=true passes the top-level kubeversion, not the detected one",
			defaults:         HelmSpec{},
			stateKubeVersion: "1.26",
			releases: []ReleaseSpec{
				{
					Name:                                  "releaseName",
					Chart:                                 "foo",
					DisableAutoDetectedKubeVersionForDiff: &enable,
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.26"},
		},
		{
			name:     "release disableAutoDetectedKubeVersionForDiff=true passes no kube-version when none is configured",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:                                  "releaseName",
					Chart:                                 "foo",
					DisableAutoDetectedKubeVersionForDiff: &enable,
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: nil,
		},
		{
			name:             "helmDefaults disableAutoDetectedKubeVersionForDiff=true passes the top-level kubeversion, not the detected one",
			defaults:         HelmSpec{DisableAutoDetectedKubeVersionForDiff: &enable},
			stateKubeVersion: "1.26",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.26"},
		},
		{
			name:     "helmDefaults disableAutoDetectedKubeVersionForDiff=true passes no kube-version when none is configured",
			defaults: HelmSpec{DisableAutoDetectedKubeVersionForDiff: &enable},
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: nil,
		},
		{
			name:     "release disableAutoDetectedKubeVersionForDiff=false overrides helmDefaults=true so the detected kubeversion is passed",
			defaults: HelmSpec{DisableAutoDetectedKubeVersionForDiff: &enable},
			releases: []ReleaseSpec{
				{
					Name:                                  "releaseName",
					Chart:                                 "foo",
					DisableAutoDetectedKubeVersionForDiff: &disable,
				},
			},
			helm:          &exectest.Helm{},
			diffOpts:      &DiffOpts{DetectedKubeVersion: "1.30.2"},
			wantDiffFlags: []string{"--kube-version", "1.30.2"},
		},
		{
			name:     "release with kubeversion and plain http which is ignored",
			defaults: HelmSpec{},
			releases: []ReleaseSpec{
				{
					Name:        "releaseName",
					Chart:       "foo",
					KubeVersion: "1.21",
					PlainHttp:   true,
				},
			},
			helm:          &exectest.Helm{},
			wantDiffFlags: []string{"--kube-version", "1.21"},
		},
		{
			name:     "release with enable-dns",
			defaults: HelmSpec{EnableDNS: false},
			releases: []ReleaseSpec{
				{
					Name:      "releaseName",
					Chart:     "foo",
					EnableDNS: &enable,
				},
			},
			helm:          &exectest.Helm{},
			wantDiffFlags: []string{"--enable-dns"},
		},
		{
			name:     "release with disable-dns override",
			defaults: HelmSpec{EnableDNS: true},
			releases: []ReleaseSpec{
				{
					Name:      "releaseName",
					Chart:     "foo",
					EnableDNS: &disable,
				},
			},
			helm:          &exectest.Helm{},
			wantDiffFlags: nil,
		},
		{
			name:     "release with enable-dns from default",
			defaults: HelmSpec{EnableDNS: true},
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:          &exectest.Helm{},
			wantDiffFlags: []string{"--enable-dns"},
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				HelmDefaults:   tt.defaults,
				KubeVersion:    tt.stateKubeVersion,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			for j := range tt.releases {
				flags, _, errs := state.flagsForDiff(tt.helm, &tt.releases[j], false, 1, tt.diffOpts)
				if errs != nil {
					t.Errorf("unexpected error: %v", errs)
				}
				if !reflect.DeepEqual(flags, tt.wantDiffFlags) {
					t.Errorf("HelmState.flagsForDiff() for [%s][%s] = %v, want %v", tt.name, tt.releases[j].Name, flags, tt.wantDiffFlags)
				}
			}
		})
	}
}

func TestHelmState_SyncReleasesCleanup(t *testing.T) {
	tests := []struct {
		name                    string
		releases                []ReleaseSpec
		helm                    *exectest.Helm
		expectedNumRemovedFiles int
	}{
		{
			name: "normal release",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 0,
		},
		{
			name: "inline values",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					Values: []any{
						map[any]any{
							"someList": "a,b,c",
						},
					},
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 1,
		},
		{
			name: "inline values and values file",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					Values: []any{
						map[any]any{
							"someList": "a,b,c",
						},
						"someFile",
					},
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 2,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			numRemovedFiles := 0
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			testfs := testhelper.NewTestFs(map[string]string{
				"/path/to/someFile": `foo: FOO`,
			})
			testfs.DeleteFile = func(f string) error {
				numRemovedFiles += 1
				return nil
			}
			state = injectFs(state, testfs)
			if errs := state.SyncReleases(&AffectedReleases{}, tt.helm, []string{}, 1); len(errs) > 0 {
				t.Errorf("unexpected errors: %v", errs)
			}

			if errs := state.Clean(); len(errs) > 0 {
				t.Errorf("unexpected errors: %v", errs)
			}

			if numRemovedFiles != tt.expectedNumRemovedFiles {
				t.Errorf("unexpected number of removed files: expected %d, got %d", tt.expectedNumRemovedFiles, numRemovedFiles)
			}
		})
	}
}

func TestHelmState_DiffReleasesCleanup(t *testing.T) {
	tests := []struct {
		name                    string
		releases                []ReleaseSpec
		helm                    *exectest.Helm
		expectedNumRemovedFiles int
	}{
		{
			name: "normal release",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 0,
		},
		{
			name: "inline values",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					Values: []any{
						map[any]any{
							"someList": "a,b,c",
						},
					},
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 1,
		},
		{
			name: "inline values and values file",
			releases: []ReleaseSpec{
				{
					Name:  "releaseName",
					Chart: "foo",
					Values: []any{
						map[any]any{
							"someList": "a,b,c",
						},
						"someFile",
					},
				},
			},
			helm:                    &exectest.Helm{},
			expectedNumRemovedFiles: 2,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			numRemovedFiles := 0
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			testfs := testhelper.NewTestFs(map[string]string{
				"/path/to/someFile": `foo: bar
`,
			})
			testfs.DeleteFile = func(f string) error {
				numRemovedFiles += 1
				return nil
			}
			state = injectFs(state, testfs)
			if _, errs := state.DiffReleases(tt.helm, []string{}, 1, false, false, false, []string{}, false, false, false, false, false); len(errs) > 0 {
				t.Errorf("unexpected errors: %v", errs)
			}

			if errs := state.Clean(); len(errs) > 0 {
				t.Errorf("unexpected errors: %v", errs)
			}

			if numRemovedFiles != tt.expectedNumRemovedFiles {
				t.Errorf("unexpected number of removed files: expected %d, got %d", tt.expectedNumRemovedFiles, numRemovedFiles)
			}
		})
	}
}

func TestHelmState_UpdateDeps(t *testing.T) {
	helm := &exectest.Helm{
		UpdateDepsCallbacks: map[string]func(string) error{},
	}

	var generatedDir string
	tempDir := func(dir, prefix string) (string, error) {
		var err error
		generatedDir, err = os.MkdirTemp(dir, prefix)
		if err != nil {
			return "", err
		}
		// nolint: unparam
		helm.UpdateDepsCallbacks[generatedDir] = func(chart string) error {
			content := []byte(`dependencies:
- name: envoy
  repository: https://kubernetes-charts.storage.googleapis.com
  version: 1.5.0
- name: envoy
  repository: https://kubernetes-charts.storage.googleapis.com
  version: 1.4.0
digest: sha256:8194b597c85bb3d1fee8476d4a486e952681d5c65f185ad5809f2118bc4079b5
generated: 2019-05-16T15:42:45.50486+09:00
`)
			filename := filepath.Join(generatedDir, "Chart.lock")
			logger.Debugf("test: writing %s: %s", filename, content)
			return os.WriteFile(filename, content, 0644)
		}
		return generatedDir, nil
	}

	logger := helmexec.NewLogger(io.Discard, "debug")
	basePath := filepath.ToSlash(t.TempDir())
	state := &HelmState{
		basePath: basePath,
		FilePath: filepath.Join(basePath, "helmfile.yaml"),
		Releases: []ReleaseSpec{
			{
				Chart: "/example",
			},
			{
				Chart: "./example",
			},
			{
				Chart: "published/deeper",
			},
			{
				Chart:   "stable/envoy",
				Version: "1.5.0",
			},
			{
				Chart:   "stable/envoy",
				Version: "1.4.0",
			},
		},
		Repositories: []RepositorySpec{
			{
				Name: "stable",
				URL:  "https://kubernetes-charts.storage.googleapis.com",
			},
		},
		tempDir: tempDir,
		logger:  logger,
	}

	fs := testhelper.NewTestFs(map[string]string{
		"/example/Chart.yaml":                         `foo: FOO`,
		filepath.Join(basePath, "example/Chart.yaml"): `foo: FOO`,
	})
	fs.Cwd = basePath
	state = injectFs(state, fs)
	errs := state.UpdateDeps(helm, false, false)

	want := []string{"/example", filepath.Join(basePath, "example"), generatedDir}
	if !reflect.DeepEqual(helm.Charts, want) {
		t.Errorf("HelmState.UpdateDeps() = %v, want %v", helm.Charts, want)
	}
	if len(errs) != 0 {
		t.Errorf("HelmState.UpdateDeps() - unexpected %d errors: %v", len(errs), errs)
	}

	resolved, err := state.ResolveDeps()
	if err != nil {
		t.Errorf("HelmState.ResolveDeps() - unexpected error: %v", err)
	}

	if resolved.Releases[3].Version != "1.5.0" {
		t.Errorf("HelmState.ResolveDeps() - unexpected version number: expected=1.5.0, got=%s", resolved.Releases[5].Version)
	}
	if resolved.Releases[4].Version != "1.4.0" {
		t.Errorf("HelmState.ResolveDeps() - unexpected version number: expected=1.4.0, got=%s", resolved.Releases[6].Version)
	}
}

func TestHelmState_UpdateDeps_LocalChartOutsideWorkingDirectory(t *testing.T) {
	// helmfile.d with several files does not change into the directory of each
	// file, so the working directory differs from the base path.
	root := filepath.ToSlash(t.TempDir())
	basePath := root + "/helmfile.d"
	helm := &exectest.Helm{}
	state := &HelmState{
		basePath: basePath,
		FilePath: basePath + "/apps.yaml",
		Releases: []ReleaseSpec{
			{Name: "dotted", Chart: "../charts/app"},
			{Name: "plain", Chart: "charts/other"},
		},
		logger: helmexec.NewLogger(io.Discard, "debug"),
	}

	fs := testhelper.NewTestFs(map[string]string{
		root + "/charts/app/Chart.yaml":       `name: app`,
		basePath + "/charts/other/Chart.yaml": `name: other`,
	})
	fs.Cwd = root
	state = injectFs(state, fs)

	errs := state.UpdateDeps(helm, false, false)
	require.Empty(t, errs)
	assert.Equal(t, []string{
		filepath.Join(root, "charts", "app"),
		filepath.Join(basePath, "charts", "other"),
	}, helm.Charts)
}

// A release built by chartify from `dependencies` has no chart of its own, so
// nothing is updated for it, not even when the helmfile sits in a chart.
func TestHelmState_UpdateDeps_ReleaseWithoutChart(t *testing.T) {
	basePath := filepath.ToSlash(t.TempDir())
	helm := &exectest.Helm{}
	state := &HelmState{
		basePath: basePath,
		FilePath: basePath + "/helmfile.yaml",
		Releases: []ReleaseSpec{
			{Name: "app", Dependencies: []Dependency{{Chart: "stable/foo"}}},
		},
		logger: helmexec.NewLogger(io.Discard, "debug"),
	}

	fs := testhelper.NewTestFs(map[string]string{
		basePath + "/Chart.yaml": `name: colocated`,
	})
	fs.Cwd = basePath
	state = injectFs(state, fs)

	require.Empty(t, state.UpdateDeps(helm, false, false))
	assert.Empty(t, helm.Charts)
}

func TestHelmState_UpdateDeps_OCIUnderscores(t *testing.T) {
	helm := &exectest.Helm{
		UpdateDepsCallbacks: map[string]func(string) error{},
	}

	var generatedDir string
	var generatedChartYaml string
	tempDir := func(dir, prefix string) (string, error) {
		var err error
		generatedDir, err = os.MkdirTemp(dir, prefix)
		if err != nil {
			return "", err
		}
		helm.UpdateDepsCallbacks[generatedDir] = func(string) error {
			// Read the Chart.yaml that helmfile generated to verify its content
			chartYamlBytes, readErr := os.ReadFile(filepath.Join(generatedDir, "Chart.yaml"))
			if readErr == nil {
				generatedChartYaml = string(chartYamlBytes)
			}
			// Simulate helm writing Chart.lock with the basename as dependency name
			content := []byte(`dependencies:
- name: example
  repository: oci://harbor.custom.com/path_with_underscores
  version: 1.0.0
digest: sha256:abc123def456
generated: 2023-08-01T23:04:02Z
`)
			return os.WriteFile(filepath.Join(generatedDir, "Chart.lock"), content, 0644)
		}
		return generatedDir, nil
	}

	logger := helmexec.NewLogger(io.Discard, "debug")
	basePath := filepath.ToSlash(t.TempDir())
	state := &HelmState{
		basePath: basePath,
		FilePath: filepath.Join(basePath, "helmfile.yaml"),
		Releases: []ReleaseSpec{
			{
				Name:      "example",
				Chart:     "myrepo/path_with_underscores/example",
				Version:   "1.0.0",
				Namespace: "myns",
			},
		},
		Repositories: []RepositorySpec{
			{
				Name: "myrepo",
				URL:  "harbor.custom.com",
				OCI:  true,
			},
		},
		tempDir: tempDir,
		logger:  logger,
	}

	fs := testhelper.NewTestFs(map[string]string{})
	fs.Cwd = basePath
	state = injectFs(state, fs)
	errs := state.UpdateDeps(helm, false, false)
	if len(errs) != 0 {
		t.Fatalf("HelmState.UpdateDeps() - unexpected %d errors: %v", len(errs), errs)
	}

	// Verify the generated Chart.yaml has basename as name and path prefix in repository
	assert.Contains(t, generatedChartYaml, "name: example")
	assert.Contains(t, generatedChartYaml, "repository: oci://harbor.custom.com/path_with_underscores")
	// It should NOT contain the full path as the name
	assert.NotContains(t, generatedChartYaml, "name: path_with_underscores/example")

	// Verify the lock file was written with the correct resolved version
	resolved, err := state.ResolveDeps()
	assert.NoError(t, err)
	assert.Equal(t, "1.0.0", resolved.Releases[0].Version)
}

func TestHelmState_ResolveDeps_OCIUnderscores_BackwardCompat(t *testing.T) {
	logger := helmexec.NewLogger(io.Discard, "debug")
	basePath := filepath.ToSlash(t.TempDir())

	// Old-format lock file using the full path as the dependency name
	oldLockContent := `version: 0.155.0
dependencies:
- name: path_with_underscores/example
  repository: oci://harbor.custom.com
  version: 1.0.0
digest: sha256:abc123
generated: 2023-08-01T23:04:02Z
`
	lockPath := filepath.Join(basePath, "helmfile.lock")
	err := os.WriteFile(lockPath, []byte(oldLockContent), 0644)
	require.NoError(t, err)

	state := &HelmState{
		basePath: basePath,
		FilePath: filepath.Join(basePath, "helmfile.yaml"),
		Releases: []ReleaseSpec{
			{
				Name:    "example",
				Chart:   "myrepo/path_with_underscores/example",
				Version: "1.0.0",
			},
		},
		Repositories: []RepositorySpec{
			{
				Name: "myrepo",
				URL:  "harbor.custom.com",
				OCI:  true,
			},
		},
		logger: logger,
	}

	fs := testhelper.NewTestFs(map[string]string{})
	fs.Cwd = basePath
	state = injectFs(state, fs)

	resolved, err := state.ResolveDeps()
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", resolved.Releases[0].Version,
		"old lock file with full-path name should still resolve via backward-compat fallback")
}

func TestHelmState_ResolveDeps_SameChartPinnedAndUnpinned(t *testing.T) {
	logger := helmexec.NewLogger(io.Discard, "debug")

	// What `helmfile deps` writes for the releases below: one entry per distinct
	// version, in the order of the releases.
	lockContent := `version: 1.1.0
dependencies:
- name: elasticsearch
  repository: https://helm.elastic.co/
  version: 7.17.3
- name: elasticsearch
  repository: https://helm.elastic.co/
  version: 8.5.1
digest: sha256:abc123
generated: 2024-09-12T20:26:45Z
`

	state := &HelmState{
		basePath: "/src",
		FilePath: "/src/helmfile.yaml",
		Releases: []ReleaseSpec{
			{Name: "elasticsearch7", Chart: "elastic/elasticsearch", Version: "7.17.3"},
			{Name: "elasticsearch8", Chart: "elastic/elasticsearch", Version: "8.5.1"},
			{Name: "elasticsearchempty", Chart: "elastic/elasticsearch"},
		},
		Repositories: []RepositorySpec{
			{Name: "elastic", URL: "https://helm.elastic.co/"},
		},
		logger: logger,
	}

	fs := testhelper.NewTestFs(map[string]string{
		"/src/helmfile.lock": lockContent,
	})
	fs.Cwd = "/src"
	state = injectFs(state, fs)

	resolved, err := state.ResolveDeps()
	require.NoError(t, err)
	assert.Equal(t, "7.17.3", resolved.Releases[0].Version)
	assert.Equal(t, "8.5.1", resolved.Releases[1].Version)
	assert.Equal(t, "8.5.1", resolved.Releases[2].Version,
		"a release without a version must get the latest locked version, not another release's older pin")
}

func TestHelmState_ResolveDeps_SameChartNameInDifferentRepositories(t *testing.T) {
	repositories := []RepositorySpec{
		{Name: "team-a", URL: "https://a.example.com/charts"},
		{Name: "team-b", URL: "https://b.example.com/charts"},
		{Name: "oci", URL: "registry.example.com", OCI: true},
		{Name: "oci-mirror", URL: "mirror.example.com", OCI: true},
	}

	tests := []struct {
		name     string
		locked   []ResolvedChartDependency
		releases []ReleaseSpec
		// unselected are the releases that a selector has removed from releases
		unselected []ReleaseSpec
		want       []string
		wantErr    string
	}{
		{
			name: "oci and http repositories",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
				{ChartName: "app", Repository: "https://b.example.com/charts", Version: "9.0.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "a-range", Chart: "oci/a/app", Version: ">=1.0.0"},
				{Name: "b", Chart: "team-b/app"},
			},
			want: []string{"1.4.0", "1.4.0", "9.0.0"},
		},
		{
			name: "oci charts with the same last path segment",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
				{ChartName: "app", Repository: "oci://registry.example.com/b", Version: "9.0.0"},
				{ChartName: "app", Repository: "oci://registry.example.com", Version: "5.0.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "b", Chart: "oci/b/app"},
				{Name: "root", Chart: "oci/app"},
			},
			want: []string{"1.4.0", "9.0.0", "5.0.0"},
		},
		{
			name: "old lock file with the full oci path as the name",
			locked: []ResolvedChartDependency{
				{ChartName: "a/app", Repository: "oci://registry.example.com", Version: "1.4.0"},
				{ChartName: "app", Repository: "https://b.example.com/charts", Version: "9.0.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "b", Chart: "team-b/app"},
			},
			want: []string{"1.4.0", "9.0.0"},
		},
		{
			name: "repository url changed since the lock file was written",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "https://old.example.com/charts", Version: "1.4.0"},
			},
			releases: []ReleaseSpec{{Name: "a", Chart: "team-a/app"}},
			want:     []string{"1.4.0"},
		},
		{
			name: "lock file without repositories",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Version: "1.4.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "team-a/app"},
				{Name: "oci", Chart: "oci/a/app"},
			},
			want: []string{"1.4.0", "1.4.0"},
		},
		{
			name: "only another repository has a version that satisfies the constraint",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
				{ChartName: "app", Repository: "https://b.example.com/charts", Version: "9.0.0"},
			},
			releases: []ReleaseSpec{{Name: "a", Chart: "oci/a/app", Version: ">=2.0.0"}},
			wantErr:  "no resolved dependency found for \"app\"",
		},
		{
			name: "release added since the lock file was written",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "b", Chart: "oci/b/app"},
			},
			wantErr: "no resolved dependency found for \"b/app\"",
		},
		{
			name: "only the release added since the lock file was written is selected",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
			},
			releases:   []ReleaseSpec{{Name: "b", Chart: "oci/b/app"}},
			unselected: []ReleaseSpec{{Name: "a", Chart: "oci/a/app"}},
			wantErr:    "no resolved dependency found for \"b/app\"",
		},
		{
			name: "release added since an old lock file with the full oci path was written",
			locked: []ResolvedChartDependency{
				{ChartName: "a/app", Repository: "oci://registry.example.com", Version: "1.4.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "mirror", Chart: "oci-mirror/a/app"},
			},
			wantErr: "no resolved dependency found for \"a/app\"",
		},
		{
			name: "release added with the exact version locked for another repository",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "oci://registry.example.com/a", Version: "1.4.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "oci/a/app"},
				{Name: "b", Chart: "oci/b/app", Version: "1.4.0"},
			},
			want: []string{"1.4.0", "1.4.0"},
		},
		{
			name: "one of the repository urls changed since the lock file was written",
			locked: []ResolvedChartDependency{
				{ChartName: "app", Repository: "https://old.example.com/charts", Version: "1.4.0"},
				{ChartName: "app", Repository: "https://b.example.com/charts", Version: "9.0.0"},
			},
			releases: []ReleaseSpec{
				{Name: "a", Chart: "team-a/app"},
				{Name: "b", Chart: "team-b/app"},
			},
			want: []string{"1.4.0", "9.0.0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lock, err := yaml.Marshal(ChartLockedRequirements{Version: "1.1.0", ResolvedDependencies: tt.locked})
			require.NoError(t, err)

			state := &HelmState{
				basePath:     "/src",
				FilePath:     "/src/helmfile.yaml",
				Releases:     tt.releases,
				Repositories: repositories,
				logger:       helmexec.NewLogger(io.Discard, "debug"),
			}
			if len(tt.unselected) > 0 {
				state.OrginReleases = slices.Concat(tt.unselected, tt.releases)
			}

			fs := testhelper.NewTestFs(map[string]string{"/src/helmfile.lock": string(lock)})
			fs.Cwd = "/src"
			state = injectFs(state, fs)

			resolved, err := state.ResolveDeps()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			got := make([]string, 0, len(resolved.Releases))
			for _, r := range resolved.Releases {
				got = append(got, r.Version)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestHelmState_ResolveDeps_NoLockFile(t *testing.T) {
	logger := helmexec.NewLogger(io.Discard, "debug")
	state := &HelmState{
		basePath: "/src",
		FilePath: "/src/helmfile.yaml",
		Releases: []ReleaseSpec{
			{
				Chart: "./..",
			},
			{
				Chart: "../examples",
			},
			{
				Chart: "../../helmfile",
			},
			{
				Chart: "published",
			},
			{
				Chart: "published/deeper",
			},
			{
				Chart: "stable/envoy",
			},
		},
		Repositories: []RepositorySpec{
			{
				Name: "stable",
				URL:  "https://kubernetes-charts.storage.googleapis.com",
			},
		},
		logger: logger,
		fs: &filesystem.FileSystem{
			ReadFile: func(f string) ([]byte, error) {
				if f != filepath.Join("/src", "helmfile.lock") {
					return nil, fmt.Errorf("stub: unexpected file: %s", f)
				}
				return nil, os.ErrNotExist
			},
		},
	}

	_, err := state.ResolveDeps()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestHelmState_ResolveDeps_NoLockFile_WithCustomLockFile(t *testing.T) {
	logger := helmexec.NewLogger(io.Discard, "debug")
	state := &HelmState{
		basePath: "/src",
		FilePath: "/src/helmfile.yaml",
		LockFile: "custom-lock-file",
		Releases: []ReleaseSpec{
			{
				Chart: "./..",
			},
			{
				Chart: "../examples",
			},
			{
				Chart: "../../helmfile",
			},
			{
				Chart: "published",
			},
			{
				Chart: "published/deeper",
			},
			{
				Chart: "stable/envoy",
			},
		},
		Repositories: []RepositorySpec{
			{
				Name: "stable",
				URL:  "https://kubernetes-charts.storage.googleapis.com",
			},
		},
		logger: logger,
		fs: &filesystem.FileSystem{
			ReadFile: func(f string) ([]byte, error) {
				if f != filepath.Join("/src", "custom-lock-file") {
					return nil, fmt.Errorf("stub: unexpected file: %s", f)
				}
				return nil, os.ErrNotExist
			},
		},
	}

	_, err := state.ResolveDeps()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}
func TestHelmState_ReleaseStatuses(t *testing.T) {
	tests := []struct {
		name     string
		releases []ReleaseSpec
		helm     *exectest.Helm
		want     []exectest.Release
		wantErr  bool
	}{
		{
			name: "happy path",
			releases: []ReleaseSpec{
				{
					Name: "releaseA",
				},
			},
			helm: &exectest.Helm{},
			want: []exectest.Release{
				{Name: "releaseA", Flags: []string{}},
			},
		},
		{
			name: "happy path",
			releases: []ReleaseSpec{
				{
					Name: "error",
				},
			},
			helm:    &exectest.Helm{},
			wantErr: true,
		},
		{
			name: "complain missing values file for desired release",
			releases: []ReleaseSpec{
				{
					Name: "error",
					Values: []any{
						"foo.yaml",
					},
				},
			},
			helm:    &exectest.Helm{},
			wantErr: true,
		},
		{
			name: "should not complain missing values file for undesired release",
			releases: []ReleaseSpec{
				{
					Name: "error",
					Values: []any{
						"foo.yaml",
					},
					Installed: new(false),
				},
			},
			helm:    &exectest.Helm{},
			wantErr: false,
		},
	}
	for i := range tests {
		tt := tests[i]
		f := func(t *testing.T) {
			state := &HelmState{
				Releases: tt.releases,
				logger:   logger,
				fs: &filesystem.FileSystem{
					FileExists: func(f string) (bool, error) {
						if f != "foo.yaml" {
							return false, fmt.Errorf("unexpected file: %s", f)
						}
						return true, nil
					},
					ReadFile: func(f string) ([]byte, error) {
						if f != "foo.yaml" {
							return nil, fmt.Errorf("unexpected file: %s", f)
						}
						return []byte{}, nil
					},
				},
			}
			errs := state.ReleaseStatuses(tt.helm, 1)
			if (errs != nil) != tt.wantErr {
				t.Errorf("ReleaseStatuses() for %s error = %v, wantErr %v", tt.name, errs, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(tt.helm.Releases, tt.want) {
				t.Errorf("HelmState.ReleaseStatuses() for [%s] = %v, want %v", tt.name, tt.helm.Releases, tt.want)
			}
		}
		t.Run(tt.name, f)
	}
}

func TestHelmState_TestReleasesNoCleanUp(t *testing.T) {
	tests := []struct {
		name     string
		cleanup  bool
		releases []ReleaseSpec
		helm     *exectest.Helm
		want     []exectest.Release
		wantErr  bool
	}{
		{
			name: "happy path",
			releases: []ReleaseSpec{
				{
					Name: "releaseA",
				},
			},
			helm: &exectest.Helm{},
			want: []exectest.Release{{Name: "releaseA", Flags: []string{"--timeout", "1s"}}},
		},
		{
			name:    "do cleanup",
			cleanup: true,
			releases: []ReleaseSpec{
				{
					Name: "releaseB",
				},
			},
			helm: &exectest.Helm{},
			want: []exectest.Release{{Name: "releaseB", Flags: []string{"--timeout", "1s"}}},
		},
		{
			// helm test takes no chart, so it has none of the chart download flags
			name: "plainHttp and insecureSkipTLSVerify are not passed",
			releases: []ReleaseSpec{
				{
					Name:      "releaseC",
					PlainHttp: true,
				},
				{
					Name:                  "releaseD",
					InsecureSkipTLSVerify: true,
				},
			},
			helm: &exectest.Helm{},
			want: []exectest.Release{
				{Name: "releaseC", Flags: []string{"--timeout", "1s"}},
				{Name: "releaseD", Flags: []string{"--timeout", "1s"}},
			},
		},
		{
			// helm test takes no chart, but it still talks to the cluster
			name: "kubeContext is still passed",
			releases: []ReleaseSpec{
				{
					Name:        "releaseE",
					KubeContext: "ctx",
				},
			},
			helm: &exectest.Helm{},
			want: []exectest.Release{{Name: "releaseE", Flags: []string{"--timeout", "1s", "--kube-context", "ctx"}}},
		},
		{
			name: "happy path",
			releases: []ReleaseSpec{
				{
					Name: "error",
				},
			},
			helm:    &exectest.Helm{},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases: tt.releases,
				logger:   logger,
			}
			errs := state.TestReleases(tt.helm, tt.cleanup, 1, 1)
			if (errs != nil) != tt.wantErr {
				t.Errorf("TestReleases() for %s error = %v, wantErr %v", tt.name, errs, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(tt.helm.Releases, tt.want) {
				t.Errorf("HelmState.TestReleases() for [%s] = %v, want %v", tt.name, tt.helm.Releases, tt.want)
			}
		})
	}
}

func TestConditionEnabled(t *testing.T) {
	tests := []struct {
		name      string
		condition string
		values    map[string]any
		want      bool
		wantErr   bool
		errMsg    string
	}{
		{
			name:      "enabled",
			condition: "foo.enabled",
			values: map[string]any{
				"foo": map[string]any{
					"enabled": true,
				},
			},
			want: true,
		},
		{
			name:      "disabled",
			condition: "foo.enabled",
			values: map[string]any{
				"foo": map[string]any{
					"enabled": false,
				},
			},
			want: false,
		},
		{
			name:      "typo in condition",
			condition: "fooo.enabled",
			values: map[string]any{
				"foo": map[string]any{
					"enabled": true,
				},
			},
			want:    false,
			wantErr: true,
			errMsg:  "environment values field 'fooo' not found",
		},
		{
			name:      "missing enabled",
			condition: "foo.enabled",
			values: map[string]any{
				"foo": map[string]any{
					"something else": false,
				},
			},
			want: false,
		},
		{
			name:      "foo nil",
			condition: "foo.enabled",
			values: map[string]any{
				"foo": nil,
			},
			want:    false,
			wantErr: true,
			errMsg:  "environment values field 'foo' is not a map",
		},
		{
			name:      "foo missing",
			condition: "foo.enabled",
			values:    map[string]any{},
			want:      false,
			wantErr:   true,
			errMsg:    "environment values field 'foo' not found",
		},
		{
			name:      "wrong suffix",
			condition: "services.foo_enabled",
			want:      false,
			wantErr:   true,
		},
		{
			name:      "too short condition",
			condition: "rnd42",
			want:      false,
			wantErr:   true,
		},
		{
			name:      "nested values",
			condition: "rnd42.really.enabled",
			values: map[string]any{
				"rnd42": map[string]any{
					"really": map[string]any{
						"enabled": true,
					},
				},
			},
			want:    true,
			wantErr: false,
		},
		{
			name:      "nested values enabled missing",
			condition: "rnd42.really.ok",
			want:      false,
			wantErr:   true,
		},
		{
			name:      "nested values unknown key",
			condition: "rnd42.unknown.enabled",
			values: map[string]any{
				"rnd42": map[string]any{
					"really": map[string]any{
						"enabled": true,
					},
				},
			},
			want:    false,
			wantErr: true,
			errMsg:  "environment values field 'rnd42.unknown' not found",
		},
		{
			name:      "nested values invalid type",
			condition: "rnd42.invalid.enabled",
			values: map[string]any{
				"rnd42": map[string]any{
					"invalid": "hello",
					"really": map[string]any{
						"enabled": true,
					},
				},
			},
			want:    false,
			wantErr: true,
			errMsg:  "environment values field 'rnd42.invalid' is not a map",
		},
		{
			name:      "empty",
			condition: "",
			want:      true,
		},
		{
			name:      "condition true literal enabled",
			condition: "true",
			values:    map[string]any{},
			want:      true,
		},
		{
			name:      "condition false literal disabled",
			condition: "false",
			values:    map[string]any{},
			want:      false,
		},
		{
			name:      "condition true literal takes precedence over values lookup",
			condition: "true",
			values: map[string]any{
				"foo": map[string]any{
					"enabled": false,
				},
			},
			want: true,
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			res, err := ConditionEnabled(ReleaseSpec{Condition: tt.condition}, tt.values)
			if tt.wantErr {
				if err == nil {
					t.Errorf("ConditionEnabled() for %s expected err response", tt.name)
					return
				}
				if tt.errMsg != "" && err.Error() != tt.errMsg {
					t.Errorf("ConditionEnabled() for %s err = %q, want %q", tt.name, err.Error(), tt.errMsg)
				}
				return
			}
			if err != nil {
				t.Errorf("ConditionEnabled() for %s unexpected err %v", tt.name, err)
			}
			if res != tt.want {
				t.Errorf("ConditionEnabled() for %s = %v, want %v", tt.name, res, tt.want)
			}
		})
	}
}

func TestReleaseSpecConditionUnmarshalsBoolLiteral(t *testing.T) {
	var got ReleaseSpec
	require.NoError(t, yaml.Unmarshal([]byte("condition: true"), &got))
	assert.Equal(t, "true", got.Condition)

	enabled, err := ConditionEnabled(got, map[string]any{})
	require.NoError(t, err)
	assert.True(t, enabled)
}

func TestHelmState_NoReleaseMatched(t *testing.T) {
	releases := []ReleaseSpec{
		{
			Name: "releaseA",
			Labels: map[string]string{
				"foo": "bar",
			},
		},
	}
	tests := []struct {
		name    string
		labels  string
		wantErr bool
	}{
		{
			name: "happy path",

			labels:  "foo=bar",
			wantErr: false,
		},
		{
			name:    "name does not exist",
			labels:  "name=releaseB",
			wantErr: false,
		},
		{
			name:    "label does not match anything",
			labels:  "foo=notbar",
			wantErr: false,
		},
	}
	for i := range tests {
		tt := tests[i]
		f := func(t *testing.T) {
			state := &HelmState{
				Releases:       releases,
				logger:         logger,
				RenderedValues: map[string]any{},
			}
			state.Selectors = []string{tt.labels}
			errs := state.FilterReleases(false, false)
			if (errs != nil) != tt.wantErr {
				t.Errorf("ReleaseStatuses() for %s error = %v, wantErr %v", tt.name, errs, tt.wantErr)
				return
			}
		}
		t.Run(tt.name, f)
	}
}

func TestHelmState_Delete(t *testing.T) {
	tests := []struct {
		name           string
		deleted        []exectest.Release
		wantErr        bool
		desired        *bool
		installed      bool
		purge          bool
		flags          string
		namespace      string
		kubeContext    string
		defKubeContext string
		deleteWait     bool
		deleteTimeout  int
		// cliDeleteWait and cliDeleteTimeout are the --deleteWait and
		// --deleteTimeout flags of helmfile destroy.
		cliDeleteWait    bool
		cliDeleteTimeout int
		// releaseDeleteWait and releaseDeleteTimeout are the deleteWait and
		// deleteTimeout of the release.
		releaseDeleteWait    *bool
		releaseDeleteTimeout *int
	}{
		{
			name:          "--deleteWait flag",
			cliDeleteWait: true,
			desired:       new(true),
			installed:     true,
			deleted:       []exectest.Release{{Name: "releaseA", Flags: []string{"--wait"}}},
		},
		{
			name:             "--deleteWait and --deleteTimeout flags",
			cliDeleteWait:    true,
			cliDeleteTimeout: 600,
			desired:          new(true),
			installed:        true,
			deleted:          []exectest.Release{{Name: "releaseA", Flags: []string{"--wait", "--timeout", "600s"}}},
		},
		{
			name:             "--deleteTimeout flag overrides helmDefaults.deleteTimeout",
			deleteWait:       true,
			deleteTimeout:    800,
			cliDeleteTimeout: 600,
			desired:          new(true),
			installed:        true,
			deleted:          []exectest.Release{{Name: "releaseA", Flags: []string{"--wait", "--timeout", "600s"}}},
		},
		{
			name:             "--deleteTimeout flag without wait",
			cliDeleteTimeout: 600,
			desired:          new(true),
			installed:        true,
			deleted:          []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:              "--deleteWait flag overrides releases[].deleteWait",
			releaseDeleteWait: new(false),
			cliDeleteWait:     true,
			desired:           new(true),
			installed:         true,
			deleted:           []exectest.Release{{Name: "releaseA", Flags: []string{"--wait"}}},
		},
		{
			name:                 "--deleteTimeout flag overrides releases[].deleteTimeout",
			releaseDeleteTimeout: new(800),
			cliDeleteWait:        true,
			cliDeleteTimeout:     600,
			desired:              new(true),
			installed:            true,
			deleted:              []exectest.Release{{Name: "releaseA", Flags: []string{"--wait", "--timeout", "600s"}}},
		},
		{
			name:                 "--deleteTimeout flag unset keeps releases[].deleteTimeout",
			releaseDeleteWait:    new(true),
			releaseDeleteTimeout: new(800),
			desired:              new(true),
			installed:            true,
			deleted:              []exectest.Release{{Name: "releaseA", Flags: []string{"--wait", "--timeout", "800s"}}},
		},
		{
			name:       "delete wait enabled",
			deleteWait: true,
			wantErr:    false,
			desired:    new(true),
			installed:  true,
			purge:      false,
			deleted:    []exectest.Release{{Name: "releaseA", Flags: []string{"--wait"}}},
		},
		{
			name:          "delete wait with deleteTimeout",
			deleteWait:    true,
			deleteTimeout: 800,
			wantErr:       false,
			desired:       new(true),
			installed:     true,
			purge:         false,
			deleted:       []exectest.Release{{Name: "releaseA", Flags: []string{"--wait", "--timeout", "800s"}}},
		},
		{
			name:      "desired and installed (purge=false)",
			wantErr:   false,
			desired:   new(true),
			installed: true,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "desired(default) and installed (purge=false)",
			wantErr:   false,
			desired:   nil,
			installed: true,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "desired(default) and installed (purge=false) but error",
			wantErr:   true,
			desired:   nil,
			installed: true,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "desired and installed (purge=true)",
			wantErr:   false,
			desired:   new(true),
			installed: true,
			purge:     true,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "desired but not installed (purge=false)",
			wantErr:   false,
			desired:   new(true),
			installed: false,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "desired but not installed (purge=true)",
			wantErr:   false,
			desired:   new(true),
			installed: false,
			purge:     true,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "installed but filtered (purge=false)",
			wantErr:   false,
			desired:   new(false),
			installed: true,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "installed but filtered (purge=true)",
			wantErr:   false,
			desired:   new(false),
			installed: true,
			purge:     true,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "not installed, and filtered (purge=false)",
			wantErr:   false,
			desired:   new(false),
			installed: false,
			purge:     false,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:      "not installed, and filtered (purge=true)",
			wantErr:   false,
			desired:   new(false),
			installed: false,
			purge:     true,
			deleted:   []exectest.Release{{Name: "releaseA", Flags: []string{}}},
		},
		{
			name:        "with kubecontext",
			wantErr:     false,
			desired:     nil,
			installed:   true,
			purge:       true,
			kubeContext: "ctx",
			flags:       "--kube-contextctx",
			deleted:     []exectest.Release{{Name: "releaseA", Flags: []string{"--kube-context", "ctx"}}},
		},
		{
			name:           "with default kubecontext",
			wantErr:        false,
			desired:        nil,
			installed:      true,
			purge:          true,
			defKubeContext: "defctx",
			flags:          "--kube-contextdefctx",
			deleted:        []exectest.Release{{Name: "releaseA", Flags: []string{"--kube-context", "defctx"}}},
		},
		{
			name:           "with non-default and default kubecontexts",
			wantErr:        false,
			desired:        nil,
			installed:      true,
			purge:          true,
			kubeContext:    "ctx",
			defKubeContext: "defctx",
			flags:          "--kube-contextctx",
			deleted:        []exectest.Release{{Name: "releaseA", Flags: []string{"--kube-context", "ctx"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := "releaseA"
			if tt.wantErr {
				name = "releaseA-error"
			}
			release := ReleaseSpec{
				Name:          name,
				Installed:     tt.desired,
				Namespace:     tt.namespace,
				KubeContext:   tt.kubeContext,
				DeleteWait:    tt.releaseDeleteWait,
				DeleteTimeout: tt.releaseDeleteTimeout,
			}
			releases := []ReleaseSpec{
				release,
			}
			state := &HelmState{
				HelmDefaults: HelmSpec{
					KubeContext:   tt.defKubeContext,
					DeleteWait:    tt.deleteWait,
					DeleteTimeout: tt.deleteTimeout,
				},
				Releases:       releases,
				logger:         logger,
				RenderedValues: map[string]any{},
			}
			helm := &exectest.Helm{
				Lists:   map[exectest.ListKey]helmexec.HelmReleaseOutput{},
				Deleted: []exectest.Release{},
			}
			if tt.installed {
				helm.Lists[exectest.ListKey{Filter: "^" + name + "$", Flags: tt.flags}] = helmexec.HelmReleaseOutput{Chart: name, Status: "deployed"}
			}
			affectedReleases := AffectedReleases{}
			errs := state.DeleteReleases(&affectedReleases, helm, 1, tt.purge, "", tt.cliDeleteWait, tt.cliDeleteTimeout)
			if errs != nil {
				if !tt.wantErr || len(affectedReleases.DeleteFailed) != 1 || affectedReleases.DeleteFailed[0].Name != release.Name {
					t.Errorf("DeleteReleases() for %s error = %v, wantErr %v", tt.name, errs, tt.wantErr)
					return
				}
			} else if !(reflect.DeepEqual(tt.deleted, helm.Deleted) && (len(affectedReleases.Deleted) == len(tt.deleted))) {
				t.Errorf("unexpected deletions happened: expected %v, got %v", tt.deleted, helm.Deleted)
			}
		})
	}
}

func TestHelmState_DeleteFailedReleases(t *testing.T) {
	// The hook command does not exist, so the hook fails when its event fires.
	failingHook := func(evt string) []event.Hook {
		return []event.Hook{{Events: []string{evt}, Command: "no-such-hook-command"}}
	}

	tests := []struct {
		name     string
		releases []ReleaseSpec
	}{
		{
			name:     "uninstall fails",
			releases: []ReleaseSpec{{Name: "a-error"}, {Name: "b-error"}, {Name: "c"}},
		},
		{
			name:     "preuninstall hook fails",
			releases: []ReleaseSpec{{Name: "a", Hooks: failingHook("preuninstall")}, {Name: "b", Hooks: failingHook("preuninstall")}, {Name: "c"}},
		},
		{
			name:     "postuninstall hook fails",
			releases: []ReleaseSpec{{Name: "a", Hooks: failingHook("postuninstall")}, {Name: "b", Hooks: failingHook("postuninstall")}, {Name: "c"}},
		},
	}

	commands := []struct {
		name   string
		delete func(st *HelmState, helm helmexec.Interface, ar *AffectedReleases) []error
	}{
		{"destroy", func(st *HelmState, helm helmexec.Interface, ar *AffectedReleases) []error {
			return st.DeleteReleases(ar, helm, 1, true, "", false, 0)
		}},
		{"sync", func(st *HelmState, helm helmexec.Interface, ar *AffectedReleases) []error {
			return st.DeleteReleasesForSync(ar, helm, 1, "")
		}},
	}

	names := func(releases []*ReleaseSpec) []string {
		var got []string
		for _, r := range releases {
			got = append(got, r.Name)
		}
		return got
	}

	for _, cmd := range commands {
		for _, tt := range tests {
			t.Run(cmd.name+" "+tt.name, func(t *testing.T) {
				state := &HelmState{
					Releases:       tt.releases,
					logger:         logger,
					fs:             filesystem.DefaultFileSystem(),
					RenderedValues: map[string]any{},
				}
				ar := AffectedReleases{}

				errs := cmd.delete(state, &exectest.Helm{}, &ar)

				require.Len(t, errs, 2)
				assert.Equal(t, []string{tt.releases[0].Name, tt.releases[1].Name}, names(ar.DeleteFailed))
				assert.Empty(t, ar.Failed)
			})
		}
	}
}

func TestHelmState_DeleteFailedReleasesConcurrently(t *testing.T) {
	state := &HelmState{
		Releases: []ReleaseSpec{
			{Name: "a-error"}, {Name: "b-error"}, {Name: "c-error"}, {Name: "d-error"}, {Name: "e-error"},
		},
		logger:         logger,
		fs:             filesystem.DefaultFileSystem(),
		RenderedValues: map[string]any{},
	}
	ar := AffectedReleases{}

	names := func(releases []*ReleaseSpec) []string {
		var got []string
		for _, r := range releases {
			got = append(got, r.Name)
		}
		return got
	}

	// A concurrency above 1 deletes releases in parallel, like `helmfile
	// destroy` does with its default, unlimited concurrency.
	errs := state.DeleteReleases(&ar, &exectest.Helm{}, 3, true, "", false, 0)

	require.Len(t, errs, 5)
	assert.ElementsMatch(t, []string{"a-error", "b-error", "c-error", "d-error", "e-error"}, names(ar.DeleteFailed))
	assert.Empty(t, ar.Deleted)
	assert.Empty(t, ar.Failed)
}

// TestHelmState_SyncReleasesUndesiredDeleteFailureReportsDeleteFailed verifies
// that when SyncReleases uninstalls an `installed: false` release and the
// uninstall or an uninstall hook fails, the release is reported as a failed deletion
// (AffectedReleases.DeleteFailed, rendered under "Failed to Delete Releases")
// rather than as a generic sync failure, matching DeleteReleasesForSync and
// DeleteReleases.
func TestHelmState_SyncReleasesUndesiredDeleteFailureReportsDeleteFailed(t *testing.T) {
	no := false
	tests := []struct {
		name          string
		releases      []ReleaseSpec
		hookEvent     string
		helmDeletions int
	}{
		{
			name: "1 removed release fails to uninstall",
			releases: []ReleaseSpec{
				{Name: "removed-error", Chart: "foo", Installed: &no},
			},
		},
		{
			name: "2 removed releases fail to uninstall",
			releases: []ReleaseSpec{
				{Name: "a-error", Chart: "foo", Installed: &no},
				{Name: "b-error", Chart: "foo", Installed: &no},
			},
		},
		{
			name: "preuninstall hook failures",
			releases: []ReleaseSpec{
				{Name: "a", Chart: "foo", Installed: &no},
				{Name: "b", Chart: "foo", Installed: &no},
			},
			hookEvent: "preuninstall",
		},
		{
			name: "postuninstall hook failures",
			releases: []ReleaseSpec{
				{Name: "a", Chart: "foo", Installed: &no},
				{Name: "b", Chart: "foo", Installed: &no},
			},
			hookEvent:     "postuninstall",
			helmDeletions: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases:       tt.releases,
				logger:         logger,
				fs:             filesystem.DefaultFileSystem(),
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			if tt.hookEvent != "" {
				hookCommand := filepath.Join(t.TempDir(), "no-such-hook-command")
				for i := range state.Releases {
					state.Releases[i].Hooks = []event.Hook{{
						Events: []string{tt.hookEvent}, Command: hookCommand,
					}}
				}
			}
			helm := &exectest.Helm{
				Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
			}
			// Simulate every release being already installed, so that the
			// `installed: false` path in SyncReleases attempts to uninstall it.
			for _, release := range tt.releases {
				helm.Lists[exectest.ListKey{Filter: "^" + release.Name + "$", Flags: "--uninstalling --deployed --failed --pending -o yaml"}] = helmexec.HelmReleaseOutput{Name: release.Name, Status: "deployed"}
			}

			names := func(releases []*ReleaseSpec) []string {
				var got []string
				for _, r := range releases {
					got = append(got, r.Name)
				}
				return got
			}
			wantNames := []string{}
			for _, r := range tt.releases {
				wantNames = append(wantNames, r.Name)
			}

			affectedReleases := AffectedReleases{}
			errs := state.SyncReleases(&affectedReleases, helm, []string{}, 1)

			require.Len(t, errs, len(tt.releases))
			assert.ElementsMatch(t, wantNames, names(affectedReleases.DeleteFailed))
			assert.Empty(t, affectedReleases.Failed)
			assert.Empty(t, affectedReleases.Deleted)
			assert.Len(t, helm.Deleted, tt.helmDeletions)
		})
	}
}

// TestHelmState_DeleteReleasesConcurrently verifies that successful
// concurrent deletions are all recorded in AffectedReleases.Deleted and in
// exectest.Helm.Deleted without data races under -race, exercising
// exectest.Helm's DeletedMutex. It is the successful-deletion counterpart of
// TestHelmState_DeleteFailedReleasesConcurrently, which only uses failing
// releases.
func TestHelmState_DeleteReleasesConcurrently(t *testing.T) {
	state := &HelmState{
		Releases: []ReleaseSpec{
			{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"},
		},
		logger:         logger,
		fs:             filesystem.DefaultFileSystem(),
		RenderedValues: map[string]any{},
	}
	ar := AffectedReleases{}
	helm := &exectest.Helm{DeletedMutex: &sync.Mutex{}}

	names := func(releases []*ReleaseSpec) []string {
		var got []string
		for _, r := range releases {
			got = append(got, r.Name)
		}
		return got
	}

	// A concurrency above 1 deletes releases in parallel, like `helmfile
	// destroy` does with its default, unlimited concurrency.
	errs := state.DeleteReleases(&ar, helm, 3, true, "", false, 0)

	require.Empty(t, errs)
	assert.ElementsMatch(t, []string{"a", "b", "c", "d", "e"}, names(ar.Deleted))
	assert.Empty(t, ar.DeleteFailed)
	assert.Empty(t, ar.Failed)
	assert.Len(t, helm.Deleted, 5)
}

func TestDiffpareSyncReleases(t *testing.T) {
	tests := []struct {
		name         string
		flags        []string
		diffOptions  *DiffOpts
		helmDefaults *HelmSpec
	}{
		{
			name:  "reuse-values",
			flags: []string{"--reuse-values"},
			diffOptions: &DiffOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{},
		},
		{
			name:         "reset-values",
			flags:        []string{"--reset-values"},
			diffOptions:  &DiffOpts{},
			helmDefaults: &HelmSpec{},
		},
		{
			name:        "default-reuse-values",
			flags:       []string{"--reuse-values"},
			diffOptions: &DiffOpts{},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
		{
			name:  "force-reset-values",
			flags: []string{"--reset-values"},
			diffOptions: &DiffOpts{
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
		{
			name:  "both-reset-reuse-values",
			flags: []string{"--reset-values"},
			diffOptions: &DiffOpts{
				ReuseValues: true,
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{},
		},
		{
			name:  "both-reset-reuse-default-reuse-values",
			flags: []string{"--reset-values"},
			diffOptions: &DiffOpts{
				ReuseValues: true,
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
	}

	for _, tt := range tests {
		release := ReleaseSpec{
			Name: tt.name,
		}
		releases := []ReleaseSpec{
			release,
		}
		state := &HelmState{
			Releases:     releases,
			HelmDefaults: *tt.helmDefaults,
			logger:       logger,
			valsRuntime:  valsRuntime,
		}
		helm := &exectest.Helm{
			Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
		}
		results, es := state.prepareDiffReleases(helm, []string{}, 1, false, false, false, []string{}, false, false, false, tt.diffOptions)

		require.Len(t, es, 0)
		require.Len(t, results, 1)

		r := results[0]

		require.Equal(t, tt.flags, r.flags)
	}
}

func TestPrepareDiffReleases_SkipDiffValidationOnInstall(t *testing.T) {
	installedList := helmexec.HelmReleaseOutput{Chart: "foo", Status: "deployed"}
	listFlags := "--uninstalling --deployed --failed --pending -o yaml"

	tests := []struct {
		name                        string
		skipDiffValidationOnInstall bool
		perReleaseDisableValidation bool
		installed                   bool
		wantDisableValidation       bool
	}{
		{
			name:                        "flag-set-not-installed",
			skipDiffValidationOnInstall: true,
			installed:                   false,
			wantDisableValidation:       true,
		},
		{
			name:                        "flag-set-already-installed",
			skipDiffValidationOnInstall: true,
			installed:                   true,
			wantDisableValidation:       false,
		},
		{
			name:                        "flag-not-set-not-installed",
			skipDiffValidationOnInstall: false,
			installed:                   false,
			wantDisableValidation:       false,
		},
		{
			name:                        "per-release-flag-not-installed",
			perReleaseDisableValidation: true,
			installed:                   false,
			wantDisableValidation:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := ReleaseSpec{
				Name:  "foo",
				Chart: "stable/foo",
			}
			if tt.perReleaseDisableValidation {
				release.DisableValidationOnInstall = new(true)
			}
			st := &HelmState{
				Releases:     []ReleaseSpec{release},
				HelmDefaults: HelmSpec{},
				logger:       logger,
				valsRuntime:  valsRuntime,
			}
			lists := map[exectest.ListKey]helmexec.HelmReleaseOutput{}
			if tt.installed {
				lists[exectest.ListKey{Filter: "^foo$", Flags: listFlags}] = installedList
			}
			helm := &exectest.Helm{Lists: lists}

			results, errs := st.prepareDiffReleases(helm, []string{}, 1, false, false, false, []string{}, false, false, false, &DiffOpts{
				SkipDiffValidationOnInstall: tt.skipDiffValidationOnInstall,
			})

			require.Len(t, errs, 0)
			require.Len(t, results, 1)

			flags := results[0].flags
			hasDisableValidation := slices.Contains(flags, "--disable-validation")
			require.Equal(t, tt.wantDisableValidation, hasDisableValidation,
				"--disable-validation presence mismatch for case %q; flags: %v", tt.name, flags)
		})
	}
}

func TestPrepareSyncReleases(t *testing.T) {
	tests := []struct {
		name         string
		flags        []string
		syncOptions  *SyncOpts
		helmDefaults *HelmSpec
	}{
		{
			name:  "reuse-values",
			flags: []string{"--reuse-values"},
			syncOptions: &SyncOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{},
		},
		{
			name:         "reset-values",
			flags:        []string{"--reset-values"},
			syncOptions:  &SyncOpts{},
			helmDefaults: &HelmSpec{},
		},
		{
			name:        "reuse-default-values",
			flags:       []string{"--reuse-values"},
			syncOptions: &SyncOpts{},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
		{
			name:  "force-reset-values",
			flags: []string{"--reset-values"},
			syncOptions: &SyncOpts{
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
		{
			name:  "both-reset-reuse-values",
			flags: []string{"--reset-values"},
			syncOptions: &SyncOpts{
				ReuseValues: true,
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{},
		},
		{
			name:  "both-reset-reuse-default-reuse-values",
			flags: []string{"--reset-values"},
			syncOptions: &SyncOpts{
				ReuseValues: true,
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
		},
	}

	for _, tt := range tests {
		release := ReleaseSpec{
			Name: tt.name,
		}
		releases := []ReleaseSpec{
			release,
		}
		state := &HelmState{
			Releases:     releases,
			HelmDefaults: *tt.helmDefaults,
			logger:       logger,
			valsRuntime:  valsRuntime,
		}
		helm := &exectest.Helm{
			Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
		}
		results, es := state.prepareSyncReleases(helm, []string{}, 1, tt.syncOptions)

		require.Len(t, es, 0)
		require.Len(t, results, 1)

		r := results[0]

		require.Equal(t, tt.flags, r.flags)
	}
}

func TestReverse(t *testing.T) {
	num := 8
	st := &HelmState{}

	for i := range num {
		name := fmt.Sprintf("%d", i)
		st.Helmfiles = append(st.Helmfiles, SubHelmfileSpec{
			Path: name,
		})
		st.Releases = append(st.Releases, ReleaseSpec{
			Name: name,
		})
	}

	st.Reverse()

	for i := range num {
		j := num - 1 - i
		want := fmt.Sprintf("%d", j)

		if got := st.Helmfiles[i].Path; got != want {
			t.Errorf("sub-helmfile at %d has incorrect path: want %q, got %q", i, want, got)
		}

		if got := st.Releases[i].Name; got != want {
			t.Errorf("release at %d has incorrect name: want %q, got %q", i, want, got)
		}
	}
}

func Test_gatherUsernamePassword(t *testing.T) {
	type args struct {
		repoName string
		username string
		password string
	}
	tests := []struct {
		name             string
		args             args
		envUsernameKey   string
		envUsernameValue string
		envPasswordKey   string
		envPasswordValue string
		wantUsername     string
		wantPassword     string
	}{
		{
			name: "pass username/password from args",
			args: args{
				repoName: "myRegistry",
				username: "username1",
				password: "password1",
			},
			wantUsername: "username1",
			wantPassword: "password1",
		},
		{
			name: "repoName does not contain hyphen, read username/password from environment variables",
			args: args{
				repoName: "myRegistry",
			},
			envUsernameKey:   "MYREGISTRY_USERNAME",
			envUsernameValue: "username2",
			envPasswordKey:   "MYREGISTRY_PASSWORD",
			envPasswordValue: "password2",
			wantUsername:     "username2",
			wantPassword:     "password2",
		},
		{
			name: "repoName contain hyphen, read username/password from environment variables",
			args: args{
				repoName: "my-registry",
			},
			envUsernameKey:   "MY_REGISTRY_USERNAME",
			envUsernameValue: "username3",
			envPasswordKey:   "MY_REGISTRY_PASSWORD",
			envPasswordValue: "password3",
			wantUsername:     "username3",
			wantPassword:     "password3",
		},
	}
	for i := range tests {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if tt.envUsernameKey != "" && tt.envUsernameValue != "" {
				t.Setenv(tt.envUsernameKey, tt.envUsernameValue)
			}
			if tt.envPasswordKey != "" && tt.envPasswordValue != "" {
				t.Setenv(tt.envPasswordKey, tt.envPasswordValue)
			}

			gotUsername, gotPassword := gatherUsernamePassword(tt.args.repoName, tt.args.username, tt.args.password)
			if gotUsername != tt.wantUsername || gotPassword != tt.wantPassword {
				t.Errorf("gatherUsernamePassword() = got username/password %v/%v, want username/password %v/%v", gotUsername, gotPassword, tt.wantUsername, tt.wantPassword)
			}
		})
	}
}

func Test_extractRegistryHost(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			name: "ECR with chart path",
			url:  "123456789012.dkr.ecr.us-east-1.amazonaws.com/helm-charts",
			want: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		},
		{
			name: "GHCR with nested path",
			url:  "ghcr.io/deliveryhero/helm-charts",
			want: "ghcr.io",
		},
		{
			name: "registry with port and path",
			url:  "registry.example.com:5000/helm-charts",
			want: "registry.example.com:5000",
		},
		{
			name: "registry without path",
			url:  "registry.example.com",
			want: "registry.example.com",
		},
		{
			name: "with oci:// prefix and path",
			url:  "oci://ghcr.io/charts/nginx",
			want: "ghcr.io",
		},
		{
			name: "with https:// prefix and path",
			url:  "https://registry.example.com/helm-charts",
			want: "registry.example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractRegistryHost(tt.url); got != tt.want {
				t.Errorf("extractRegistryHost() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHelmState_SyncRepos_OCI(t *testing.T) {
	tests := []struct {
		name                  string
		repos                 []RepositorySpec
		wantRegistryLoginHost string
	}{
		{
			name: "OCI registry with chart path should extract host only",
			repos: []RepositorySpec{
				{
					Name:     "ecr",
					URL:      "123456789012.dkr.ecr.us-east-1.amazonaws.com/helm-charts",
					OCI:      true,
					Username: "AWS",
					Password: "token",
				},
			},
			wantRegistryLoginHost: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		},
		{
			name: "OCI registry without path should pass URL as-is",
			repos: []RepositorySpec{
				{
					Name:     "ghcr",
					URL:      "ghcr.io",
					OCI:      true,
					Username: "user",
					Password: "pass",
				},
			},
			wantRegistryLoginHost: "ghcr.io",
		},
		{
			name: "OCI registry with nested path",
			repos: []RepositorySpec{
				{
					Name:     "docker",
					URL:      "registry-1.docker.io/bitnamicharts",
					OCI:      true,
					Username: "user",
					Password: "pass",
				},
			},
			wantRegistryLoginHost: "registry-1.docker.io",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helm := &exectest.Helm{}
			state := &HelmState{
				Repositories: tt.repos,
			}
			_, err := state.SyncRepos(helm, map[string]bool{})
			if err != nil {
				t.Errorf("SyncRepos() error = %v", err)
				return
			}
			if helm.RegistryLoginHost != tt.wantRegistryLoginHost {
				t.Errorf("RegistryLogin was called with host = %q, want %q", helm.RegistryLoginHost, tt.wantRegistryLoginHost)
			}
		})
	}
}

func TestHelmState_SyncRepos_OCIOnly(t *testing.T) {
	tests := []struct {
		name                  string
		repos                 []RepositorySpec
		opts                  []SyncOption
		wantRegistryLoginHost string
		wantRepoSet           bool
	}{
		{
			name: "WithOCIOnly logs into OCI registry",
			repos: []RepositorySpec{
				{
					Name:     "ociregistry",
					URL:      "quay.io/myorg",
					OCI:      true,
					Username: "user",
					Password: "pass",
				},
			},
			opts:                  []SyncOption{WithOCIOnly()},
			wantRegistryLoginHost: "quay.io",
			wantRepoSet:           false,
		},
		{
			name: "WithOCIOnly skips non-OCI repo",
			repos: []RepositorySpec{
				{
					Name: "stable",
					URL:  "https://charts.helm.sh/stable",
				},
			},
			opts:                  []SyncOption{WithOCIOnly()},
			wantRegistryLoginHost: "",
			wantRepoSet:           false,
		},
		{
			name: "without options processes non-OCI repo via AddRepo",
			repos: []RepositorySpec{
				{
					Name: "stable",
					URL:  "https://charts.helm.sh/stable",
				},
			},
			opts:                  nil,
			wantRegistryLoginHost: "",
			wantRepoSet:           true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helm := &exectest.Helm{}
			state := &HelmState{
				Repositories: tt.repos,
			}
			_, err := state.SyncRepos(helm, map[string]bool{}, tt.opts...)
			if err != nil {
				t.Errorf("SyncRepos() error = %v", err)
				return
			}
			if tt.wantRegistryLoginHost != "" && helm.RegistryLoginHost != tt.wantRegistryLoginHost {
				t.Errorf("RegistryLogin host = %q, want %q", helm.RegistryLoginHost, tt.wantRegistryLoginHost)
			}
			if tt.wantRegistryLoginHost == "" && helm.RegistryLoginHost != "" {
				t.Errorf("RegistryLogin should not have been called, got host = %q", helm.RegistryLoginHost)
			}
			if len(helm.Repo) > 0 != tt.wantRepoSet {
				t.Errorf("AddRepo called = %v, want %v", len(helm.Repo) > 0, tt.wantRepoSet)
			}
		})
	}
}

func TestGenerateOutputFilePath(t *testing.T) {
	tests := []struct {
		envName            string
		filePath           string
		releaseName        string
		outputFileTemplate string
		wantErr            bool
		expected           string
	}{
		{
			envName:            "dev",
			releaseName:        "release1",
			filePath:           "/path/to/helmfile.yaml",
			outputFileTemplate: "helmfile-{{ .Environment.Name }}.yaml",
			expected:           "helmfile-dev.yaml",
		},
		{
			envName:            "error",
			releaseName:        "release2",
			filePath:           "helmfile.yaml",
			outputFileTemplate: "helmfile-{{ .Environment.Name",
			wantErr:            true,
			expected:           "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.envName, func(t *testing.T) {
			st := &HelmState{
				FilePath: tt.envName,
				Env: environment.Environment{
					Name: tt.envName,
				},
			}
			ra := &ReleaseSpec{
				Name: tt.releaseName,
			}
			got, err := st.GenerateOutputFilePath(ra, tt.outputFileTemplate)

			if tt.wantErr {
				require.Errorf(t, err, "GenerateOutputFilePath() error = %v, want error", err)
			} else {
				require.NoError(t, err, "GenerateOutputFilePath() error = %v, want nil", err)
			}
			require.Equalf(t, got, tt.expected, "GenerateOutputFilePath() got = %v, want %v", got, tt.expected)
		})
	}
}

func TestFullFilePath(t *testing.T) {
	fs := testhelper.NewTestFs(map[string]string{})
	tests := []struct {
		basePath string
		filePath string
		fs       *filesystem.FileSystem
		expected string
	}{
		{
			basePath: ".",
			filePath: "helmfile.yaml",
			expected: "helmfile.yaml",
		},
		{
			basePath: "./test-1/",
			filePath: "helmfile.yaml",
			expected: "test-1/helmfile.yaml",
		},
		{
			basePath: "/test-2/",
			filePath: "helmfile.yaml",
			expected: "/test-2/helmfile.yaml",
		},
		{
			basePath: "./test-3/",
			filePath: "helmfile.yaml",
			fs:       fs.ToFileSystem(),
			expected: "/path/to/test-3/helmfile.yaml",
		},
		{
			basePath: "/test-4/",
			filePath: "helmfile.yaml",
			fs:       fs.ToFileSystem(),
			expected: "/path/to/test-4/helmfile.yaml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			st := &HelmState{
				basePath: tt.basePath,
				FilePath: tt.filePath,
				fs:       tt.fs,
			}
			actual, err := st.FullFilePath()
			require.Equalf(t, actual, tt.expected, "FullFilePath() got = %v, want %v", actual, tt.expected)
			require.Equalf(t, err, nil, "error %v", err)
		})
	}
}

func TestGetOCIQualifiedChartName(t *testing.T) {
	devel := true

	tests := []struct {
		state    HelmState
		expected []struct {
			qualifiedChartName string
			chartName          string
			chartVersion       string
		}
		helmVersion string
		wantErr     bool
	}{
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name",
							Version: "0.1.2",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name:0.1.2", "chart-name", "0.1.2"},
			},
		},
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name",
							Version: "latest",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			wantErr:     true,
		},
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name",
							Version: "latest",
						},
					},
				},
			},
			helmVersion: "3.7.0",
			wantErr:     true, // Now rejects "latest" for all Helm versions
		},
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{
						{
							Name: "oci-repo",
							URL:  "registry/chart-path",
							OCI:  true,
						},
					},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci-repo/chart-name",
							Version: "0.1.2",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name:0.1.2", "chart-name", "0.1.2"},
			},
		},
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart: "oci://registry/chart-path/chart-name",
							Devel: &devel,
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name", "chart-name", ""},
			},
		},
		// Digest in version field
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name",
							Version: "2.0.0@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", "2.0.0"},
			},
		},
		// Digest-only in version field
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name",
							Version: "@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", ""},
			},
		},
		// Version tag in URL
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart: "oci://registry/chart-path/chart-name:2.0.0",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name", "chart-name", "2.0.0"},
			},
		},
		// Digest in URL
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart: "oci://registry/chart-path/chart-name@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", ""},
			},
		},
		// Version + digest in URL
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart: "oci://registry/chart-path/chart-name:2.0.0@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", "2.0.0"},
			},
		},
		// Port with digest in URL
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart: "oci://registry:5000/chart-path/chart-name@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry:5000/chart-path/chart-name@sha256:abc123", "chart-name", ""},
			},
		},
		// Digest in URL + version field
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci://registry/chart-path/chart-name@sha256:abc123",
							Version: "2.0.0",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", "2.0.0"},
			},
		},
		// Repo-aliased OCI chart with digest in version
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{
						{
							Name: "oci-repo",
							URL:  "registry/chart-path",
							OCI:  true,
						},
					},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci-repo/chart-name",
							Version: "2.0.0@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", "2.0.0"},
			},
		},
		// Repo-aliased OCI chart with digest-only version
		{
			state: HelmState{
				ReleaseSetSpec: ReleaseSetSpec{
					Repositories: []RepositorySpec{
						{
							Name: "oci-repo",
							URL:  "registry/chart-path",
							OCI:  true,
						},
					},
					Releases: []ReleaseSpec{
						{
							Chart:   "oci-repo/chart-name",
							Version: "@sha256:abc123",
						},
					},
				},
			},
			helmVersion: "3.13.3",
			expected: []struct {
				qualifiedChartName string
				chartName          string
				chartVersion       string
			}{
				{"registry/chart-path/chart-name@sha256:abc123", "chart-name", ""},
			},
		},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%+v", tt.expected), func(t *testing.T) {
			for i, r := range tt.state.Releases {
				qualifiedChartName, chartName, chartVersion, err := tt.state.getOCIQualifiedChartName(&r)
				if tt.wantErr {
					require.Error(t, err, "getOCIQualifiedChartName() error = nil, want error")
					return
				}
				require.NoError(t, err, "getOCIQualifiedChartName() error = %v, want nil", err)
				if len(tt.expected) > 0 {
					require.Equalf(t, qualifiedChartName, tt.expected[i].qualifiedChartName, "qualifiedChartName got = %v, want %v", qualifiedChartName, tt.expected[i].qualifiedChartName)
					require.Equalf(t, chartName, tt.expected[i].chartName, "chartName got = %v, want %v", chartName, tt.expected[i].chartName)
					require.Equalf(t, chartVersion, tt.expected[i].chartVersion, "chartVersion got = %v, want %v", chartVersion, tt.expected[i].chartVersion)
				}
			}
		})
	}
}

func TestGenerateChartPath(t *testing.T) {
	tests := []struct {
		testName          string
		chartName         string
		release           *ReleaseSpec
		outputDir         string
		outputDirTemplate string
		wantErr           bool
		expected          string
	}{
		{
			testName:  "PathGeneratedWithGivenOutputDirAndDefaultReleaseVersion",
			chartName: "chart-name",
			release:   &ReleaseSpec{Name: "release-name"},
			outputDir: "/output-dir",
			wantErr:   false,
			expected:  "/output-dir/release-name/chart-name/latest",
		},
		{
			testName:  "PathGeneratedWithGivenOutputDirAndGivenReleaseVersion",
			chartName: "chart-name",
			release:   &ReleaseSpec{Name: "release-name", Version: "0.0.0"},
			outputDir: "/output-dir",
			wantErr:   false,
			expected:  "/output-dir/release-name/chart-name/0.0.0",
		},
		{
			testName:  "PathGeneratedWithGivenOutputDirAndGivenReleaseNamespace",
			chartName: "chart-name",
			release:   &ReleaseSpec{Name: "release-name", Namespace: "release-namespace"},
			outputDir: "/output-dir",
			wantErr:   false,
			expected:  "/output-dir/release-namespace/release-name/chart-name/latest",
		},
		{
			testName:  "PathGeneratedWithGivenOutputDirAndGivenReleaseKubeContext",
			chartName: "chart-name",
			release:   &ReleaseSpec{Name: "release-name", KubeContext: "kube-context"},
			outputDir: "/output-dir",
			wantErr:   false,
			expected:  "/output-dir/kube-context/release-name/chart-name/latest",
		},
		{
			testName:  "PathGeneratedWithGivenOutputDirAndGivenReleaseNamespaceAndGivenReleaseKubeContext",
			chartName: "chart-name",
			release:   &ReleaseSpec{Name: "release-name", Namespace: "release-namespace", KubeContext: "kube-context"},
			outputDir: "/output-dir",
			wantErr:   false,
			expected:  "/output-dir/release-namespace/kube-context/release-name/chart-name/latest",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirAndGivenOutputDirTemplateWithFieldNameOutputDir",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}",
			wantErr:           false,
			expected:          "/output-dir",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirAndGivenOutputDirTemplateWithFieldNamesOutputDirAndReleaseName",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Release.Name }}",
			wantErr:           false,
			expected:          "/output-dir/release-name",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirTemplateWithFieldNamesOutputDir",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDirTemplate: "{{ .OutputDir }}",
			wantErr:           false,
			expected:          "",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirTemplateWithFieldNameReleaseName",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDirTemplate: "{{ .Release.Name }}",
			wantErr:           false,
			expected:          "release-name",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirTemplateWithStringAndFieldNameReleaseName",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDirTemplate: "./charts/{{ .Release.Name }}",
			wantErr:           false,
			expected:          "./charts/release-name",
		},
		{
			testName:          "ErrorReturnedWithGivenInvalidOutputDirTemplate",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDirTemplate: "{{ .OutputDir }",
			wantErr:           true,
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirTemplateWithEnvironmentName",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Environment.Name }}",
			wantErr:           false,
			expected:          "/output-dir/test-env",
		},
		{
			testName:          "PathGeneratedWithGivenOutputDirTemplateWithEnvironmentValues",
			chartName:         "chart-name",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Environment.Values.cluster.name }}",
			wantErr:           false,
			expected:          "/output-dir/my-test-cluster",
		},
	}
	st := &HelmState{
		Env: environment.Environment{
			Name: "test-env",
			Values: map[string]any{
				"cluster": map[string]any{
					"name": "my-test-cluster",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			got, err := st.generateChartPath(tt.chartName, tt.outputDir, tt.release, tt.outputDirTemplate)

			if tt.wantErr {
				require.Errorf(t, err, "GenerateChartPath() error \"%v\", want error", err)
			} else {
				require.NoError(t, err, "GenerateChartPath() error \"%v\", want no error", err)
			}
			require.Equalf(t, tt.expected, got, "GenerateChartPath() got \"%v\", want \"%v\"", got, tt.expected)
		})
	}
}

func TestGenerateOutputDir(t *testing.T) {
	tests := []struct {
		testName          string
		release           *ReleaseSpec
		outputDir         string
		outputDirTemplate string
		wantErr           bool
		expected          string
	}{
		{
			testName:          "PathGeneratedWithEnvironmentName",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Environment.Name }}/{{ .Release.Name }}",
			wantErr:           false,
			expected:          "/output-dir/test-env/release-name",
		},
		{
			testName:          "PathGeneratedWithEnvironmentValues",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Environment.Values.cluster.name }}/{{ .Release.Name }}",
			wantErr:           false,
			expected:          "/output-dir/my-test-cluster/release-name",
		},
		{
			testName:          "PathGeneratedWithEnvironmentKubeContext",
			release:           &ReleaseSpec{Name: "release-name"},
			outputDir:         "/output-dir",
			outputDirTemplate: "{{ .OutputDir }}/{{ .Environment.KubeContext }}/{{ .Release.Name }}",
			wantErr:           false,
			expected:          "/output-dir/test-kubecontext/release-name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			st := &HelmState{
				FilePath: "test.yaml",
				Env: environment.Environment{
					Name:        "test-env",
					KubeContext: "test-kubecontext",
					Values: map[string]any{
						"cluster": map[string]any{
							"name": "my-test-cluster",
						},
					},
				},
			}
			got, err := st.GenerateOutputDir(tt.outputDir, tt.release, tt.outputDirTemplate)

			if tt.wantErr {
				require.Errorf(t, err, "GenerateOutputDir() error \"%v\", want error", err)
			} else {
				require.NoError(t, err, "GenerateOutputDir() error \"%v\", want no error", err)
			}
			require.Equalf(t, tt.expected, got, "GenerateOutputDir() got \"%v\", want \"%v\"", got, tt.expected)
		})
	}
}

func TestCommonDiffFlags(t *testing.T) {
	tests := []struct {
		name string
		// stripTrailingCR is a flag to strip trailing carriage returns from the output
		stripTrailingCR bool
		expected        []string
	}{
		{
			name:            "stripTrailingCR enabled",
			stripTrailingCR: true,
			expected: []string{
				"--strip-trailing-cr",
			},
		},
		{
			name:     "stripTrailingCR disenabled",
			expected: []string{},
		},
	}
	for _, tt := range tests {
		st := &HelmState{}
		result := st.commonDiffFlags(false, tt.stripTrailingCR, false, []string{}, false, false, false, &DiffOpts{})

		require.Equal(t, tt.expected, result)
	}
}

func TestAppendTakeOwnershipFlagsForDiff(t *testing.T) {
	pluginsDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(pluginsDir, "diff"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(pluginsDir, "diff", "plugin.yaml"),
		[]byte("name: diff\nversion: 3.11.0\n"),
		0o600,
	))

	tests := []struct {
		name     string
		defaults *bool
		release  *bool
		expected []string
	}{
		{
			name:     "release false overrides helm defaults",
			defaults: &[]bool{true}[0],
			release:  &[]bool{false}[0],
			expected: []string{},
		},
		{
			name:     "take-ownership from helm defaults",
			defaults: &[]bool{true}[0],
			expected: []string{"--take-ownership"},
		},
		{
			name:     "no take-ownership when unset",
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				HelmDefaults: HelmSpec{TakeOwnership: tt.defaults},
			}
			got, err := st.appendTakeOwnershipFlagsForDiff([]string{}, &ReleaseSpec{TakeOwnership: tt.release}, false, pluginsDir)

			require.NoError(t, err)
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestAppendChartDownloadFlags(t *testing.T) {
	tests := []struct {
		name     string
		spec     *ReleaseSetSpec
		expected []string
	}{
		{
			name: "SkipTLSVerify in repo",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:          "testrepo",
						URL:           "registry/repo-path",
						SkipTLSVerify: true,
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "testrepo/chartname",
					},
				},
			},
			expected: []string{
				"--insecure-skip-tls-verify",
			},
		},
		{
			name: "PlainHttp in repo, SkipTLSVerify everywhere",
			spec: &ReleaseSetSpec{
				HelmDefaults: HelmSpec{
					InsecureSkipTLSVerify: true,
				},
				Repositories: []RepositorySpec{
					{
						Name:          "testrepo",
						URL:           "registry/repo-path",
						SkipTLSVerify: true,
						PlainHttp:     true,
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart:                 "testrepo/chartname",
						InsecureSkipTLSVerify: true,
					},
				},
			},
			expected: []string{
				"--plain-http",
			},
		},
		{
			name: "SkipTLSVerify in defaults",
			spec: &ReleaseSetSpec{
				HelmDefaults: HelmSpec{
					InsecureSkipTLSVerify: true,
				},
				Releases: []ReleaseSpec{
					{
						Chart: "chartname",
					},
				},
			},
			expected: []string{
				"--insecure-skip-tls-verify",
			},
		},
		{
			name: "SkipTLSVerify in release",
			spec: &ReleaseSetSpec{
				Releases: []ReleaseSpec{
					{
						Chart:                 "chartname",
						InsecureSkipTLSVerify: true,
					},
				},
			},
			expected: []string{
				"--insecure-skip-tls-verify",
			},
		},
		{
			name: "PlainHttp in defaults",
			spec: &ReleaseSetSpec{
				HelmDefaults: HelmSpec{
					PlainHttp: true,
				},
				Releases: []ReleaseSpec{
					{
						Chart: "chartname",
					},
				},
			},
			expected: []string{
				"--plain-http",
			},
		},
		{
			name: "PlainHttp in release",
			spec: &ReleaseSetSpec{
				Releases: []ReleaseSpec{
					{
						Chart:     "chartname",
						PlainHttp: true,
					},
				},
			},
			expected: []string{
				"--plain-http",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				ReleaseSetSpec: *tt.spec,
			}

			result := st.appendChartDownloadFlags([]string{}, &st.Releases[0])

			require.Equal(t, tt.expected, result)
		})
	}
}

func TestNeedsPlainHttp(t *testing.T) {
	tests := []struct {
		name     string
		release  *ReleaseSpec
		repo     *RepositorySpec
		defaults HelmSpec
		expected bool
	}{
		{
			name: "PlainHttp in Release",
			release: &ReleaseSpec{
				PlainHttp: true,
			},
			expected: true,
		},
		{
			name: "PlainHttp in Repository",
			repo: &RepositorySpec{
				PlainHttp: true,
			},
			expected: true,
		},
		{
			name: "PlainHttp in HelmDefaults",
			defaults: HelmSpec{
				PlainHttp: true,
			},
			expected: true,
		},
		{
			name:     "PlainHttp not set",
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				HelmDefaults: tt.defaults,
			}
			require.Equal(t, tt.expected, st.needsPlainHttp(tt.release, tt.repo))
		})
	}
}

func TestNeedsInsecureSkipTLSVerify(t *testing.T) {
	tests := []struct {
		name     string
		release  *ReleaseSpec
		repo     *RepositorySpec
		defaults HelmSpec
		expected bool
	}{
		{
			name: "InsecureSkipTLSVerify in Release",
			release: &ReleaseSpec{
				InsecureSkipTLSVerify: true,
			},
			expected: true,
		},
		{
			name: "SkipTLSVerify in Repository",
			repo: &RepositorySpec{
				SkipTLSVerify: true,
			},
			expected: true,
		},
		{
			name: "InsecureSkipTLSVerify in HelmDefaults",
			defaults: HelmSpec{
				InsecureSkipTLSVerify: true,
			},
			expected: true,
		},
		{
			name:     "InsecureSkipTLSVerify not set",
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				HelmDefaults: tt.defaults,
			}
			require.Equal(t, tt.expected, st.needsInsecureSkipTLSVerify(tt.release, tt.repo))
		})
	}
}

func TestHideChartURL(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"http://username:password@example.com/", "http://---:---@example.com/"},
		{"http://example.com@", "http://---:---@"},
		{"https://username:password@example.com/", "https://---:---@example.com/"},
		{"https://username:@password@example.com/", "https://---:---@example.com/"},
		{"https://username::password@example.com/", "https://---:---@example.com/"},
		{"https://username:httpd@example.com/", "https://---:---@example.com/"},
		{"https://username:httpsd@example.com/", "https://---:---@example.com/"},
		{"https://example.com/", "https://example.com/"},
	}
	for _, test := range tests {
		result, _ := hideChartCredentials(test.input)
		if result != test.expected {
			t.Errorf("For input '%s', expected '%s', but got '%s'", test.input, test.expected, result)
		}
	}
}

func Test_appendExtraDiffFlags(t *testing.T) {
	tests := []struct {
		name                  string
		inputFlags            []string
		inputOpts             *DiffOpts
		inputDefaults         []string
		inputTemplateDefaults []string

		expected []string
	}{
		{
			name:       "Skipping default flags, because diffOpts is provided",
			inputFlags: []string{"aaaaa"},
			inputOpts: &DiffOpts{
				DiffArgs: "-bbbb --cccc",
			},
			inputDefaults: []string{"-dddd", "--eeee"},
			expected:      []string{"aaaaa", "-bbbb", "--cccc"},
		},
		{
			name:          "Use default flags, because diffOpts is not provided",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"-dddd", "--eeee"},
			expected:      []string{"aaaaa", "-dddd", "--eeee"},
		},
		{
			name:          "Don't add non-flag arguments",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"-d=ddd", "non-flag", "--eeee"},
			expected:      []string{"aaaaa", "-d=ddd", "--eeee"},
		},
		{
			name:          "Quoted value with spaces from helmDefaults.diffArgs",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{`--description "my release notes"`, "--wait"},
			expected:      []string{"aaaaa", "--description", "my release notes", "--wait"},
		},
		{
			name:          "Value with spaces written as its own helmDefaults.diffArgs entry",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"--description", "my release notes", "--wait"},
			expected:      []string{"aaaaa", "--description", "my release notes", "--wait"},
		},
		{
			name:       "TemplateArgs are appended after DiffArgs (issue #1833 lookup support)",
			inputFlags: []string{"aaaaa"},
			inputOpts: &DiffOpts{
				DiffArgs:     "-bbbb",
				TemplateArgs: "--dry-run=server",
			},
			expected: []string{"aaaaa", "-bbbb", "--dry-run=server"},
		},
		{
			name:       "TemplateArgs are appended even without DiffArgs",
			inputFlags: []string{"aaaaa"},
			inputOpts: &DiffOpts{
				TemplateArgs: "--dry-run=server --enable-dns",
			},
			expected: []string{"aaaaa", "--dry-run=server", "--enable-dns"},
		},
		{
			name:          "Value with spaces as the last helmDefaults.diffArgs entry",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"--description", "my release notes"},
			expected:      []string{"aaaaa", "--description", "my release notes"},
		},
		{
			name:       "Empty TemplateArgs are not appended",
			inputFlags: []string{"aaaaa"},
			inputOpts: &DiffOpts{
				DiffArgs:     "-bbbb",
				TemplateArgs: "",
			},
			expected: []string{"aaaaa", "-bbbb"},
		},
		{
			name:                  "helmDefaults.templateArgs used when no CLI TemplateArgs",
			inputFlags:            []string{"aaaaa"},
			inputTemplateDefaults: []string{"--dry-run=server", "--enable-dns"},
			expected:              []string{"aaaaa", "--dry-run=server", "--enable-dns"},
		},
		{
			name:                  "CLI TemplateArgs overrides helmDefaults.templateArgs",
			inputFlags:            []string{"aaaaa"},
			inputOpts:             &DiffOpts{TemplateArgs: "--dry-run=server"},
			inputTemplateDefaults: []string{"--enable-dns"},
			expected:              []string{"aaaaa", "--dry-run=server"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := (&HelmState{
				HelmDefaults: HelmSpec{
					DiffArgs:     test.inputDefaults,
					TemplateArgs: test.inputTemplateDefaults,
				},
			}).appendExtraDiffFlags(test.inputFlags, test.inputOpts)
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("For input %v %v, expected %v, but got %v", test.inputFlags, test.inputOpts, test.expected, result)
			}
		})
	}
}

func Test_appendExtraSyncFlags(t *testing.T) {
	tests := []struct {
		name          string
		inputFlags    []string
		inputOpts     *SyncOpts
		inputDefaults []string

		expected []string
	}{
		{
			name:       "Skipping default flags, because diffOpts is provided",
			inputFlags: []string{"aaaaa"},
			inputOpts: &SyncOpts{
				SyncArgs: "-bbbb --cccc",
			},
			inputDefaults: []string{"-dddd", "--eeee"},
			expected:      []string{"aaaaa", "-bbbb", "--cccc"},
		},
		{
			name:          "Use default flags, because diffOpts is not provided",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"-dddd", "--eeee"},
			expected:      []string{"aaaaa", "-dddd", "--eeee"},
		},
		{
			name:          "Don't add non-flag arguments",
			inputFlags:    []string{"aaaaa"},
			inputDefaults: []string{"-d=ddd", "non-flag", "--eeee"},
			expected:      []string{"aaaaa", "-d=ddd", "--eeee"},
		},
		{
			name: "Preserve an explicitly empty flag value",
			inputOpts: &SyncOpts{
				SyncArgs: "--description= --wait",
			},
			expected: []string{"--description=", "--wait"},
		},
		{
			name:          "Quoted value with spaces from helmDefaults.syncArgs",
			inputDefaults: []string{`--description "my release notes"`, "--wait"},
			expected:      []string{"--description", "my release notes", "--wait"},
		},
		{
			name:          "Value with spaces written as its own helmDefaults.syncArgs entry",
			inputDefaults: []string{"--description", "my release notes", "--wait"},
			expected:      []string{"--description", "my release notes", "--wait"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := (&HelmState{
				HelmDefaults: HelmSpec{
					SyncArgs: test.inputDefaults,
				},
			}).appendExtraSyncFlags(test.inputFlags, test.inputOpts)
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("For input %v %v, expected %v, but got %v", test.inputFlags, test.inputOpts, test.expected, result)
			}
		})
	}
}

func TestHelmState_appendApiVersionsFlags(t *testing.T) {
	tests := []struct {
		name               string
		kubeVersion        string
		flags              []string
		expectedFlags      []string
		releaseKubeVersion string
		releaseApiVersion  []string
		stateKubeVersion   string
		stateApiVersion    []string
	}{
		{
			name:          "no kubeVersion is set",
			expectedFlags: []string{},
		},
		{
			name:          "flags are kept",
			flags:         []string{"--flag1", "--flag2"},
			expectedFlags: []string{"--flag1", "--flag2"},
		},
		{
			name:          "kubeVersion is set",
			kubeVersion:   "1.18.0",
			expectedFlags: []string{"--kube-version", "1.18.0"},
		},
		{
			name:               "kubeVersion is set from release",
			releaseKubeVersion: "1.19.0",
			expectedFlags:      []string{"--kube-version", "1.19.0"},
		},
		{
			name:               "kubeVersion from release hasn't priority",
			kubeVersion:        "1.18.0",
			releaseKubeVersion: "1.19.0",
			expectedFlags:      []string{"--kube-version", "1.18.0"},
		},
		{
			name:             "kubeVersion is set from state",
			stateKubeVersion: "1.18.0",
			expectedFlags:    []string{"--kube-version", "1.18.0"},
		},
		{
			name:               "kubeVersion from state hasn't priority",
			stateKubeVersion:   "1.18.0",
			releaseKubeVersion: "1.19.0",
			expectedFlags:      []string{"--kube-version", "1.19.0"},
		},
		{
			name:               "kubeVersion priority",
			stateKubeVersion:   "1.18.0",
			releaseKubeVersion: "1.19.0",
			kubeVersion:        "1.20.0",
			expectedFlags:      []string{"--kube-version", "1.20.0"},
		},
		{
			name:            "api-version are set from state",
			stateApiVersion: []string{"v1,v2"},
			expectedFlags:   []string{"--api-versions", "v1,v2"},
		},
		{
			name:              "api-version are set from release",
			releaseApiVersion: []string{"v1,v2"},
			expectedFlags:     []string{"--api-versions", "v1,v2"},
		},
		{
			name:              "api-version priority",
			stateApiVersion:   []string{"v1"},
			releaseApiVersion: []string{"v2"},
			expectedFlags:     []string{"--api-versions", "v2"},
		},
		{
			name:            "api-version multiple values",
			stateApiVersion: []string{"v1", "v2"},
			expectedFlags:   []string{"--api-versions", "v1", "--api-versions", "v2"},
		},
		{
			name:               "All kubeVersion and api-version are set",
			kubeVersion:        "1.18.0",
			stateKubeVersion:   "1.19.0",
			releaseKubeVersion: "1.20.0",
			stateApiVersion:    []string{"v1"},
			releaseApiVersion:  []string{"v2"},
			flags:              []string{"--previous-flag-1", "--previous-flag-2"},
			expectedFlags:      []string{"--previous-flag-1", "--previous-flag-2", "--api-versions", "v2", "--kube-version", "1.18.0"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.expectedFlags == nil {
				test.expectedFlags = []string{}
			}
			if test.flags == nil {
				test.flags = []string{}
			}
			state := &HelmState{
				KubeVersion: test.stateKubeVersion,
				ApiVersions: test.stateApiVersion,
			}
			r := &ReleaseSpec{
				KubeVersion: test.releaseKubeVersion,
				ApiVersions: test.releaseApiVersion,
			}
			result := state.appendApiVersionsFlags(test.flags, r, test.kubeVersion)
			assert.Equal(t, test.expectedFlags, result)
		})
	}
}

func TestGetOCIChartPath(t *testing.T) {
	tests := []struct {
		name              string
		tempDir           string
		repositories      []RepositorySpec
		release           *ReleaseSpec
		chartName         string
		chartVersion      string
		outputDirTemplate string
		expectedPath      string
		expectedErr       bool
	}{
		{
			name:    "OCI chart with template",
			tempDir: "charts",
			release: &ReleaseSpec{
				Name:  "karpenter",
				Chart: "karpenter/karpenter",
			},
			chartName:         "karpenter",
			chartVersion:      "0.37.0",
			outputDirTemplate: "{{ .OutputDir }}/",
			expectedPath:      "charts/",
			expectedErr:       false,
		},
		{
			name:    "OCI chart with template containing unknown values",
			tempDir: "charts",
			release: &ReleaseSpec{
				Name:  "karpenter",
				Chart: "karpenter/karpenter",
			},
			chartName:         "karpenter",
			chartVersion:      "0.37.0",
			outputDirTemplate: "{{ .SomethingThatDoesNotExist }}/",
			expectedPath:      "",
			expectedErr:       true,
		},
		{
			name:    "OCI chart without template",
			tempDir: "charts",
			release: &ReleaseSpec{
				Name:  "karpenter",
				Chart: "karpenter/karpenter",
			},
			chartName:    "karpenter",
			chartVersion: "0.37.0",
			expectedPath: "charts/karpenter/karpenter/0.37.0",
			expectedErr:  false,
		},
		{
			name:    "OCI chart of a configured repository",
			tempDir: "charts",
			repositories: []RepositorySpec{
				{Name: "karpenter", URL: "public.ecr.aws:443/karpenter", OCI: true},
			},
			release: &ReleaseSpec{
				Name:    "karpenter",
				Chart:   "karpenter/karpenter",
				Version: "0.37.0",
			},
			chartName:    "karpenter",
			chartVersion: "0.37.0",
			expectedPath: "charts/oci__public_ecr_aws_443/karpenter/karpenter/0.37.0",
		},
		{
			name:    "OCI chart with full URL",
			tempDir: "charts",
			release: &ReleaseSpec{
				Name:    "karpenter",
				Chart:   "oci://public.ecr.aws:443/karpenter/karpenter",
				Version: "0.37.0",
			},
			chartName:    "karpenter",
			chartVersion: "0.37.0",
			expectedPath: "charts/oci__public_ecr_aws_443/karpenter/karpenter/0.37.0",
		},
		{
			name:    "OCI chart pinned to a digest",
			tempDir: "charts",
			release: &ReleaseSpec{
				Name:    "karpenter",
				Chart:   "karpenter/karpenter",
				Version: "0.37.0@sha256:abc",
			},
			chartName:    "karpenter",
			chartVersion: "0.37.0",
			expectedPath: "charts/karpenter/karpenter/0.37.0@sha256_abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				Repositories: tt.repositories,
			}
			path, err := st.getOCIChartPath(tt.tempDir, tt.release, tt.chartName, tt.chartVersion, tt.outputDirTemplate)

			if tt.expectedErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expectedPath, path)
			}
		})
	}
}

// TestIsVersionConstraint checks the semver-parser-based constraint detector.
// Exact semvers (including with a "v" prefix, prerelease metadata that may
// contain "x", or build metadata that may contain "x") are not constraints.
// Anything the Masterminds/semver parser accepts as a constraint — operator
// forms AND wildcard segment forms (1.x, 1.X) — is a constraint. Values that
// are neither (empty, "latest", junk) return false: helm handles those
// separately elsewhere.
func TestIsVersionConstraint(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		// exact versions — never constraints
		{"1.0.1", false},
		{"v1.0.1", false},
		{"1.0.0-rc.1", false},
		{"1.0.0+build.1", false},
		// exact versions where "x" appears in prerelease or build metadata:
		// must NOT be misclassified as wildcard constraints
		{"1.0.0-alpha.x", false},
		{"1.0.0+x", false},
		{"1.0.0+build.x.1", false},
		// operator constraints
		{"~1", true},
		{"~1.0", true},
		{"^1", true},
		{"^2.0.0", true},
		{"*", true},
		{">=1.0.0", true},
		{">=1.0.0 <2.0.0", true}, // whitespace-separated range
		{">1.0", true},
		{"<2.0", true},
		{"!=1.0.0", true},
		{"1.0.0 || 2.0.0", true},
		{"1.0.0,2.0.0", true},
		// wildcard-segment constraints — the case that a character scan missed
		{"1.x", true},
		{"1.X", true},
		{"1.x.x", true},
		{"1.X.X", true},
		{"1.2.x", true},
		{"1.2.X", true},
		{"v1.x", true},
		// partial semvers — Masterminds' parser accepts them as versions, but
		// helm's OCI resolution (registry.GetTagMatchingVersionOrConstraint)
		// only treats a version string as an exact pin when a registry tag
		// literally equals it; otherwise "1"/"1.2" float as ranges. They must
		// therefore be classified as constraints and resolved before caching.
		{"1", true},
		{"1.2", true},
		{"v1.2", true},
		{"0", true},
		{"v1", true},
		// neither a valid version nor a valid constraint — handled elsewhere,
		// resolver skips them so the raw string keeps flowing to helm.
		{"", false},
		{"latest", false},
		{"not-a-version", false},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			require.Equal(t, tt.want, isVersionConstraint(tt.version))
		})
	}
}

// TestResolveOCIConstraintVersion exercises the pre-cache constraint resolver.
// The stubbed helm implementation stands in for `helm show chart ... --version
// <constraint>` and returns whatever Chart.yaml version the test wants; the
// resolver must forward the returned version back to the caller so downstream
// cache-key derivation uses the concrete tag rather than the raw constraint.
func TestResolveOCIConstraintVersion(t *testing.T) {
	const (
		releaseName     = "app"
		chartRef        = "myrepo/app"
		qualified       = "registry.example.com/charts/app"
		resolvedVersion = "1.0.1"
	)
	baseRepositories := []RepositorySpec{
		{Name: "myrepo", URL: "registry.example.com/charts", OCI: true},
	}

	newState := func(defaults HelmSpec) *HelmState {
		return &HelmState{
			HelmDefaults: defaults,
			Repositories: baseRepositories,
			logger:       logger,
			valsRuntime:  valsRuntime,
		}
	}

	trueVal := true
	falseVal := false

	tests := []struct {
		name             string
		defaults         HelmSpec
		release          ReleaseSpec
		qualifiedRef     string
		version          string
		stubbedResolved  string
		stubbedErr       error
		expectHelmCalled bool
		expectVersion    string
		expectChanged    bool
		expectErr        bool
	}{
		{
			name:             "constraint resolves to concrete version",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1"},
			qualifiedRef:     qualified,
			version:          "~1",
			stubbedResolved:  resolvedVersion,
			expectHelmCalled: true,
			expectVersion:    resolvedVersion,
			expectChanged:    true,
		},
		{
			// Wildcard-segment constraint has no operator character but must
			// still be detected as a constraint and resolved (regression
			// coverage for the semver-parser-based isVersionConstraint fix).
			name:             "wildcard segment constraint resolves to concrete version",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "1.x"},
			qualifiedRef:     qualified,
			version:          "1.x",
			stubbedResolved:  resolvedVersion,
			expectHelmCalled: true,
			expectVersion:    resolvedVersion,
			expectChanged:    true,
		},
		{
			// Partial semver ("1.2") parses as a version but floats as a range
			// in helm's OCI tag matching, so it must also be resolved.
			name:             "partial version resolves to concrete version",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "1.2"},
			qualifiedRef:     qualified + ":1.2",
			version:          "1.2",
			stubbedResolved:  resolvedVersion,
			expectHelmCalled: true,
			expectVersion:    resolvedVersion,
			expectChanged:    true,
		},
		{
			name:             "exact version bypasses resolver",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: resolvedVersion},
			qualifiedRef:     qualified + ":" + resolvedVersion,
			version:          resolvedVersion,
			expectHelmCalled: false,
			expectVersion:    resolvedVersion,
			expectChanged:    false,
		},
		{
			name:             "empty version bypasses resolver",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef},
			qualifiedRef:     qualified,
			version:          "",
			expectHelmCalled: false,
			expectChanged:    false,
		},
		{
			name:             "digest-pinned ref bypasses resolver even with constraint version",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1"},
			qualifiedRef:     qualified + "@sha256:deadbeef",
			version:          "~1",
			expectHelmCalled: false,
			expectVersion:    "~1",
			expectChanged:    false,
		},
		{
			name:             "opt-out via HelmDefaults keeps raw constraint",
			defaults:         HelmSpec{ResolveOCIVersions: &falseVal},
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1"},
			qualifiedRef:     qualified,
			version:          "~1",
			expectHelmCalled: false,
			expectVersion:    "~1",
			expectChanged:    false,
		},
		{
			name:             "opt-out at release level wins over helmDefaults",
			defaults:         HelmSpec{ResolveOCIVersions: &trueVal},
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1", ResolveOCIVersions: &falseVal},
			qualifiedRef:     qualified,
			version:          "~1",
			expectHelmCalled: false,
			expectChanged:    false,
		},
		{
			name:             "resolver returns empty version is an error",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1"},
			qualifiedRef:     qualified,
			version:          "~1",
			stubbedResolved:  "",
			expectHelmCalled: true,
			expectErr:        true,
		},
		{
			name:             "resolver returns same version as constraint reports no change",
			release:          ReleaseSpec{Name: releaseName, Chart: chartRef, Version: "~1"},
			qualifiedRef:     qualified,
			version:          "~1",
			stubbedResolved:  "~1",
			expectHelmCalled: true,
			expectVersion:    "~1",
			expectChanged:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Several subtests share the same chart+constraint; keep the
			// in-process resolution memo out of the picture.
			resetResolvedOCIConstraintsForTest()
			called := false
			var gotFlags []string
			helm := &exectest.Helm{
				ShowChartWithFlagsFunc: func(chartPath string, flags ...string) (chart.Metadata, error) {
					called = true
					gotFlags = flags
					if tt.stubbedErr != nil {
						return chart.Metadata{}, tt.stubbedErr
					}
					return chart.Metadata{Version: tt.stubbedResolved}, nil
				},
			}
			st := newState(tt.defaults)
			resolved, changed, err := st.resolveOCIConstraintVersion(&tt.release, helm, tt.qualifiedRef, tt.version)

			require.Equalf(t, tt.expectHelmCalled, called, "helm.ShowChartWithFlags call expectation mismatch")
			if tt.expectHelmCalled {
				// The resolver must pass --version <constraint> so helm can
				// resolve against the registry rather than a cached index.
				require.Contains(t, gotFlags, "--version")
				require.Contains(t, gotFlags, tt.version)
			}
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectChanged, changed)
			if tt.expectVersion != "" {
				require.Equal(t, tt.expectVersion, resolved)
			}
		})
	}
}

// TestSkipOCIConstraintResolution checks the tri-state skip logic: the CLI
// --skip-refresh flag forces skipping; otherwise an explicit per-release
// skipRefresh wins; otherwise helmDefaults.skipRefresh decides.
func TestSkipOCIConstraintResolution(t *testing.T) {
	falseVal, trueVal := false, true
	tests := []struct {
		name     string
		opts     ChartPrepareOptions
		release  ReleaseSpec
		defaults HelmSpec
		want     bool
	}{
		{
			name: "CLI flag forces skip",
			opts: ChartPrepareOptions{SkipRefresh: true},
			want: true,
		},
		{
			name: "no flags set resolves",
			want: false,
		},
		{
			name:    "release-level skipRefresh skips",
			release: ReleaseSpec{SkipRefresh: &trueVal},
			want:    true,
		},
		{
			name:     "release-level skipRefresh=false beats helmDefaults=true",
			release:  ReleaseSpec{SkipRefresh: &falseVal},
			defaults: HelmSpec{SkipRefresh: true},
			want:     false,
		},
		{
			name:     "helmDefaults.skipRefresh applies when release is unset",
			defaults: HelmSpec{SkipRefresh: true},
			want:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{HelmDefaults: tt.defaults}
			require.Equal(t, tt.want, st.skipOCIConstraintResolution(&tt.release, tt.opts))
		})
	}
}

// TestResolveOCIConstraintVersion_Memoized verifies the in-process resolution
// memo: the second lookup of the same chart+constraint must not hit the
// registry again, while a different constraint on the same chart is a distinct
// key and does.
func TestResolveOCIConstraintVersion_Memoized(t *testing.T) {
	resetResolvedOCIConstraintsForTest()

	const (
		repoURL   = "registry.example.com/charts"
		chartRef  = "myrepo/memo"
		qualified = repoURL + "/memo"
	)
	calls := 0
	helm := &exectest.Helm{
		ShowChartWithFlagsFunc: func(_ string, flags ...string) (chart.Metadata, error) {
			calls++
			return chart.Metadata{Version: "1.0.1"}, nil
		},
	}
	st := &HelmState{
		Repositories: []RepositorySpec{{Name: "myrepo", URL: repoURL, OCI: true}},
		logger:       logger,
		valsRuntime:  valsRuntime,
	}

	first, changed, err := st.resolveOCIConstraintVersion(&ReleaseSpec{Name: "app", Chart: chartRef, Version: "~1"}, helm, qualified, "~1")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "1.0.1", first)
	require.Equal(t, 1, calls)

	// Same chart+constraint: served from the memo, no second registry call.
	second, changed, err := st.resolveOCIConstraintVersion(&ReleaseSpec{Name: "app2", Chart: chartRef, Version: "~1"}, helm, qualified, "~1")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "1.0.1", second)
	require.Equal(t, 1, calls, "the second lookup must be served from the in-process memo")

	// A different constraint on the same chart is a different memo key.
	_, _, err = st.resolveOCIConstraintVersion(&ReleaseSpec{Name: "app3", Chart: chartRef, Version: "^1"}, helm, qualified, "^1")
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

// noOpChartInspector is a helmexec.Interface implementation that intentionally
// does NOT satisfy helmexec.ChartInspector. It exists to prove that
// resolveOCIConstraintVersion degrades gracefully when a third-party helm
// implementation predates the ShowChartWithFlags capability, instead of
// requiring every downstream mock to grow the new method.
type noOpChartInspector struct {
	helmexec.Interface
}

// TestResolveOCIConstraintVersion_ChartInspectorFallback confirms that a helm
// implementation lacking the ChartInspector capability causes the resolver to
// return the raw constraint unchanged with no error, keeping backward
// compatibility for third-party helmexec.Interface implementations.
func TestResolveOCIConstraintVersion_ChartInspectorFallback(t *testing.T) {
	resetResolvedOCIConstraintsForTest()
	const (
		repoName  = "myrepo"
		repoURL   = "registry.example.com/charts"
		chartRef  = "myrepo/fallbackchart"
		qualified = "registry.example.com/charts/fallbackchart"
	)
	st := &HelmState{
		Repositories: []RepositorySpec{
			{Name: repoName, URL: repoURL, OCI: true},
		},
		logger:      logger,
		valsRuntime: valsRuntime,
	}
	release := &ReleaseSpec{Name: "fallback", Chart: chartRef, Version: "~1"}
	helm := &noOpChartInspector{}

	// Sanity: noOpChartInspector satisfies Interface but not ChartInspector.
	var _ helmexec.Interface = helm
	_, isInspector := any(helm).(helmexec.ChartInspector)
	require.False(t, isInspector, "test setup: noOpChartInspector must NOT implement ChartInspector")

	resolved, changed, err := st.resolveOCIConstraintVersion(release, helm, qualified, "~1")
	require.NoError(t, err)
	require.False(t, changed, "no ChartInspector capability => must not change version")
	require.Equal(t, "~1", resolved, "no ChartInspector capability => must return raw constraint")
}

func TestHelmState_chartOCIFlags(t *testing.T) {
	tests := []struct {
		name     string
		spec     *ReleaseSetSpec
		expected []string
	}{
		{
			name: "CaFile enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:   "oci-repo",
						URL:    "registry/repo-path",
						OCI:    true,
						CaFile: "cafile",
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{
				"--ca-file",
				"cafile",
			},
		},
		{
			name: "CertFile enabled and KeyFile disabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:     "oci-repo",
						URL:      "registry/repo-path",
						OCI:      true,
						CertFile: "certfile",
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{},
		},
		{
			name: "CertFile disabled and KeyFile enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:    "oci-repo",
						URL:     "registry/repo-path",
						OCI:     true,
						KeyFile: "keyfile",
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{},
		},
		{
			name: "CertFile and KeyFile enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:     "oci-repo",
						URL:      "registry/repo-path",
						OCI:      true,
						CertFile: "certfile",
						KeyFile:  "keyfile",
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{
				"--cert-file",
				"certfile",
				"--key-file",
				"keyfile",
			},
		},
		{
			name: "SkipTLSVerify enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:          "oci-repo",
						URL:           "registry/repo-path",
						OCI:           true,
						SkipTLSVerify: true,
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{
				"--insecure-skip-tls-verify",
			},
		},
		{
			name: "PlainHttp enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:      "oci-repo",
						URL:       "registry/repo-path",
						OCI:       true,
						PlainHttp: true,
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{
				"--plain-http",
			},
		},
		{
			name: "PlainHttp and TLS options enabled",
			spec: &ReleaseSetSpec{
				Repositories: []RepositorySpec{
					{
						Name:          "oci-repo",
						URL:           "registry/repo-path",
						OCI:           true,
						PlainHttp:     true,
						CaFile:        "cafile",
						CertFile:      "certfile",
						KeyFile:       "keyfile",
						SkipTLSVerify: true,
					},
				},
				Releases: []ReleaseSpec{
					{
						Chart: "oci-repo/chartname",
					},
				},
			},
			expected: []string{
				"--plain-http",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				ReleaseSetSpec: *tt.spec,
			}
			flags := st.chartOCIFlags(&tt.spec.Releases[0])
			require.Equal(t, tt.expected, flags)
		})
	}
}

// TestGetOCIChart_VerifyAndKeyringFlags verifies the flags helmfile hands to
// `helm chart pull` for an OCI release: the repository's verify/keyring are
// passed once, and the release's own settings take precedence over them, as
// they already do for non-OCI charts in flagsForUpgrade. A constraint version
// also exercises the `helm show chart` round-trip, which builds its flags the
// same way.
func TestGetOCIChart_VerifyAndKeyringFlags(t *testing.T) {
	tests := []struct {
		name           string
		repoVerify     bool
		repoKeyring    string
		releaseVerify  *bool
		releaseKeyring string
		version        string
		wantPull       []string
		wantShow       []string
	}{
		{
			name:        "verify and keyring from repository",
			repoVerify:  true,
			repoKeyring: "keyring.pgp",
			version:     "1.0.0",
			wantPull:    []string{"--verify", "--keyring", "keyring.pgp", "--version", "1.0.0"},
		},
		{
			name:          "release disables verify from repository",
			repoVerify:    true,
			version:       "1.0.0",
			releaseVerify: new(false),
			wantPull:      []string{"--version", "1.0.0"},
		},
		{
			name:           "release keyring overrides repository keyring",
			repoKeyring:    "repo.pgp",
			version:        "1.0.0",
			releaseKeyring: "release.pgp",
			wantPull:       []string{"--keyring", "release.pgp", "--version", "1.0.0"},
		},
		// A constraint version adds a `helm show chart` round-trip. It must honor
		// the same release precedence, while the pull receives the resolved tag.
		{
			name:           "constraint resolution honors release flags in helm show chart",
			repoVerify:     true,
			repoKeyring:    "keyring.pgp",
			version:        "~1.0.0",
			releaseVerify:  new(false),
			releaseKeyring: "release.pgp",
			wantPull:       []string{"--keyring", "release.pgp", "--version", "1.0.1"},
			wantShow:       []string{"--keyring", "release.pgp", "--version", "~1.0.0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetChartCacheForTest()
			resetResolvedOCIConstraintsForTest()
			t.Setenv(envvar.CacheHome, t.TempDir())

			st := &HelmState{
				Repositories: []RepositorySpec{{
					Name: "oci-repo", URL: "registry/repo-path", OCI: true, Verify: tt.repoVerify, Keyring: tt.repoKeyring,
				}},
				logger: logger,
				fs:     filesystem.DefaultFileSystem(),
			}
			release := &ReleaseSpec{
				Name: "app", Chart: "oci-repo/chartname", Version: tt.version,
				Verify: tt.releaseVerify, Keyring: tt.releaseKeyring,
			}
			var gotShow []string
			helm := &exectest.Helm{
				Helm3: true,
				ShowChartWithFlagsFunc: func(_ string, flags ...string) (chart.Metadata, error) {
					gotShow = flags
					return chart.Metadata{Version: "1.0.1"}, nil
				},
			}

			_, err := st.getOCIChart(release, "", helm, ChartPrepareOptions{SkipDeps: true})
			require.NoError(t, err)
			require.Equal(t, [][]string{tt.wantPull}, helm.PulledChartFlags)
			require.Equal(t, tt.wantShow, gotShow)
		})
	}
}

func TestIsOCIChart(t *testing.T) {
	cases := []struct {
		st       *HelmState
		chart    string
		expected bool
	}{
		{&HelmState{}, "oci://myrepo/mychart", true},
		{&HelmState{}, "oci://myrepo/mychart:1.0.0", true},
		{&HelmState{}, "myrepo/mychart", false},
		{&HelmState{}, "myrepo/mychart:1.0.0", false},
		{
			&HelmState{
				Repositories: []RepositorySpec{
					{
						Name: "ocirepo",
						URL:  "ocirepo.com",
						OCI:  true,
					},
				},
			},
			"ocirepo/chart",
			true,
		},
		{
			&HelmState{
				Repositories: []RepositorySpec{
					{
						Name: "nonocirepo",
						URL:  "nonocirepo.com",
					},
				},
			},
			"nonocirepo/chart",
			false,
		},
	}

	for _, c := range cases {
		actual := c.st.IsOCIChart(c.chart)
		if actual != c.expected {
			t.Errorf("IsOCIChart(%s) = %t; expected %t", c.chart, actual, c.expected)
		}
	}
}

func TestAppendVerifyFlags(t *testing.T) {
	st := &HelmState{}

	tests := []struct {
		name         string
		repo         []RepositorySpec
		helmDefaults HelmSpec
		release      *ReleaseSpec
		expected     []string
	}{
		{
			name:         "Release with true verify flag",
			release:      &ReleaseSpec{Verify: new(true)},
			repo:         nil,
			helmDefaults: HelmSpec{},
			expected:     []string{"--verify"},
		},
		{
			name:         "Release with false verify flag",
			release:      &ReleaseSpec{Verify: new(false)},
			repo:         nil,
			helmDefaults: HelmSpec{},
			expected:     []string(nil),
		},
		{
			name:         "Repository with verify flag",
			helmDefaults: HelmSpec{},
			repo: []RepositorySpec{
				{
					Name:   "myrepo",
					Verify: true,
				},
			},
			release: &ReleaseSpec{
				Chart: "myrepo/mychart",
			},
			expected: []string{"--verify"},
		},
		{
			name: "Helm defaults with verify flag",
			repo: nil,
			helmDefaults: HelmSpec{
				Verify: true,
			},
			release:  &ReleaseSpec{},
			expected: []string{"--verify"},
		},
		{
			name:         "No verify flag",
			repo:         nil,
			helmDefaults: HelmSpec{},
			release:      &ReleaseSpec{},
			expected:     []string(nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st.ReleaseSetSpec.Repositories = tt.repo
			st.ReleaseSetSpec.HelmDefaults = tt.helmDefaults
			flags := st.appendVerifyFlags(nil, tt.release)
			assert.Equal(t, tt.expected, flags)
		})
	}
}

// TestChartFetchFlags verifies that chartFetchFlags (used to prefetch shared
// remote charts, see issue #2741) matches the chart-acquisition flags
// flagsForUpgrade applies for a normal (non-prefetched) remote chart: version,
// verify, keyring, and TLS/plain-http flags.
func TestChartFetchFlags(t *testing.T) {
	tests := []struct {
		name         string
		repo         []RepositorySpec
		helmDefaults HelmSpec
		release      *ReleaseSpec
		expected     []string
	}{
		{
			name:     "exact version",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", Version: "1.2.3"},
			expected: []string{"--version", "1.2.3"},
		},
		{
			name:     "version range",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", Version: ">=1.0.0 <2.0.0"},
			expected: []string{"--version", ">=1.0.0 <2.0.0"},
		},
		{
			name:     "no version means latest",
			release:  &ReleaseSpec{Chart: "myrepo/mychart"},
			expected: nil,
		},
		{
			name:     "devel release",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", Devel: new(true)},
			expected: []string{"--devel"},
		},
		{
			name:     "release-level verify and keyring",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", Verify: new(true), Keyring: "/keys/release.gpg"},
			expected: []string{"--verify", "--keyring", "/keys/release.gpg"},
		},
		{
			name: "repo-level verify and keyring",
			repo: []RepositorySpec{{Name: "myrepo", Verify: true, Keyring: "/keys/repo.gpg"}},
			release: &ReleaseSpec{
				Chart: "myrepo/mychart",
			},
			expected: []string{"--verify", "--keyring", "/keys/repo.gpg"},
		},
		{
			name:         "helmDefaults-level verify and keyring",
			helmDefaults: HelmSpec{Verify: true, Keyring: "/keys/default.gpg"},
			release:      &ReleaseSpec{Chart: "myrepo/mychart"},
			expected:     []string{"--verify", "--keyring", "/keys/default.gpg"},
		},
		{
			name:     "release-level plain http",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", PlainHttp: true},
			expected: []string{"--plain-http"},
		},
		{
			name:     "release-level insecure skip tls verify",
			release:  &ReleaseSpec{Chart: "myrepo/mychart", InsecureSkipTLSVerify: true},
			expected: []string{"--insecure-skip-tls-verify"},
		},
		{
			name: "OCI chart skips verify and keyring but keeps download flags",
			repo: []RepositorySpec{{Name: "myrepo", OCI: true, Verify: true, Keyring: "/keys/repo.gpg"}},
			release: &ReleaseSpec{
				Chart:     "myrepo/mychart",
				PlainHttp: true,
			},
			expected: []string{"--plain-http"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.ReleaseSetSpec.Repositories = tt.repo
			st.ReleaseSetSpec.HelmDefaults = tt.helmDefaults
			flags := st.chartFetchFlags(tt.release)
			assert.Equal(t, tt.expected, flags)
		})
	}
}

// TestHelmState_setStringFlags tests the setStringFlags method
func TestHelmState_setStringFlags(t *testing.T) {
	tests := []struct {
		name            string
		setStringValues []SetValue
		want            []string
		wantErr         bool
	}{
		{
			name: "single value",
			setStringValues: []SetValue{
				{
					Name:  "key",
					Value: new("value"),
				},
			},
			want:    []string{"--set-string", "key=value"},
			wantErr: false,
		},
		{
			name: "multiple values",
			setStringValues: []SetValue{
				{
					Name:   "key",
					Values: []any{"value1", "value2"},
				},
			},
			want:    []string{"--set-string", "key={value1,value2}"},
			wantErr: false,
		},
		{
			name: "backslash in value",
			setStringValues: []SetValue{
				{
					Name:  "key",
					Value: new(`C:\temp\new`),
				},
			},
			want:    []string{"--set-string", `key=C:\\temp\\new`},
			wantErr: false,
		},
		{
			name: "backslash in value list item",
			setStringValues: []SetValue{
				{
					Name:   "key",
					Values: []any{`z\`, "second"},
				},
			},
			want:    []string{"--set-string", `key={z\\,second}`},
			wantErr: false,
		},
		{
			name: "backslash with braces and comma in value",
			setStringValues: []SetValue{
				{
					Name:  "key",
					Value: new(`C:\temp\{a,b}`),
				},
			},
			want:    []string{"--set-string", `key=C:\\temp\\\{a\,b\}`},
			wantErr: false,
		},
		{
			name: "rendered value error",
			setStringValues: []SetValue{
				{
					Name:  "key",
					Value: new("ref+echo://value"),
				},
			},
			want:    []string{"--set-string", "key=value"},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{
				valsRuntime: valsRuntime,
			}
			got, err := st.setStringFlags(tt.setStringValues, false)
			if (err != nil) != tt.wantErr {
				t.Errorf("setStringFlags() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("setStringFlags() got = %v, want %v", got, tt.want)
			}
		})
	}
}

// An explicit empty value must reach helm like `--set key=`, also after a release is cloned,
// while an omitted or null value is still ignored.
func TestSetFlags_EmptyValue(t *testing.T) {
	t.Run("with go.yaml.in/yaml/v3", func(t *testing.T) {
		testSetFlagsEmptyValue(t, true)
	})

	t.Run("with go.yaml.in/yaml/v2", func(t *testing.T) {
		testSetFlagsEmptyValue(t, false)
	})
}

func testSetFlagsEmptyValue(t *testing.T, goYamlV3 bool) {
	t.Helper()

	prev := runtime.GoYamlV3
	runtime.GoYamlV3 = goYamlV3
	t.Cleanup(func() {
		runtime.GoYamlV3 = prev
	})

	entries := `
- name: empty
  value: ""
- name: "null"
  value:
- name: omitted
- name: list
  value: ""
  values: [a]
`
	var release ReleaseSpec
	require.NoError(t, yaml.Unmarshal([]byte("set:"+entries+"setString:"+entries), &release))
	cloned, err := release.Clone()
	require.NoError(t, err)

	st := &HelmState{valsRuntime: valsRuntime}

	got, err := st.setFlags(cloned.SetValues, false)
	require.NoError(t, err)
	require.Equal(t, []string{"--set", "empty=", "--set", "list={a}"}, got)

	got, err = st.setStringFlags(cloned.SetStringValues, false)
	require.NoError(t, err)
	require.Equal(t, []string{"--set-string", "empty=", "--set-string", "list={a}"}, got)
}

func TestPrepareDiffReleases_ValueControlReleaseOverride(t *testing.T) {
	tests := []struct {
		flags        []string
		diffOptions  *DiffOpts
		helmDefaults *HelmSpec
		release      *ReleaseSpec
	}{
		{
			flags:        []string{"--reuse-values"},
			diffOptions:  &DiffOpts{},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reuse-values-from-release",
				ReuseValues: new(true),
			},
		},
		{
			flags: []string{"--reuse-values"},
			diffOptions: &DiffOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reuse-values-from-cli",
				ReuseValues: new(false),
			},
		},
		{
			flags: []string{"--reuse-values"},
			diffOptions: &DiffOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
			release: &ReleaseSpec{
				Name:        "reuse-values-all",
				ReuseValues: new(true),
			},
		},
		{
			flags:       []string{"--reset-values"},
			diffOptions: &DiffOpts{},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
			release: &ReleaseSpec{
				Name:        "reset-values-from-helm-defaults",
				ReuseValues: new(false),
			},
		},
		{
			flags:        []string{"--reset-values"},
			diffOptions:  &DiffOpts{},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reset-values-from-release",
				ReuseValues: new(false),
			},
		},
		{
			flags: []string{"--reset-values"},
			diffOptions: &DiffOpts{
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reset-values-cli-overrides-release",
				ReuseValues: new(true),
			},
		},
	}

	for _, tt := range tests {
		releases := []ReleaseSpec{
			*tt.release,
		}
		state := &HelmState{
			Releases:     releases,
			HelmDefaults: *tt.helmDefaults,
			logger:       logger,
			valsRuntime:  valsRuntime,
		}
		helm := &exectest.Helm{
			Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
		}
		results, es := state.prepareDiffReleases(helm, []string{}, 1, false, false, false, []string{}, false, false, false, tt.diffOptions)

		require.Len(t, es, 0)
		require.Len(t, results, 1)

		r := results[0]

		require.Equal(t, tt.flags, r.flags, "Wrong value control flag for release %s", r.release.Name)
	}
}

func TestPrepareSyncReleases_ValueControlReleaseOverride(t *testing.T) {
	tests := []struct {
		flags        []string
		syncOptions  *SyncOpts
		helmDefaults *HelmSpec
		release      *ReleaseSpec
	}{
		{
			flags:        []string{"--reuse-values"},
			syncOptions:  &SyncOpts{},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reuse-values-from-release",
				ReuseValues: new(true),
			},
		},
		{
			flags: []string{"--reuse-values"},
			syncOptions: &SyncOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reuse-values-from-cli",
				ReuseValues: new(false),
			},
		},
		{
			flags: []string{"--reuse-values"},
			syncOptions: &SyncOpts{
				ReuseValues: true,
			},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
			release: &ReleaseSpec{
				Name:        "reuse-values-all",
				ReuseValues: new(true),
			},
		},
		{
			flags:       []string{"--reset-values"},
			syncOptions: &SyncOpts{},
			helmDefaults: &HelmSpec{
				ReuseValues: true,
			},
			release: &ReleaseSpec{
				Name:        "reset-values-from-helm-defaults",
				ReuseValues: new(false),
			},
		},
		{
			flags:        []string{"--reset-values"},
			syncOptions:  &SyncOpts{},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reset-values-from-release",
				ReuseValues: new(false),
			},
		},
		{
			flags: []string{"--reset-values"},
			syncOptions: &SyncOpts{
				ResetValues: true,
			},
			helmDefaults: &HelmSpec{},
			release: &ReleaseSpec{
				Name:        "reset-values-cli-overrides-release",
				ReuseValues: new(true),
			},
		},
	}

	for _, tt := range tests {
		releases := []ReleaseSpec{
			*tt.release,
		}
		state := &HelmState{
			Releases:     releases,
			HelmDefaults: *tt.helmDefaults,
			logger:       logger,
			valsRuntime:  valsRuntime,
		}
		helm := &exectest.Helm{
			Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{},
		}
		results, es := state.prepareSyncReleases(helm, []string{}, 1, tt.syncOptions)

		require.Len(t, es, 0)
		require.Len(t, results, 1)

		r := results[0]

		require.Equal(t, tt.flags, r.flags, "Wrong value control flag for release %s", r.release.Name)
	}
}

func TestChartCacheKey(t *testing.T) {
	st := &HelmState{}

	// Test case 1: release with version
	release1 := &ReleaseSpec{
		Chart:   "stable/nginx",
		Version: "1.2.3",
	}

	key1 := st.getChartCacheKey(release1)
	expected1 := ChartCacheKey{Chart: "stable/nginx", Version: "1.2.3"}

	if key1 != expected1 {
		t.Errorf("Expected %+v, got %+v", expected1, key1)
	}

	// Test case 2: release without version
	release2 := &ReleaseSpec{
		Chart: "stable/nginx",
	}

	key2 := st.getChartCacheKey(release2)
	expected2 := ChartCacheKey{Chart: "stable/nginx", Version: ""}

	if key2 != expected2 {
		t.Errorf("Expected %+v, got %+v", expected2, key2)
	}

	// Test case 3: a chart that refers to a configured repository also carries the
	// repository URL, so that the same repository name pointing to another registry
	// (e.g. in another sub-helmfile) does not share the cache entry.
	st3 := &HelmState{
		Repositories: []RepositorySpec{{Name: "stable", URL: "https://charts.example.com", OCI: true}},
	}
	release3 := &ReleaseSpec{
		Chart:   "stable/nginx",
		Version: "1.2.3",
	}

	key3 := st3.getChartCacheKey(release3)
	expected3 := ChartCacheKey{Chart: "stable/nginx", Version: "1.2.3", RepoURL: "https://charts.example.com"}

	if key3 != expected3 {
		t.Errorf("Expected %+v, got %+v", expected3, key3)
	}
}

func TestChartCache(t *testing.T) {
	st := &HelmState{}

	// Create a test key
	key := ChartCacheKey{Chart: "stable/test", Version: "1.0.0"}
	path := "/tmp/test-chart"

	// Initially, chart should not be in cache
	_, exists := st.checkChartCache(key)
	if exists {
		t.Error("Chart should not be in cache initially")
	}

	// Add to cache
	st.addToChartCache(key, path)

	// Now chart should be in cache
	cachedPath, exists := st.checkChartCache(key)
	if !exists {
		t.Error("Chart should be in cache after adding")
	}
	if cachedPath != path {
		t.Errorf("Expected path %s, got %s", path, cachedPath)
	}
}

// TestHelmState_getKubeContext tests the kube-context resolution logic
// Issue #2309: This helper is used to pass kube-context to chartify
func TestHelmState_getKubeContext(t *testing.T) {
	tests := []struct {
		name         string
		defaults     HelmSpec
		environments map[string]EnvironmentSpec
		envName      string
		override     string
		release      *ReleaseSpec
		want         string
	}{
		{
			name:     "returns empty when no context configured",
			defaults: HelmSpec{},
			release:  &ReleaseSpec{Name: "test"},
			want:     "",
		},
		{
			name: "returns release kubeContext when set",
			defaults: HelmSpec{
				KubeContext: "default-context",
			},
			release: &ReleaseSpec{
				Name:        "test",
				KubeContext: "release-context",
			},
			want: "release-context",
		},
		{
			name: "returns helmDefaults kubeContext when release not set",
			defaults: HelmSpec{
				KubeContext: "default-context",
			},
			release: &ReleaseSpec{
				Name: "test",
			},
			want: "default-context",
		},
		{
			name: "environment overrides helmDefaults when release not set",
			defaults: HelmSpec{
				KubeContext: "default-context",
			},
			environments: map[string]EnvironmentSpec{
				"production": {KubeContext: "env-context"},
			},
			envName: "production",
			release: &ReleaseSpec{
				Name: "test",
			},
			want: "env-context",
		},
		{
			name: "release overrides environment",
			defaults: HelmSpec{
				KubeContext: "default-context",
			},
			environments: map[string]EnvironmentSpec{
				"production": {KubeContext: "env-context"},
			},
			envName: "production",
			release: &ReleaseSpec{
				Name:        "test",
				KubeContext: "release-context",
			},
			want: "release-context",
		},
		{
			name: "--kube-context overrides release and environment",
			defaults: HelmSpec{
				KubeContext: "cli-context",
			},
			environments: map[string]EnvironmentSpec{
				"production": {KubeContext: "env-context"},
			},
			envName:  "production",
			override: "cli-context",
			release: &ReleaseSpec{
				Name:        "test",
				KubeContext: "release-context",
			},
			want: "cli-context",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			envName := tt.envName
			if envName == "" {
				envName = "default"
			}
			environments := tt.environments
			if environments == nil {
				environments = make(map[string]EnvironmentSpec)
			}

			state := &HelmState{
				basePath:            "./",
				OverrideKubeContext: tt.override,
				HelmDefaults:        tt.defaults,
				Environments:        environments,
				Env: environment.Environment{
					Name: envName,
				},
			}

			got := state.getKubeContext(tt.release)
			if got != tt.want {
				t.Errorf("getKubeContext() = %v, want %v", got, tt.want)
			}
		})
	}
}

// resolveOCIAdhocDepChart should rewrite a release `dependencies[].chart` value
// that uses the named-repo prefix form into a full oci:// URL whenever the
// matching `repositories:` entry has `oci: true`. All other inputs must pass
// through unchanged so we never disturb existing behavior.
func TestResolveOCIAdhocDepChart(t *testing.T) {
	state := &HelmState{
		Repositories: []RepositorySpec{
			{Name: "ociregistry", URL: "registry.example.com:5000/charts", OCI: true},
			{Name: "ociregistry-trailing", URL: "registry.example.com:5000/charts/", OCI: true},
			{Name: "stable", URL: "https://charts.helm.sh/stable"},
		},
	}

	tests := []struct {
		name      string
		chart     string
		wantOK    bool
		wantChart string
	}{
		{
			name:      "named OCI repo prefix is rewritten to oci:// URL",
			chart:     "ociregistry/redis",
			wantOK:    true,
			wantChart: "oci://registry.example.com:5000/charts/redis",
		},
		{
			name:      "trailing slash on repo URL does not produce a double slash",
			chart:     "ociregistry-trailing/redis",
			wantOK:    true,
			wantChart: "oci://registry.example.com:5000/charts/redis",
		},
		{
			name:   "non-OCI repo prefix is left alone for chartify's helm-repo-list path",
			chart:  "stable/nginx",
			wantOK: false,
		},
		{
			name:   "explicit oci:// URL is left alone (already in chartify's OCI branch)",
			chart:  "oci://registry.example.com:5000/charts/redis",
			wantOK: false,
		},
		{
			name:   "unknown repo prefix is left alone",
			chart:  "unknownrepo/something",
			wantOK: false,
		},
		{
			name:   "single-segment chart (no slash) is left alone",
			chart:  "localchart",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := state.resolveOCIAdhocDepChart(tt.chart)
			if ok != tt.wantOK {
				t.Errorf("ok: want %v, got %v", tt.wantOK, ok)
			}
			if tt.wantOK && got != tt.wantChart {
				t.Errorf("rewritten chart: want %q, got %q", tt.wantChart, got)
			}
			if !tt.wantOK && got != "" {
				t.Errorf("expected empty rewrite when ok=false, got %q", got)
			}
		})
	}
}

func TestHelmState_dirLabel(t *testing.T) {
	tests := []struct {
		name     string
		rootDir  string
		basePath string
		want     string
	}{
		{name: "both empty", rootDir: "", basePath: "", want: ""},
		{name: "rootDir empty", rootDir: "", basePath: "/abs/apps/x", want: ""},
		{name: "basePath empty", rootDir: "/abs", basePath: "", want: ""},
		{name: "equal yields .", rootDir: "/abs/root", basePath: "/abs/root", want: "."},
		{name: "nested under root", rootDir: "/abs/root", basePath: "/abs/root/apps/x", want: "apps/x"},
		{name: "deeply nested", rootDir: "/abs/root", basePath: "/abs/root/apps/x/sub", want: "apps/x/sub"},
		{name: "escapes root via ..", rootDir: "/abs/root", basePath: "/abs/other", want: ""},
		{name: "dir name starting with .. stays inside root", rootDir: "/abs/root", basePath: "/abs/root/..apps", want: "..apps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{rootDir: tt.rootDir, basePath: tt.basePath}
			assert.Equal(t, tt.want, st.dirLabel())
		})
	}
}

func TestHelmState_reservedLabelWarnings(t *testing.T) {
	tests := []struct {
		name         string
		state        *HelmState
		wantWarnings int
	}{
		{
			name:  "no labels",
			state: &HelmState{},
		},
		{
			name: "commonLabels uses dir",
			state: &HelmState{
				CommonLabels: map[string]string{DirLabel: "backend"},
			},
			wantWarnings: 1,
		},
		{
			name: "release labels use dir",
			state: &HelmState{
				Releases: []ReleaseSpec{
					{Name: "foo", Labels: map[string]string{DirLabel: "backend"}},
					{Name: "bar", Labels: map[string]string{DirLabel: "frontend"}},
				},
			},
			wantWarnings: 2,
		},
		{
			name: "template labels use dir",
			state: &HelmState{
				Templates: map[string]TemplateSpec{
					"default": {ReleaseSpec: ReleaseSpec{Labels: map[string]string{DirLabel: "backend"}}},
				},
			},
			wantWarnings: 1,
		},
		{
			name: "unrelated labels are fine",
			state: &HelmState{
				CommonLabels: map[string]string{"tier": "backend"},
				Releases: []ReleaseSpec{
					{Name: "foo", Labels: map[string]string{"team": "data"}},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings := tt.state.reservedLabelWarnings()
			assert.Len(t, warnings, tt.wantWarnings)
			for _, w := range warnings {
				assert.Contains(t, w, "will be rejected in a future release")
			}
		})
	}
}

func TestMarkExcludedReleases_UserDirLabelIsShadowed(t *testing.T) {
	tests := []struct {
		name         string
		dirLabel     string
		selector     string
		wantSelected bool
	}{
		{name: "no auto label: user value does not match dir=", dirLabel: "", selector: "dir=apps", wantSelected: false},
		{name: "no auto label: user value does not match dir!=", dirLabel: "", selector: "dir!=apps", wantSelected: true},
		{name: "auto label wins over user value for dir=", dirLabel: "infra", selector: "dir=apps", wantSelected: false},
		{name: "auto label is matched", dirLabel: "infra", selector: "dir=infra", wantSelected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			releases := []ReleaseSpec{{Name: "foo", Labels: map[string]string{DirLabel: "apps/foo"}}}

			got, err := markExcludedReleases(releases, []string{tt.selector}, nil, tt.dirLabel, false, false)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, tt.wantSelected, !got[0].Filtered)
			assert.Equal(t, "apps/foo", got[0].Labels[DirLabel], "user-facing labels stay untouched")
		})
	}
}

func TestHelmState_DiffReleases_FailedReleaseForcesUpgrade(t *testing.T) {
	// A release that exists in a non-deployed state (e.g. failed) must be
	// reported as changed even when helm-diff detects no differences when
	// the caller acts on the result (helmfile apply, or diff
	// --detailed-exitcode), so that apply reruns the upgrade instead of
	// silently skipping a release that never succeeded. A plain
	// `helmfile diff` must keep reporting no changes in that case. A
	// deployed release with no diff changes must keep producing no errors
	// and no upgrades.
	tests := []struct {
		name             string
		listStatus       string
		detailedExitCode bool
		wantChange       bool
	}{
		{name: "deployed release with no diff changes is skipped", listStatus: "deployed", detailedExitCode: true},
		{name: "failed release with no diff changes is upgraded", listStatus: "failed", detailedExitCode: true, wantChange: true},
		{name: "pending release with no diff changes is upgraded", listStatus: "pending-upgrade", detailedExitCode: true, wantChange: true},
		{name: "failed release is not reported as changed by a plain diff", listStatus: "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				Releases: []ReleaseSpec{
					{Name: "foo", Chart: "stable/foo"},
				},
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}
			var helm *exectest.Helm
			if tt.detailedExitCode {
				helm = &exectest.Helm{
					Lists: map[exectest.ListKey]helmexec.HelmReleaseOutput{
						{Filter: "^foo$", Flags: "--uninstalling --deployed --failed --pending -o yaml"}: {Chart: "foo-1.0.0", Status: tt.listStatus},
					},
				}
			} else {
				// A plain diff must not probe the deployed state at all.
				helm = &exectest.Helm{
					Lists:                map[exectest.ListKey]helmexec.HelmReleaseOutput{},
					FailOnUnexpectedList: true,
				}
			}

			rs, errs := state.DiffReleases(helm, []string{}, 1, tt.detailedExitCode, false, false, []string{}, false, false, false, false, false)

			if !tt.wantChange {
				if len(errs) > 0 {
					t.Fatalf("expected no errors, got %v", errs)
				}
				if len(rs) > 0 {
					t.Fatalf("expected no upgraded releases, got %v", rs)
				}
				return
			}

			if len(errs) != 1 {
				t.Fatalf("expected exactly one changed-release error, got %v", errs)
			}
			relErr, ok := errs[0].(*ReleaseError)
			if !ok || relErr.Code != 2 {
				t.Fatalf("expected a ReleaseError with helm-diff exit code 2, got %v", errs[0])
			}
			if len(rs) != 1 || rs[0].Name != "foo" {
				t.Fatalf("expected release foo to be marked for upgrade, got %v", rs)
			}
		})
	}
}

func TestWriteReleasesValuesAppliesSet(t *testing.T) {
	dir := t.TempDir()
	setFile := filepath.Join(dir, "payload.txt")
	require.NoError(t, os.WriteFile(setFile, []byte("001\n"), 0600))
	st := &HelmState{
		RenderedValues: map[string]any{},
		FilePath:       filepath.Join(dir, "helmfile.yaml"),
		logger:         logger,
		fs:             filesystem.DefaultFileSystem(),
		valsRuntime:    valsRuntime,
	}
	st.Releases = []ReleaseSpec{{
		Name: "example",
		SetValues: []SetValue{
			{Name: "replicas", Value: new("2")},
			{Name: "image.tag", Value: new("release-set")},
			{Name: "labels", Values: []any{"one", "two,three"}},
			// Escaped on the way out to the flag and unescaped by Helm's parser on the way back.
			{Name: "regex", Value: new(`a\.b,c{d}`)},
			{Name: "payload", File: setFile},
		},
		SetStringValues: []SetValue{
			{Name: "precision", Value: new("true")},
			{Name: "payload", Value: new("ignored-string")},
		},
		Values: []any{map[string]any{
			"replicas": 1,
			"image":    map[string]any{"tag": "release", "repository": "example"},
		}},
	}}

	additional := filepath.Join(dir, "additional.yaml")
	require.NoError(t, os.WriteFile(additional, []byte("replicas: 3\n"), 0600))
	for _, tt := range []struct {
		name     string
		set      []string
		replicas int
		tag      string
	}{
		{name: "release set", replicas: 2, tag: "release-set"},
		{
			// Helm applies --set-string and --set-file after every --set, so the CLI cannot
			// override them: payload stays the set.file content and precision stays "true".
			name:     "CLI set overrides release set",
			set:      []string{"replicas=4", "image.tag=override", "payload=ignored", "precision=false"},
			replicas: 4,
			tag:      "override",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output.yaml")
			require.Empty(t, st.WriteReleasesValues(nil, []string{additional}, &WriteValuesOpts{
				Set:                tt.set,
				OutputFileTemplate: output,
			}))

			data, err := os.ReadFile(output)
			require.NoError(t, err)
			var got struct {
				Replicas  int
				Labels    []string
				Regex     string
				Payload   string
				Precision any
				Image     struct {
					Tag        string
					Repository string
				}
			}
			require.NoError(t, yaml.Unmarshal(data, &got))
			assert.Equal(t, tt.replicas, got.Replicas)
			assert.Equal(t, tt.tag, got.Image.Tag)
			assert.Equal(t, "example", got.Image.Repository)
			assert.Equal(t, []string{"one", "two,three"}, got.Labels)
			assert.Equal(t, `a\.b,c{d}`, got.Regex)
			assert.Equal(t, "001\n", got.Payload)
			assert.Equal(t, "true", got.Precision)
		})
	}

	t.Run("CLI set without release set entries", func(t *testing.T) {
		dir := t.TempDir()
		cliOnly := &HelmState{
			RenderedValues: map[string]any{},
			FilePath:       filepath.Join(dir, "helmfile.yaml"),
			logger:         logger,
			fs:             filesystem.DefaultFileSystem(),
			valsRuntime:    valsRuntime,
			Releases: []ReleaseSpec{{
				Name: "cli-only",
				Values: []any{map[string]any{
					"replicas": 1,
					"image":    map[string]any{"repository": "example"},
				}},
			}},
		}

		var got struct {
			Replicas int
			Image    struct {
				Repository string
			}
		}
		writeValuesOutput(t, cliOnly, WriteValuesOpts{Set: []string{"replicas=5"}}, &got)
		assert.Equal(t, 5, got.Replicas)
		assert.Equal(t, "example", got.Image.Repository)
	})

	t.Run("relative set file", func(t *testing.T) {
		// `helmfile -f sub/dir/helmfile.yaml` stores sub/dir as basePath; set.file paths are relative to it.
		basePath := filepath.Join(t.TempDir(), "sub", "dir")
		require.NoError(t, os.MkdirAll(basePath, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(basePath, "payload.txt"), []byte("relative\n"), 0600))
		relative := &HelmState{
			RenderedValues: map[string]any{},
			FilePath:       filepath.Join(basePath, "helmfile.yaml"),
			basePath:       basePath,
			logger:         logger,
			fs:             filesystem.DefaultFileSystem(),
			valsRuntime:    valsRuntime,
			Releases: []ReleaseSpec{{
				Name:      "relative",
				SetValues: []SetValue{{Name: "payload", File: "payload.txt"}},
			}},
		}

		var got struct {
			Payload string
		}
		writeValuesOutput(t, relative, WriteValuesOpts{}, &got)
		assert.Equal(t, "relative\n", got.Payload)
	})

	t.Run("missing set file", func(t *testing.T) {
		dir := t.TempDir()
		missing := &HelmState{
			RenderedValues: map[string]any{},
			FilePath:       filepath.Join(dir, "helmfile.yaml"),
			basePath:       dir,
			logger:         logger,
			fs:             filesystem.DefaultFileSystem(),
			valsRuntime:    valsRuntime,
			Releases: []ReleaseSpec{{
				Name:      "missing-file",
				SetValues: []SetValue{{Name: "payload", File: "payload.txt"}},
			}},
		}
		output := filepath.Join(dir, "output.yaml")

		errs := missing.WriteReleasesValues(nil, nil, &WriteValuesOpts{OutputFileTemplate: output})
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "applying set values for release missing-file")
		assert.ErrorContains(t, errs[0], "payload.txt")
		_, err := os.Stat(output)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

// writeValuesOutput runs WriteReleasesValues without additional values files, writing
// to a fresh output file, and decodes the YAML it wrote into got.
func writeValuesOutput(t *testing.T, st *HelmState, opts WriteValuesOpts, got any) {
	t.Helper()
	opts.OutputFileTemplate = filepath.Join(t.TempDir(), "output.yaml")
	require.Empty(t, st.WriteReleasesValues(nil, nil, &opts))

	data, err := os.ReadFile(opts.OutputFileTemplate)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, got))
}

// TestHelmState_UnittestReleases_InvalidPathSkipsRelease verifies that a
// release whose unitTests list a path outside the chart directory is reported
// and not unit-tested, rather than run with the paths that preceded the
// invalid one, or with none at all. With --fail-fast, the invalid release
// also stops the run before any later release is touched.
func TestHelmState_UnittestReleases_InvalidPathSkipsRelease(t *testing.T) {
	bad := func(unitTests ...string) ReleaseSpec {
		return ReleaseSpec{Name: "bad", Chart: "test/chart", UnitTests: unitTests}
	}
	good := ReleaseSpec{Name: "good", Chart: "test/chart", UnitTests: []string{"tests/good"}}
	wantGood := []exectest.Release{
		{Name: "good", Flags: []string{"--file", "tests/good/*_test.yaml"}},
	}

	tests := []struct {
		name       string
		releases   []ReleaseSpec
		failFast   bool
		wantErrs   int
		wantTested []exectest.Release
	}{
		{
			name:       "invalid path only",
			releases:   []ReleaseSpec{bad("../tests"), good},
			wantErrs:   1,
			wantTested: wantGood,
		},
		{
			name:       "parent directory",
			releases:   []ReleaseSpec{bad(".."), good},
			wantErrs:   1,
			wantTested: wantGood,
		},
		{
			name:       "invalid path after a valid one",
			releases:   []ReleaseSpec{bad("tests/a", "/abs/tests"), good},
			wantErrs:   1,
			wantTested: wantGood,
		},
		{
			// "missing-values" fails while building its flags, so it is only
			// reported if the loop carries on past "bad" instead of stopping there.
			name: "fail-fast stops at the invalid release",
			releases: []ReleaseSpec{
				bad("../tests"),
				{Name: "missing-values", Chart: "test/chart", UnitTests: []string{"tests/x"}, Values: []any{"no-such-values.yaml"}},
				good,
			},
			failFast: true,
			wantErrs: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &HelmState{
				basePath:       "./",
				Releases:       tt.releases,
				Env:            environment.Environment{Name: "default"},
				RenderedValues: map[string]any{},
				valsRuntime:    valsRuntime,
				logger:         logger,
				fs:             filesystem.DefaultFileSystem(),
			}
			helm := &exectest.Helm{Version: semver.MustParse("3.18.6")}

			errs := state.UnittestReleases(helm, nil, nil, 1, &UnittestOpts{FailFast: tt.failFast})

			require.Len(t, errs, tt.wantErrs)
			assert.ErrorContains(t, errs[0], `release "bad": unitTests path`)
			assert.Equal(t, tt.wantTested, helm.Unittested)
		})
	}
}
