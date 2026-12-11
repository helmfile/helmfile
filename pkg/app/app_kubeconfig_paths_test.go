package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/config"
)

// TestNewResolvesRelativeKubeconfigAgainstInvocationDir covers #2167: a single-file
// run changes the working directory to the helmfile's directory before it runs helm,
// so a relative --kubeconfig or KUBECONFIG entry must still name the file the user
// meant after that change.
func TestNewResolvesRelativeKubeconfigAgainstInvocationDir(t *testing.T) {
	sep := string(os.PathListSeparator)
	absPath := filepath.Join(t.TempDir(), "kubeconfig.yaml")

	tests := []struct {
		name           string
		kubeconfigFlag string
		kubeconfigEnv  *string
		wantFlag       func(cwd string) string
		wantEnv        func(cwd string) *string
	}{
		{
			name:           "relative --kubeconfig",
			kubeconfigFlag: filepath.Join("project", "kubeconfig.yaml"),
			wantFlag:       func(cwd string) string { return filepath.Join(cwd, "project", "kubeconfig.yaml") },
		},
		{
			name:     "no --kubeconfig stays empty",
			wantFlag: func(string) string { return "" },
		},
		{
			name:           "absolute --kubeconfig is unchanged",
			kubeconfigFlag: absPath,
			wantFlag:       func(string) string { return absPath },
		},
		{
			name:          "relative KUBECONFIG",
			kubeconfigEnv: new(filepath.Join("project", "kubeconfig.yaml")),
			wantEnv: func(cwd string) *string {
				return new(filepath.Join(cwd, "project", "kubeconfig.yaml"))
			},
		},
		{
			name: "KUBECONFIG list with relative, absolute and empty entries",
			kubeconfigEnv: new(strings.Join([]string{
				"a.yaml", absPath, "", filepath.Join("..", "c.yaml"),
			}, sep)),
			wantEnv: func(cwd string) *string {
				return new(strings.Join([]string{
					filepath.Join(cwd, "a.yaml"),
					absPath,
					"",
					filepath.Join(filepath.Dir(cwd), "c.yaml"),
				}, sep))
			},
		},
		{
			name:          "empty KUBECONFIG stays empty",
			kubeconfigEnv: new(""),
			wantEnv:       func(string) *string { return new("") },
		},
		{
			name:    "unset KUBECONFIG stays unset",
			wantEnv: func(string) *string { return nil },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			t.Chdir(cwd)

			t.Setenv("KUBECONFIG", "")
			if tt.kubeconfigEnv == nil {
				require.NoError(t, os.Unsetenv("KUBECONFIG"))
			} else {
				t.Setenv("KUBECONFIG", *tt.kubeconfigEnv)
			}

			globalImpl := config.NewGlobalImpl(&config.GlobalOptions{Kubeconfig: tt.kubeconfigFlag})
			a := New(config.NewPrintEnvImpl(globalImpl, &config.PrintEnvOptions{}))

			if tt.wantFlag != nil {
				assert.Equal(t, tt.wantFlag(cwd), a.Kubeconfig)
			}
			if tt.wantEnv != nil {
				gotEnv, set := os.LookupEnv("KUBECONFIG")
				want := tt.wantEnv(cwd)
				if want == nil {
					assert.False(t, set, "KUBECONFIG should stay unset, got %q", gotEnv)
					return
				}
				assert.True(t, set)
				assert.Equal(t, *want, gotEnv)
			}
		})
	}
}
