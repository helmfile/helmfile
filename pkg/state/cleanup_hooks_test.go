package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/helmfile/helmfile/pkg/environment"
	"github.com/helmfile/helmfile/pkg/event"
	"github.com/helmfile/helmfile/pkg/exectest"
	"github.com/helmfile/helmfile/pkg/filesystem"
)

// TestCleanupHooksRunAfterDestroyTestAndStatus verifies that the commands which run the
// prepare hooks of a release run its cleanup hooks too, also when the helm command
// failed for the release.
func TestCleanupHooksRunAfterDestroyTestAndStatus(t *testing.T) {
	commands := map[string]func(*HelmState) []error{
		"delete": func(st *HelmState) []error {
			return st.DeleteReleases(&AffectedReleases{}, &exectest.Helm{}, 1, false, "", false, 0)
		},
		"test": func(st *HelmState) []error {
			return st.TestReleases(&exectest.Helm{}, false, 1, 1)
		},
		"status": func(st *HelmState) []error {
			return st.ReleaseStatuses(&exectest.Helm{}, 1)
		},
	}

	// A release name containing "error" makes the exectest helm fail the command.
	releases := []struct {
		name    string
		wantErr bool
	}{
		{name: "example"},
		{name: "error", wantErr: true},
	}

	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			for _, rel := range releases {
				t.Run(rel.name, func(t *testing.T) {
					core, logs := observer.New(zap.InfoLevel)
					st := &HelmState{
						Env: environment.Environment{Name: "default"},
						Releases: []ReleaseSpec{{
							Name: rel.name,
							Hooks: []event.Hook{{
								Events:   []string{"cleanup"},
								Command:  "echo",
								Args:     []string{"{{ .HelmfileCommand }}"},
								ShowLogs: true,
							}},
						}},
						logger:         zap.New(core).Sugar(),
						fs:             filesystem.DefaultFileSystem(),
						RenderedValues: map[string]any{},
					}

					errs := run(st)
					if rel.wantErr {
						require.NotEmpty(t, errs)
					} else {
						require.Empty(t, errs)
					}

					hookLogs := logs.FilterMessageSnippet("hook[cleanup] logs | " + name)
					assert.Equal(t, 1, hookLogs.Len())
				})
			}
		})
	}
}
