package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/environment"
	"github.com/helmfile/helmfile/pkg/state"
)

// newFakeAPIServer returns a server that answers the discovery /version request with gitVersion.
func newFakeAPIServer(t *testing.T, gitVersion string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"major":"1","minor":"0","gitVersion":%q}`, gitVersion)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDetectKubeVersion_UsesStateKubeContext verifies that the auto-detected kubeVersion passed to
// helm-diff comes from the cluster the releases target, not the kubeconfig's current context.
func TestDetectKubeVersion_UsesStateKubeContext(t *testing.T) {
	current := newFakeAPIServer(t, "v1.29.0")
	target := newFakeAPIServer(t, "v1.34.1")

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters:
- name: current
  cluster:
    server: %s
- name: target
  cluster:
    server: %s
contexts:
- name: current
  context:
    cluster: current
- name: target
  context:
    cluster: target
current-context: current
users: []
`, current.URL, target.URL), 0o600))

	tests := []struct {
		name string
		app  *App
		st   *state.HelmState
	}{
		{
			name: "helmDefaults.kubeContext",
			app:  &App{Kubeconfig: kubeconfig},
			st: &state.HelmState{
				HelmDefaults: state.HelmSpec{KubeContext: "target"},
			},
		},
		{
			name: "environment kubeContext",
			app:  &App{Kubeconfig: kubeconfig},
			st: &state.HelmState{
				Env: environment.Environment{Name: "prod", KubeContext: "target"},
			},
		},
		{
			name: "--kube-context",
			app:  &App{Kubeconfig: kubeconfig, OverrideKubeContext: "target"},
			st: &state.HelmState{
				OverrideKubeContext: "target",
				HelmDefaults:        state.HelmSpec{KubeContext: "current"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, "1.34.1", tt.app.detectKubeVersion(tt.st))
		})
	}

	t.Run("no kubeContext falls back to the current context", func(t *testing.T) {
		a := &App{Kubeconfig: kubeconfig}
		require.Equal(t, "1.29.0", a.detectKubeVersion(&state.HelmState{}))
	})
}
