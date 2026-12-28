package state

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/helmfile/chartify"
	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/envvar"
	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/testutil"
	"github.com/helmfile/helmfile/pkg/yaml"
)

func TestAppendLabelsFlags(t *testing.T) {
	enabled := true
	disabled := false
	tests := []struct {
		name     string
		defaults *bool
		release  *bool
		fromCLI  bool
		expected []string
	}{
		{
			name:     "release false overrides helm defaults",
			defaults: &enabled,
			release:  &disabled,
			expected: []string{},
		},
		{
			name:     "helm defaults applies when release is unset",
			defaults: &enabled,
			expected: []string{"--labels", "app=test"},
		},
		{
			name:     "release true overrides helm defaults",
			defaults: &disabled,
			release:  &enabled,
			expected: []string{"--labels", "app=test"},
		},
		{
			name:     "does not append labels when unset",
			expected: []string{},
		},
		{
			name:     "cli flag overrides release false",
			release:  &disabled,
			fromCLI:  true,
			expected: []string{"--labels", "app=test"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{HelmDefaults: HelmSpec{SyncReleaseLabels: tt.defaults}}
			release := &ReleaseSpec{SyncReleaseLabels: tt.release, Labels: map[string]string{"app": "test"}}

			got := st.appendLabelsFlags([]string{}, testutil.NewVersionHelmExec("3.13.0"), release, tt.fromCLI)

			require.Equal(t, tt.expected, got)
		})
	}
}

func TestAppendWaitForJobsFlags(t *testing.T) {
	tests := []struct {
		name     string
		release  *ReleaseSpec
		syncOpts *SyncOpts
		helmSpec HelmSpec
		expected []string
	}{
		{
			name:     "release wait for jobs",
			release:  &ReleaseSpec{WaitForJobs: &[]bool{true}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			expected: []string{"--wait-for-jobs"},
		},
		{
			name:     "cli flags wait for jobs",
			release:  &ReleaseSpec{},
			syncOpts: &SyncOpts{WaitForJobs: true},
			helmSpec: HelmSpec{},
			expected: []string{"--wait-for-jobs"},
		},
		{
			name:     "helm defaults wait for jobs",
			release:  &ReleaseSpec{},
			syncOpts: nil,
			helmSpec: HelmSpec{WaitForJobs: true},
			expected: []string{"--wait-for-jobs"},
		},
		{
			name:     "release wait for jobs false",
			release:  &ReleaseSpec{WaitForJobs: &[]bool{false}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{WaitForJobs: true},
			expected: []string{},
		},
		{
			name:     "cli flags wait for jobs false",
			release:  &ReleaseSpec{},
			syncOpts: &SyncOpts{},
			helmSpec: HelmSpec{WaitForJobs: true},
			expected: []string{"--wait-for-jobs"},
		},
		{
			name:     "helm defaults wait for jobs false",
			release:  &ReleaseSpec{},
			syncOpts: nil,
			helmSpec: HelmSpec{WaitForJobs: false},
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.helmSpec
			got := st.appendWaitForJobsFlags([]string{}, tt.release, tt.syncOpts)
			require.Equalf(t, tt.expected, got, "appendWaitForJobsFlags() = %v, want %v", got, tt.expected)
		})
	}
}

func TestAppendWaitFlags(t *testing.T) {
	tests := []struct {
		name     string
		release  *ReleaseSpec
		syncOpts *SyncOpts
		helmSpec HelmSpec
		helm     helmexec.Interface
		expected []string
	}{
		// --wait
		{
			name:     "release wait",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "cli flags wait",
			release:  &ReleaseSpec{},
			syncOpts: &SyncOpts{Wait: true},
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "helm defaults wait",
			release:  &ReleaseSpec{},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: true},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "release wait false",
			release:  &ReleaseSpec{Wait: &[]bool{false}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: true},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{},
		},
		{
			name:     "cli flags wait false",
			release:  &ReleaseSpec{},
			syncOpts: &SyncOpts{},
			helmSpec: HelmSpec{Wait: true},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "helm defaults wait false",
			release:  &ReleaseSpec{},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: false},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{},
		},
		// --wait-retries flag has been removed from Helm
		{
			name:     "release wait and retry unsupported",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], WaitRetries: &[]int{1}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "release wait and retry - retries ignored",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], WaitRetries: &[]int{1}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "no wait retry",
			release:  &ReleaseSpec{WaitRetries: &[]int{1}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{},
		},
		{
			name:     "cli flags wait and retry - retries ignored",
			release:  &ReleaseSpec{},
			syncOpts: &SyncOpts{Wait: true, WaitRetries: 2},
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "helm defaults wait retry - retries ignored",
			release:  &ReleaseSpec{},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: true, WaitRetries: 3},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "release wait default retries - retries ignored",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{WaitRetries: 4},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "release retries default wait - retries ignored",
			release:  &ReleaseSpec{WaitRetries: &[]int{5}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: true},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		// helm-legacy track mode with Helm v4
		{
			name:     "helm-legacy track mode with Helm v4",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], TrackMode: "helm-legacy"},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{"--wait=legacy"},
		},
		{
			name:     "helm-legacy track mode with Helm v4 from syncOpts",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0]},
			syncOpts: &SyncOpts{TrackMode: "helm-legacy"},
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{"--wait=legacy"},
		},
		{
			name:     "helm-legacy track mode with Helm v4 from helmDefaults",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0]},
			syncOpts: nil,
			helmSpec: HelmSpec{TrackMode: "helm-legacy"},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{"--wait=legacy"},
		},
		{
			name:     "helm-legacy track mode with Helm v3 shows warning and uses --wait",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], Name: "test-release", TrackMode: "helm-legacy"},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("3.15.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "helm-legacy track mode without wait flag",
			release:  &ReleaseSpec{Wait: &[]bool{false}[0], Name: "test-release", TrackMode: "helm-legacy"},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{},
		},
		{
			name:     "helm track mode with Helm v4 uses --wait",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], TrackMode: "helm"},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{"--wait"},
		},
		{
			// Kubedog tracking does not customize the helm --wait strategy.
			// helm runs with its default waiter — wedges are recovered by
			// the safety-valve helm-killer in helmx.go, so we don't try to
			// pick a "less buggy" wait strategy in advance. This keeps the
			// wait-flag logic identical to upstream helmfile.
			name:     "kubedog track mode with Helm v4 and wait true uses plain --wait",
			release:  &ReleaseSpec{Wait: &[]bool{true}[0], TrackMode: "kubedog"},
			syncOpts: nil,
			helmSpec: HelmSpec{},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{"--wait"},
		},
		{
			name:     "kubedog track mode with Helm v4 and explicit wait false skips --wait",
			release:  &ReleaseSpec{Wait: &[]bool{false}[0], TrackMode: "kubedog"},
			syncOpts: nil,
			helmSpec: HelmSpec{Wait: true},
			helm:     testutil.NewVersionHelmExec("4.0.0"),
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buffer bytes.Buffer
			st := &HelmState{}
			st.HelmDefaults = tt.helmSpec
			st.logger = helmexec.NewLogger(&buffer, "debug")
			got := st.appendWaitFlags([]string{}, tt.helm, tt.release, tt.syncOpts)
			require.Equalf(t, tt.expected, got, "appendWaitFlags() = %v, want %v", got, tt.expected)

			// Check for warning message when helm-legacy is used with Helm v3
			if tt.name == "helm-legacy track mode with Helm v3 shows warning and uses --wait" {
				require.Contains(t, buffer.String(), "trackMode 'helm-legacy' requires Helm v4")
				require.Contains(t, buffer.String(), tt.release.Name)
			}
		})
	}
}

func TestAppendCascadeFlags(t *testing.T) {
	type args struct {
		flags    []string
		release  *ReleaseSpec
		cascade  string
		helm     helmexec.Interface
		helmSpec HelmSpec
		expected []string
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "no cascade when helm less than 3.11.0",
			args: args{
				flags:    []string{},
				release:  &ReleaseSpec{},
				cascade:  "background",
				helm:     testutil.NewVersionHelmExec("3.11.0"),
				expected: []string{},
			},
		},
		{
			name: "cascade from release",
			args: args{
				flags:    []string{},
				release:  &ReleaseSpec{Cascade: &[]string{"background", "background"}[0]},
				cascade:  "",
				helm:     testutil.NewVersionHelmExec("3.12.1"),
				expected: []string{"--cascade", "background"},
			},
		},
		{
			name: "cascade from cmd flag",
			args: args{
				flags:    []string{},
				release:  &ReleaseSpec{},
				cascade:  "background",
				helm:     testutil.NewVersionHelmExec("3.12.1"),
				expected: []string{"--cascade", "background"},
			},
		},
		{
			name: "cascade from helm defaults",
			args: args{
				flags:    []string{},
				release:  &ReleaseSpec{},
				helmSpec: HelmSpec{Cascade: &[]string{"background", "background"}[0]},
				cascade:  "",
				helm:     testutil.NewVersionHelmExec("3.12.1"),
				expected: []string{"--cascade", "background"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.args.helmSpec
			got := st.appendCascadeFlags(tt.args.flags, tt.args.helm, tt.args.release, tt.args.cascade)
			require.Equalf(t, tt.args.expected, got, "appendCascadeFlags() = %v, want %v", got, tt.args.expected)
		})
	}
}
func TestAppendSuppressOutputLineRegexFlags(t *testing.T) {
	tests := []struct {
		name                    string
		flags                   []string
		release                 *ReleaseSpec
		suppressOutputLineRegex []string
		helmDefaults            HelmSpec
		expected                []string
	}{
		{
			name:                    "release suppress output line regex",
			flags:                   []string{},
			release:                 &ReleaseSpec{SuppressOutputLineRegex: []string{"regex1", "regex2"}},
			suppressOutputLineRegex: nil,
			helmDefaults:            HelmSpec{},
			expected:                []string{"--suppress-output-line-regex", "regex1", "--suppress-output-line-regex", "regex2"},
		},
		{
			name:                    "cmd suppress output line regex",
			flags:                   []string{},
			release:                 &ReleaseSpec{},
			suppressOutputLineRegex: []string{"regex1", "regex2"},
			helmDefaults:            HelmSpec{},
			expected:                []string{"--suppress-output-line-regex", "regex1", "--suppress-output-line-regex", "regex2"},
		},
		{
			name:                    "helm defaults suppress output line regex",
			flags:                   []string{},
			release:                 &ReleaseSpec{},
			suppressOutputLineRegex: nil,
			helmDefaults:            HelmSpec{SuppressOutputLineRegex: []string{"regex1", "regex2"}},
			expected:                []string{"--suppress-output-line-regex", "regex1", "--suppress-output-line-regex", "regex2"},
		},
		{
			name:                    "empty suppress output line regex",
			flags:                   []string{},
			release:                 &ReleaseSpec{},
			suppressOutputLineRegex: nil,
			helmDefaults:            HelmSpec{},
			expected:                []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.helmDefaults
			got := st.appendSuppressOutputLineRegexFlags(tt.flags, tt.release, tt.suppressOutputLineRegex)
			require.Equalf(t, tt.expected, got, "appendSuppressOutputLineRegexFlags() = %v, want %v", got, tt.expected)
		})
	}
}

func TestAppendShowOnlyFlags(t *testing.T) {
	tests := []struct {
		name         string
		templateOpts []string
		expected     []string
	}{
		{
			name:         "cli template show only with 1 file",
			templateOpts: []string{"templates/config.yaml"},
			expected:     []string{"--show-only", "templates/config.yaml"},
		},
		{
			name:         "cli template show only with 2 files",
			templateOpts: []string{"templates/config.yaml", "templates/resources.yaml"},
			expected:     []string{"--show-only", "templates/config.yaml", "--show-only", "templates/resources.yaml"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			got := st.appendShowOnlyFlags([]string{}, tt.templateOpts)
			require.Equalf(t, tt.expected, got, "appendShowOnlyFlags() = %v, want %v", got, tt.expected)
		})
	}
}

func TestAppendHideNotesFlags(t *testing.T) {
	type args struct {
		flags    []string
		helm     helmexec.Interface
		helmSpec HelmSpec
		opt      *SyncOpts
		expected []string
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "no hide-notes when helm less than 3.16.0",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.15.0"),
				opt: &SyncOpts{
					HideNotes: true,
				},
				expected: []string{},
			},
		},
		{
			name: "hide-notes from cmd flag",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.16.0"),
				opt: &SyncOpts{
					HideNotes: true,
				},
				expected: []string{"--hide-notes"},
			},
		},
		{
			name: "no hide-notes when ops is nil",
			args: args{
				flags:    []string{},
				helm:     testutil.NewVersionHelmExec("3.16.0"),
				opt:      nil,
				expected: []string{},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.args.helmSpec
			got := st.appendHideNotesFlags(tt.args.flags, tt.args.helm, tt.args.opt)
			require.Equalf(t, tt.args.expected, got, "appendHideNotesFlags() = %v, want %v", got, tt.args.expected)
		})
	}
}

func TestAppendTakeOwnershipFlagsForUpgrade(t *testing.T) {
	type args struct {
		flags    []string
		helm     helmexec.Interface
		helmSpec HelmSpec
		opt      *SyncOpts
		release  *ReleaseSpec
		expected []string
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "no take-ownership when helm less than 3.17.0",
			args: args{
				flags:   []string{},
				release: &ReleaseSpec{},
				helm:    testutil.NewVersionHelmExec("3.16.0"),
				opt: &SyncOpts{
					TakeOwnership: true,
				},
				expected: []string{},
			},
		},
		{
			name: "take-ownership from cmd flag",
			args: args{
				flags:   []string{},
				helm:    testutil.NewVersionHelmExec("3.17.0"),
				release: &ReleaseSpec{},
				opt: &SyncOpts{
					TakeOwnership: true,
				},
				expected: []string{"--take-ownership"},
			},
		},
		{
			name: "take-ownership from release",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.17.0"),
				release: &ReleaseSpec{
					TakeOwnership: &[]bool{true}[0],
				},
				opt:      &SyncOpts{},
				expected: []string{"--take-ownership"},
			},
		},
		{
			name: "release false overrides helm defaults",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.17.0"),
				helmSpec: HelmSpec{
					TakeOwnership: &[]bool{true}[0],
				},
				release: &ReleaseSpec{
					TakeOwnership: &[]bool{false}[0],
				},
				opt:      &SyncOpts{},
				expected: []string{},
			},
		},
		{
			name: "take-ownership from helm defaults",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.17.0"),
				helmSpec: HelmSpec{
					TakeOwnership: &[]bool{true}[0],
				},
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{},
				expected: []string{"--take-ownership"},
			},
		},
		{
			name: "cmd flag overrides release false",
			args: args{
				flags: []string{},
				helm:  testutil.NewVersionHelmExec("3.17.0"),
				release: &ReleaseSpec{
					TakeOwnership: &[]bool{false}[0],
				},
				opt: &SyncOpts{
					TakeOwnership: true,
				},
				expected: []string{"--take-ownership"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.args.helmSpec
			got := st.appendTakeOwnershipFlagsForUpgrade(tt.args.flags, tt.args.helm, tt.args.release, tt.args.opt.TakeOwnership)
			require.Equalf(t, tt.args.expected, got, "appendTakeOwnershipFlagsForUpgrade() = %v, want %v", got, tt.args.expected)
		})
	}
}

func TestFormatLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name:   "empty labels",
			labels: map[string]string{},
			want:   "",
		},
		{
			name:   "single label",
			labels: map[string]string{"foo": "bar"},
			want:   "foo=bar",
		},
		{
			name:   "multiple labels",
			labels: map[string]string{"foo": "bar", "baz": "qux"},
			want:   "baz=qux,foo=bar",
		},
		{
			name:   "multiple labels with empty value",
			labels: map[string]string{"foo": "bar", "baz": "qux", "quux": ""},
			want:   "baz=qux,foo=bar,quux=",
		},
		{
			name:   "multiple labels with empty key",
			labels: map[string]string{"foo": "bar", "baz": "qux", "": "quux"},
			want:   "baz=qux,foo=bar",
		},
		{
			name:   "empty label value",
			labels: map[string]string{"foo": ""},
			want:   "foo=",
		},
		{
			name:   "empty label key",
			labels: map[string]string{"": "bar"},
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatLabels(tt.labels)
			require.Equal(t, tt.want, got, "formatLabels() = %v, want %v", got, tt.want)
		})
	}
}

func TestGetReleaseHardTimeout(t *testing.T) {
	intPtr := func(i int) *int { return &i }
	tests := []struct {
		name     string
		state    HelmState
		release  ReleaseSpec
		opts     *SyncOpts
		wantSecs int
	}{
		{
			name:     "ops.Timeout wins over release.Timeout and HelmDefaults.Timeout",
			state:    HelmState{ReleaseSetSpec: ReleaseSetSpec{HelmDefaults: HelmSpec{Timeout: 100}}},
			release:  ReleaseSpec{Timeout: intPtr(200)},
			opts:     &SyncOpts{Timeout: 300},
			wantSecs: 300,
		},
		{
			name:     "release.Timeout wins over HelmDefaults.Timeout when ops is unset",
			state:    HelmState{ReleaseSetSpec: ReleaseSetSpec{HelmDefaults: HelmSpec{Timeout: 100}}},
			release:  ReleaseSpec{Timeout: intPtr(200)},
			opts:     nil,
			wantSecs: 200,
		},
		{
			name:     "HelmDefaults.Timeout used when neither ops nor release set",
			state:    HelmState{ReleaseSetSpec: ReleaseSetSpec{HelmDefaults: HelmSpec{Timeout: 100}}},
			release:  ReleaseSpec{},
			opts:     nil,
			wantSecs: 100,
		},
		{
			name:     "falls back to release.TrackTimeout when no helm timeout configured",
			state:    HelmState{},
			release:  ReleaseSpec{TrackTimeout: intPtr(450)},
			opts:     nil,
			wantSecs: 450,
		},
		{
			name:     "falls back to ops.TrackTimeout when no other timeout configured",
			state:    HelmState{},
			release:  ReleaseSpec{},
			opts:     &SyncOpts{TrackTimeout: 450},
			wantSecs: 450,
		},
		{
			name:     "10-minute default when nothing configured",
			state:    HelmState{},
			release:  ReleaseSpec{},
			opts:     nil,
			wantSecs: 600,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.state.getReleaseHardTimeout(&tt.release, tt.opts)
			if int(got.Seconds()) != tt.wantSecs {
				t.Errorf("getReleaseHardTimeout() = %v, want %ds", got, tt.wantSecs)
			}
		})
	}
}

func TestAppendServerSideFlagsForUpgrade(t *testing.T) {
	type args struct {
		flags    []string
		helm     helmexec.Interface
		helmSpec HelmSpec
		opt      *SyncOpts
		release  *ReleaseSpec
		expected []string
		wantErr  bool
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "no server-side when not configured",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{},
				expected: []string{},
			},
		},
		{
			name: "server-side from cmd flag",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{ServerSide: "true"},
				expected: []string{"--server-side", "true"},
			},
		},
		{
			name: "server-side from release",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{ServerSide: new("false")},
				opt:      &SyncOpts{},
				expected: []string{"--server-side", "false"},
			},
		},
		{
			name: "server-side from helmDefaults",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				helmSpec: HelmSpec{ServerSide: new("auto")},
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{},
				expected: []string{"--server-side", "auto"},
			},
		},
		{
			name: "release-level overrides cmd flag",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{ServerSide: new("true")},
				opt:      &SyncOpts{ServerSide: "false"},
				expected: []string{"--server-side", "true"},
			},
		},
		{
			name: "cmd flag overrides helmDefaults",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				helmSpec: HelmSpec{ServerSide: new("false")},
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{ServerSide: "true"},
				expected: []string{"--server-side", "true"},
			},
		},
		{
			name: "helm 3 with no config is ignored",
			args: args{
				flags:    []string{},
				helm:     testutil.NewVersionHelmExec("3.17.0"),
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{},
				expected: []string{},
			},
		},
		{
			name: "helm 3 with release-level config errors",
			args: args{
				flags:    []string{},
				helm:     testutil.NewVersionHelmExec("3.17.0"),
				release:  &ReleaseSpec{ServerSide: new("true")},
				opt:      &SyncOpts{},
				expected: []string{},
				wantErr:  true,
			},
		},
		{
			name: "helm 3 with helmDefaults config errors",
			args: args{
				flags:    []string{},
				helm:     testutil.NewVersionHelmExec("3.17.0"),
				helmSpec: HelmSpec{ServerSide: new("true")},
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{},
				expected: []string{},
				wantErr:  true,
			},
		},
		{
			name: "invalid value errors",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{},
				opt:      &SyncOpts{ServerSide: "yes"},
				expected: []string{},
				wantErr:  true,
			},
		},
		{
			name: "empty release-level value falls through to cmd flag",
			args: args{
				flags:    []string{},
				helm:     testutil.NewHelmExec(true),
				release:  &ReleaseSpec{ServerSide: new("")},
				opt:      &SyncOpts{ServerSide: "auto"},
				expected: []string{"--server-side", "auto"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &HelmState{}
			st.HelmDefaults = tt.args.helmSpec
			optServerSide := ""
			if tt.args.opt != nil {
				optServerSide = tt.args.opt.ServerSide
			}
			got, err := st.appendServerSideFlagsForUpgrade(tt.args.flags, tt.args.helm, tt.args.release, optServerSide)
			if tt.args.wantErr {
				require.Error(t, err, "appendServerSideFlagsForUpgrade() should return error")
			} else {
				require.NoError(t, err, "appendServerSideFlagsForUpgrade() should not return error")
				require.Equalf(t, tt.args.expected, got, "appendServerSideFlagsForUpgrade() = %v, want %v", got, tt.args.expected)
			}
		})
	}
}

func TestBuildReleaseTracker_LogsUntilReady(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: http://127.0.0.1:1
contexts:
- name: test
  context:
    cluster: test
current-context: test
`), 0600))

	tests := []struct {
		name    string
		release string
		opts    *SyncOpts
		want    bool
	}{
		{
			name: "disabled by default",
		},
		{
			name: "cli enables startup logs",
			opts: &SyncOpts{TrackLogs: true, TrackLogsUntilReady: true},
			want: true,
		},
		{
			name:    "release enables startup logs",
			release: "trackLogs: true\ntrackLogsUntilReady: true\n",
			want:    true,
		},
		{
			name:    "release false overrides cli true",
			release: "trackLogsUntilReady: false\n",
			opts:    &SyncOpts{TrackLogs: true, TrackLogsUntilReady: true},
		},
		{
			name:    "release true overrides cli false",
			release: "trackLogsUntilReady: true\n",
			opts:    &SyncOpts{TrackLogs: true},
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var release ReleaseSpec
			require.NoError(t, yaml.Unmarshal([]byte(tt.release), &release))
			st := &HelmState{kubeconfig: kubeconfig}
			_, opts, err := st.buildReleaseTracker(&release, tt.opts, false)
			require.NoError(t, err)
			require.Equal(t, tt.want, opts.LogsUntilReady)
		})
	}
}

func TestBuildReleaseTracker_LogsInterval(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: http://127.0.0.1:1
contexts:
- name: test
  context:
    cluster: test
current-context: test
`), 0600))

	tests := []struct {
		name    string
		release string
		opts    *SyncOpts
		want    time.Duration
	}{
		{
			name: "10s default when unset",
			want: 10 * time.Second,
		},
		{
			name:    "explicit cli interval overrides release setting",
			release: "trackLogsInterval: 2s\n",
			opts:    &SyncOpts{TrackLogsInterval: 30 * time.Second},
			want:    30 * time.Second,
		},
		{
			name:    "release interval used when cli flag absent",
			release: "trackLogsInterval: 2s\n",
			want:    2 * time.Second,
		},
		{
			name: "cli interval used when release unset",
			opts: &SyncOpts{TrackLogsInterval: 3 * time.Second},
			want: 3 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var release ReleaseSpec
			require.NoError(t, yaml.Unmarshal([]byte(tt.release), &release))
			st := &HelmState{kubeconfig: kubeconfig}
			_, opts, err := st.buildReleaseTracker(&release, tt.opts, false)
			require.NoError(t, err)
			require.Equal(t, tt.want, opts.LogsInterval)
		})
	}
}

func TestPrepareChartify_DependencyCondition(t *testing.T) {
	var release ReleaseSpec
	require.NoError(t, yaml.Unmarshal([]byte(`name: foo
chart: stable/foo
dependencies:
- chart: stable/envoy
  version: "1.5"
  alias: bar
  condition: global.bar.enabled
- chart: stable/envoy
  version: "1.5"
  alias: baz
`), &release))

	st := &HelmState{
		basePath:       t.TempDir(),
		fs:             filesystem.DefaultFileSystem(),
		logger:         logger,
		valsRuntime:    valsRuntime,
		RenderedValues: map[string]any{},
	}

	c, clean, err := st.PrepareChartify(testutil.NewVersionHelmExec("3.15.0"), &release, release.Chart, 0)
	require.NoError(t, err)
	t.Cleanup(clean)

	require.Equal(t, []chartify.ChartDependency{
		{Alias: "bar", Chart: "stable/envoy", Version: "1.5", Condition: "global.bar.enabled"},
		{Alias: "baz", Chart: "stable/envoy", Version: "1.5"},
	}, c.Opts.AdhocChartDependencies)
}

func TestPrepareChartify_LocalDependencyPath(t *testing.T) {
	basePath := t.TempDir()
	outsideDir := t.TempDir()
	for _, dir := range []string{basePath, outsideDir} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "charts", "child"), 0o755))
	}

	tests := []struct {
		name  string
		chart string
		want  string
	}{
		{
			name:  "relative path",
			chart: "./charts/child",
			want:  filepath.Join(basePath, "charts", "child"),
		},
		{
			name:  "absolute path in the helmfile directory",
			chart: filepath.Join(basePath, "charts", "child"),
			want:  filepath.Join(basePath, "charts", "child"),
		},
		{
			name:  "absolute path outside the helmfile directory",
			chart: filepath.Join(outsideDir, "charts", "child"),
			want:  filepath.Join(outsideDir, "charts", "child"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := ReleaseSpec{
				Name:         "foo",
				Chart:        "stable/foo",
				Dependencies: []Dependency{{Chart: tt.chart}},
			}

			st := &HelmState{
				basePath:       basePath,
				fs:             filesystem.DefaultFileSystem(),
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}

			c, clean, err := st.PrepareChartify(testutil.NewVersionHelmExec("3.15.0"), &release, release.Chart, 0)
			require.NoError(t, err)
			t.Cleanup(clean)

			require.Len(t, c.Opts.AdhocChartDependencies, 1)
			require.Equal(t, tt.want, c.Opts.AdhocChartDependencies[0].Chart)
		})
	}
}

func TestPrepareChartify_SetAndSetStringValues(t *testing.T) {
	var release ReleaseSpec
	require.NoError(t, yaml.Unmarshal([]byte(`name: foo
chart: stable/foo
forceNamespace: bar
set:
- name: image.tag
  value: v1
setString:
- name: port
  value: "8080"
- name: hosts
  values:
  - a.example.com
  - b.example.com
`), &release))

	st := &HelmState{
		basePath:       t.TempDir(),
		fs:             filesystem.DefaultFileSystem(),
		logger:         logger,
		valsRuntime:    valsRuntime,
		RenderedValues: map[string]any{},
	}

	c, clean, err := st.PrepareChartify(testutil.NewVersionHelmExec("3.15.0"), &release, release.Chart, 0)
	require.NoError(t, err)
	t.Cleanup(clean)

	require.Equal(t, []string{
		"--set", "image.tag=v1",
		"--set-string", "port=8080",
		"--set-string", "hosts={a.example.com,b.example.com}",
	}, c.Opts.SetFlags)
}

func TestPrepareChartify_DependencyDefaultVersion(t *testing.T) {
	tests := []struct {
		name    string
		chart   func(t *testing.T, basePath string) string
		version string
		want    string
	}{
		{
			name:  "repository chart without version",
			chart: func(*testing.T, string) string { return "stable/envoy" },
			want:  "*",
		},
		{
			name:  "oci chart without version",
			chart: func(*testing.T, string) string { return "oci://registry.example.com/charts/envoy" },
			want:  "*",
		},
		{
			name:    "repository chart with version",
			chart:   func(*testing.T, string) string { return "stable/envoy" },
			version: "1.5",
			want:    "1.5",
		},
		{
			name: "local chart without version",
			chart: func(t *testing.T, basePath string) string {
				chartDir := filepath.Join(basePath, "charts", "child")
				require.NoError(t, os.MkdirAll(chartDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: child\nversion: 1.2.3-rc.1\n"), 0o644))
				return "./charts/child"
			},
			want: ">=0.0.0-0",
		},
		{
			name: "local chart with version",
			chart: func(t *testing.T, basePath string) string {
				chartDir := filepath.Join(basePath, "charts", "child")
				require.NoError(t, os.MkdirAll(chartDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: child\nversion: 1.2.3\n"), 0o644))
				return "./charts/child"
			},
			version: "~1.2.0",
			want:    "~1.2.0",
		},
		{
			name: "go-getter chart without version",
			chart: func(t *testing.T, _ string) string {
				t.Setenv(envvar.CacheHome, t.TempDir())
				return initGitRepo(t, t.TempDir(), "charts/mychart", "main")
			},
			want: ">=0.0.0-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			basePath := t.TempDir()
			release := ReleaseSpec{
				Name:  "foo",
				Chart: "stable/foo",
				Dependencies: []Dependency{
					{Chart: tt.chart(t, basePath), Version: tt.version},
				},
			}

			st := &HelmState{
				basePath:       basePath,
				fs:             filesystem.DefaultFileSystem(),
				logger:         logger,
				valsRuntime:    valsRuntime,
				RenderedValues: map[string]any{},
			}

			c, clean, err := st.PrepareChartify(testutil.NewVersionHelmExec("3.15.0"), &release, release.Chart, 0)
			require.NoError(t, err)
			t.Cleanup(clean)

			require.Len(t, c.Opts.AdhocChartDependencies, 1)
			require.Equal(t, tt.want, c.Opts.AdhocChartDependencies[0].Version)
		})
	}
}
