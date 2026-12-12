package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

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
			name:          "absolute-only KUBECONFIG stays unchanged",
			kubeconfigEnv: new(strings.Join([]string{absPath, absPath}, sep)),
			wantEnv:       func(string) *string { return new(strings.Join([]string{absPath, absPath}, sep)) },
		},
		{
			name:          "separator-only KUBECONFIG stays unchanged",
			kubeconfigEnv: new(sep),
			wantEnv:       func(string) *string { return new(sep) },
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

func TestNewKubeconfigPathsSurviveWithinChdir(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Chdir(cwd)

	projectDir := filepath.Join(cwd, "project")
	require.NoError(t, os.Mkdir(projectDir, 0o755))
	wantFile := filepath.Join(projectDir, "kubeconfig.yaml")
	require.NoError(t, os.WriteFile(wantFile, []byte("apiVersion: v1\nkind: Config\n"), 0o600))

	relPath := filepath.Join("project", "kubeconfig.yaml")
	t.Setenv("KUBECONFIG", relPath)

	globalOpts := &config.GlobalOptions{Kubeconfig: relPath}
	globalOpts.SetLogger(zap.NewNop().Sugar())
	a := New(config.NewPrintEnvImpl(config.NewGlobalImpl(globalOpts), &config.PrintEnvOptions{}))

	err = a.within(projectDir, func() error {
		curDir, wdErr := os.Getwd()
		require.NoError(t, wdErr)
		assert.Equal(t, projectDir, curDir)

		assert.Equal(t, wantFile, a.Kubeconfig)
		_, statFlagErr := os.Stat(a.Kubeconfig)
		assert.NoError(t, statFlagErr)

		gotEnv := os.Getenv("KUBECONFIG")
		assert.Equal(t, wantFile, gotEnv)
		_, statEnvErr := os.Stat(gotEnv)
		assert.NoError(t, statEnvErr)
		return nil
	})
	require.NoError(t, err)
}

func TestJoinPathList(t *testing.T) {
	tests := []struct {
		name       string
		paths      []string
		sep        rune
		quoteOnSep bool
		want       string
	}{
		{
			name:       "unix join does not quote",
			paths:      []string{"/a:b/config", "", "/c/config"},
			sep:        ':',
			quoteOnSep: false,
			want:       "/a:b/config::/c/config",
		},
		{
			name:       "windows join quotes entries containing separator",
			paths:      []string{`C:\dir;1\config`, "", `C:\plain\config`},
			sep:        ';',
			quoteOnSep: true,
			want:       `"C:\dir;1\config";;C:\plain\config`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, joinPathList(tt.paths, tt.sep, tt.quoteOnSep))
		})
	}
}
