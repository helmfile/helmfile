package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/environment"
	"github.com/helmfile/helmfile/pkg/remote"
	"github.com/helmfile/helmfile/pkg/testhelper"
)

// TestInheritedEnvironmentKubeContext covers a sub-helmfile that receives the parent's resolved
// environment (inherits: [environments]), which the loader passes to ParseAndLoad as ctxEnv.
// The child's own environment of the same name overrides the parent's kubeContext, like it
// overrides the parent's values (see loadEnvValues: MergeMaps(ctxEnv.Values, newEnv.Values)).
// helmDefaults.kubeContext stays below both: it only fills the gap when neither the parent's
// nor the child's environment sets a kubeContext.
func TestInheritedEnvironmentKubeContext(t *testing.T) {
	const releases = `
releases:
- name: app
  chart: incubator/raw
  namespace: ns-{{ .Release.KubeContext }}
`
	const releaseWithContext = `
releases:
- name: app
  chart: incubator/raw
  namespace: ns-{{ .Release.KubeContext }}
  kubeContext: release-cluster
`
	const childEnvWithContext = `
environments:
  prod:
    kubeContext: child-cluster
---
`
	const childEnvWithoutContext = `
environments:
  prod:
    values: []
---
`
	const helmDefaultsWithContext = `
helmDefaults:
  kubeContext: defaults-cluster
---
`

	tests := []struct {
		name         string
		child        string
		parent       *environment.Environment
		override     string
		wantEnv      string
		wantEffected string
	}{
		{
			name:         "parent kubeContext reaches a child without environments",
			child:        releases,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			wantEnv:      "prod-cluster",
			wantEffected: "prod-cluster",
		},
		{
			name:         "parent kubeContext reaches a child environment that sets none",
			child:        childEnvWithoutContext + releases,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			wantEnv:      "prod-cluster",
			wantEffected: "prod-cluster",
		},
		{
			name:         "child environment kubeContext overrides the parent's",
			child:        childEnvWithContext + releases,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			wantEnv:      "child-cluster",
			wantEffected: "child-cluster",
		},
		{
			name:         "child environment kubeContext applies when the parent has none",
			child:        childEnvWithContext + releases,
			parent:       &environment.Environment{Name: "prod"},
			wantEnv:      "child-cluster",
			wantEffected: "child-cluster",
		},
		{
			name:         "parent kubeContext beats the child's helmDefaults",
			child:        helmDefaultsWithContext + releases,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			wantEnv:      "prod-cluster",
			wantEffected: "prod-cluster",
		},
		{
			name:         "helmDefaults fills the gap when neither environment sets a kubeContext",
			child:        helmDefaultsWithContext + releases,
			parent:       &environment.Environment{Name: "prod"},
			wantEnv:      "",
			wantEffected: "defaults-cluster",
		},
		{
			name:         "release kubeContext beats the inherited environment",
			child:        releaseWithContext,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			wantEnv:      "prod-cluster",
			wantEffected: "release-cluster",
		},
		{
			name:         "--kube-context beats the inherited environment and the release",
			child:        releaseWithContext,
			parent:       &environment.Environment{Name: "prod", KubeContext: "prod-cluster"},
			override:     "cli-cluster",
			wantEnv:      "prod-cluster",
			wantEffected: "cli-cluster",
		},
		{
			name:         "no kubeContext anywhere",
			child:        releases,
			parent:       &environment.Environment{Name: "prod"},
			wantEnv:      "",
			wantEffected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const file = "/path/to/sub.yaml"
			fs := testhelper.NewTestFs(map[string]string{})
			fs.Cwd = "/path/to"
			r := remote.NewRemote(logger, fs.Cwd, fs.ToFileSystem())

			st, err := NewCreator(logger, fs.ToFileSystem(), nil, nil, "", "", r, false, "").
				ParseAndLoad([]byte(tt.child), "/path/to", file, "prod", true, true, false, tt.parent, nil)
			require.NoError(t, err)
			require.Equal(t, tt.wantEnv, st.Env.KubeContext)

			st.OverrideKubeContext = tt.override

			expanded, err := st.ExecuteTemplates()
			require.NoError(t, err)

			release := &expanded.Releases[0]
			require.Equal(t, tt.wantEffected, expanded.getKubeContext(release))
			if tt.override == "" {
				// The effective context is stored in the release, so templates, hooks and needs see it.
				require.Equal(t, tt.wantEffected, release.KubeContext)
				require.Equal(t, "ns-"+tt.wantEffected, release.Namespace)
			}
		})
	}
}
