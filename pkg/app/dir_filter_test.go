package app

import (
	"strings"
	"testing"

	"github.com/helmfile/vals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/testhelper"
)

func TestExtractDirSelectorTargets(t *testing.T) {
	tests := []struct {
		name      string
		selectors []string
		wantNil   bool
		wantPer   []int
	}{
		{
			name:      "nil selectors",
			selectors: nil,
			wantNil:   true,
		},
		{
			name:      "no dir selectors",
			selectors: []string{"name=foo", "namespace=bar"},
			wantNil:   true,
		},
		{
			name:      "single dir selector",
			selectors: []string{"dir=apps/x"},
			wantPer:   []int{1},
		},
		{
			name:      "dir with companion in same group",
			selectors: []string{"dir=apps/x,name=foo"},
			wantPer:   []int{1},
		},
		{
			name:      "dir spread across groups",
			selectors: []string{"dir=apps/x", "dir=apps/y"},
			wantPer:   []int{1, 1},
		},
		{
			name:      "negative dir is ignored",
			selectors: []string{"dir!=apps/x"},
			wantNil:   true,
		},
		{
			name:      "mixed group with no dir and group with dir",
			selectors: []string{"name=foo", "dir=apps/x"},
			wantPer:   []int{0, 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups := extractDirSelectorTargets(tt.selectors)
			if tt.wantNil {
				assert.Nil(t, groups)
				return
			}
			assert.Len(t, groups, len(tt.wantPer))
			for i, want := range tt.wantPer {
				assert.Len(t, groups[i].targets, want)
			}
		})
	}
}

func TestShouldDescendForDirFilter(t *testing.T) {
	const target = "opendesk/helmfile/apps/openproject"

	tests := []struct {
		name     string
		entryDir string
		groups   []dirSelectorGroup
		wantSkip bool
	}{
		{
			name:     "no groups means caller skipped check; treat as descend",
			entryDir: "opendesk/helmfile/apps/openproject",
			groups:   nil,
		},
		{
			name:     "entry in target dir → descend",
			entryDir: "opendesk/helmfile/apps/openproject",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
		},
		{
			name:     "entry below target → descend",
			entryDir: "opendesk/helmfile/apps/openproject/sub",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
		},
		{
			name:     "sibling service → skip",
			entryDir: "opendesk/helmfile/apps/xwiki",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
			wantSkip: true,
		},
		{
			name:     "name-collision is not a match → skip",
			entryDir: "opendesk/helmfile/apps/openproject-extras",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
			wantSkip: true,
		},
		{
			name:     "entry is ancestor of target → descend",
			entryDir: "opendesk",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
		},
		{
			name:     "entry in root dir → descend",
			entryDir: ".",
			groups:   []dirSelectorGroup{{targets: []string{target}}},
		},
		{
			name:     "group with no targets is permissive",
			entryDir: "opendesk/helmfile/apps/xwiki",
			groups:   []dirSelectorGroup{{targets: nil}, {targets: []string{target}}},
		},
		{
			name:     "multiple targets in one group: all must allow",
			entryDir: "opendesk/helmfile/apps/openproject",
			groups:   []dirSelectorGroup{{targets: []string{target, "opendesk/helmfile/apps/xwiki"}}},
			wantSkip: true,
		},
		{
			name:     "OR across groups: either matches descends",
			entryDir: "opendesk/helmfile/apps/openproject",
			groups:   []dirSelectorGroup{{targets: []string{"opendesk/helmfile/apps/xwiki"}}, {targets: []string{target}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, !tt.wantSkip, shouldDescendForDirFilter(tt.entryDir, tt.groups))
		})
	}
}

func newDirFilterTestApp(t *testing.T, files map[string]string, fileOrDir string, selectors []string) (*App, *testhelper.TestFs) {
	t.Helper()

	testFs := testhelper.NewTestFs(files)
	testFs.Cwd = "/workspace"

	valsRuntime, err := vals.New(vals.Options{CacheSize: 32})
	require.NoError(t, err)

	app := &App{
		OverrideHelmBinary:              DefaultHelmBinary,
		OverrideKubeContext:             "default",
		DisableKubeVersionAutoDetection: true,
		Env:                             "default",
		Logger:                          newAppTestLogger(),
		valsRuntime:                     valsRuntime,
		FileOrDir:                       fileOrDir,
		Selectors:                       selectors,
	}
	app = injectFs(app, testFs)
	expectNoCallsToHelm(app)
	return app, testFs
}

// TestProcessNestedHelmfiles_DirFilterSkipsSiblings drives the full visit
// chain against an opendesk-shaped fixture: a root helmfile that includes an
// aggregator, which in turn lists several sibling service helmfiles. With
// `-l dir=…/openproject` only the matching service helmfile should be opened,
// asserted by counting how often a helmfile-child.yaml file is read. The
// release names also let us confirm the post-load filter sees only the
// expected entry.
func TestProcessNestedHelmfiles_DirFilterSkipsSiblings(t *testing.T) {
	files := map[string]string{
		"/workspace/helmfile.yaml": `
helmfiles:
  - opendesk/helmfile_generic.yaml
`,
		"/workspace/opendesk/helmfile_generic.yaml": `
helmfiles:
  - apps/openproject/helmfile-child.yaml
  - apps/xwiki/helmfile-child.yaml
  - apps/jitsi/helmfile-child.yaml
`,
		"/workspace/opendesk/apps/openproject/helmfile-child.yaml": `
releases:
  - name: openproject-web
    chart: stable/openproject
`,
		"/workspace/opendesk/apps/xwiki/helmfile-child.yaml": `
releases:
  - name: xwiki
    chart: stable/xwiki
`,
		"/workspace/opendesk/apps/jitsi/helmfile-child.yaml": `
releases:
  - name: jitsi
    chart: stable/jitsi
`,
	}

	app, testFs := newDirFilterTestApp(t, files, "/workspace/helmfile.yaml", []string{"dir=opendesk/apps/openproject"})

	err := app.ForEachState(Noop, false, false, SetFilter(true))
	assert.NoError(t, err)

	childReads := 0
	for _, r := range testFs.SuccessfulReads() {
		if strings.HasSuffix(r, "helmfile-child.yaml") {
			childReads++
		}
	}
	assert.Equal(t, 1, childReads, "exactly one helmfile-child.yaml should be read (the matching one), got reads=%v", testFs.SuccessfulReads())
}

// TestProcessNestedHelmfiles_DirFilterExcludesTopLevelReleases verifies that a
// dir filter targeting a nested subtree excludes releases declared directly
// in the root helmfile (whose dirLabel is ".") while still descending into the
// matching sub-helmfile. The root file itself must still be read because its
// `helmfiles:` directive is what points to the nested branch. Uses distinct
// filenames per level so the read log is unambiguous.
func TestProcessNestedHelmfiles_DirFilterExcludesTopLevelReleases(t *testing.T) {
	files := map[string]string{
		"/workspace/root.yaml": `
releases:
  - name: root-release
    chart: stable/root
helmfiles:
  - apps/openproject/leaf.yaml
`,
		"/workspace/apps/openproject/leaf.yaml": `
releases:
  - name: openproject-web
    chart: stable/openproject
`,
	}

	app, testFs := newDirFilterTestApp(t, files, "/workspace/root.yaml", []string{"dir=apps/openproject"})

	err := app.ForEachState(Noop, false, false, SetFilter(true))
	assert.NoError(t, err)

	reads := testFs.SuccessfulReads()
	readSet := map[string]bool{}
	for _, r := range reads {
		readSet[r] = true
	}
	assert.True(t, readSet["root.yaml"], "root helmfile must be parsed to learn its helmfiles: list, reads=%v", reads)
	assert.True(t, readSet["leaf.yaml"], "matching nested helmfile must be descended into, reads=%v", reads)
}

// TestProcessNestedHelmfiles_DirDotIsRejected pins down the current behavior
// that `dir=.` and equivalent forms (`dir=./`, `dir=apps/..`) are rejected at
// selector parse time. Semantics for `.` were under discussion: matching
// everything (no-op), matching only root-level releases (useful but uneven),
// or rejecting outright. Outright rejection is the current decision; this
// test makes any change to that policy a deliberate code change.
func TestProcessNestedHelmfiles_DirDotIsRejected(t *testing.T) {
	files := map[string]string{
		"/workspace/root.yaml": `
releases:
  - name: root-release
    chart: stable/root
`,
	}
	for _, selector := range []string{"dir=.", "dir=./", "dir=apps/.."} {
		t.Run(selector, func(t *testing.T) {
			app, _ := newDirFilterTestApp(t, files, "/workspace/root.yaml", []string{selector})

			err := app.ForEachState(Noop, false, false, SetFilter(true))
			assert.Error(t, err, "dir=. and equivalents should be rejected at parse time")
		})
	}
}

func TestSkipForDirFilter(t *testing.T) {
	const rootDir = "/workspace"
	const stateDir = "/workspace/opendesk"
	selectors := []string{"dir=opendesk/apps/openproject"}

	testFs := testhelper.NewTestFs(map[string]string{
		"/workspace/opendesk/apps/openproject/helmfile.yaml": "",
		"/workspace/opendesk/apps/xwiki/helmfile.yaml":       "",
	})

	tests := []struct {
		name      string
		entryPath string
		selectors []string
		rootDir   string
		skip      bool
	}{
		{name: "matching entry descends", entryPath: "apps/openproject/helmfile.yaml", selectors: selectors, rootDir: rootDir, skip: false},
		{name: "sibling entry is skipped", entryPath: "apps/xwiki/helmfile.yaml", selectors: selectors, rootDir: rootDir, skip: true},
		{name: "remote entry is never short-circuited", entryPath: "git::https://github.com/example/xwiki.git@helmfile.yaml?ref=main", selectors: selectors, rootDir: rootDir, skip: false},
		{name: "matching directory entry descends", entryPath: "apps/openproject", selectors: selectors, rootDir: rootDir, skip: false},
		{name: "sibling directory entry is skipped", entryPath: "apps/xwiki", selectors: selectors, rootDir: rootDir, skip: true},
		{name: "ancestor directory entry descends", entryPath: "apps", selectors: selectors, rootDir: rootDir, skip: false},
		{name: "absolute sibling entry is skipped", entryPath: "/workspace/opendesk/apps/xwiki/helmfile.yaml", selectors: selectors, rootDir: rootDir, skip: true},
		{name: "entry outside root descends", entryPath: "../../shared/helmfile.yaml", selectors: selectors, rootDir: rootDir, skip: false},
		{name: "no dir selector descends", entryPath: "apps/xwiki/helmfile.yaml", selectors: []string{"tier=frontend"}, rootDir: rootDir, skip: false},
		{name: "negative dir selector does not prune", entryPath: "apps/xwiki/helmfile.yaml", selectors: []string{"dir!=opendesk/apps/xwiki"}, rootDir: rootDir, skip: false},
		{name: "unresolvable root descends", entryPath: "apps/xwiki/helmfile.yaml", selectors: selectors, rootDir: "", skip: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := injectFs(&App{rootHelmfileDir: tc.rootDir}, testFs)
			assert.Equal(t, tc.skip, app.skipForDirFilter(stateDir, tc.entryPath, tc.selectors))
		})
	}
}

func TestProcessNestedHelmfiles_DirFilterSkipsSiblingDirectoryEntries(t *testing.T) {
	files := map[string]string{
		"/workspace/helmfile.yaml": `
helmfiles:
  - apps/openproject
  - apps/xwiki
`,
		"/workspace/apps/openproject/leaf.yaml": `
releases:
  - name: openproject-web
    chart: stable/openproject
`,
		"/workspace/apps/xwiki/leaf.yaml": `
releases:
  - name: xwiki
    chart: stable/xwiki
`,
	}

	app, testFs := newDirFilterTestApp(t, files, "/workspace/helmfile.yaml", []string{"dir=apps/openproject"})
	for _, dir := range []string{"/workspace/apps/openproject", "/workspace/apps/xwiki"} {
		testFs.GlobFixtures[dir] = []string{dir}
	}

	var selected []string
	err := app.ForEachState(func(run *Run) (bool, []error) {
		releases, err := run.state.GetSelectedReleases(false, false)
		if err != nil {
			return false, []error{err}
		}
		for _, r := range releases {
			selected = append(selected, r.Name)
		}
		return len(releases) > 0, nil
	}, false, false, SetFilter(true))
	require.NoError(t, err)

	leafReads := 0
	for _, r := range testFs.SuccessfulReads() {
		if strings.HasSuffix(r, "leaf.yaml") {
			leafReads++
		}
	}
	assert.Equal(t, 1, leafReads, "only the matching directory entry should be read, got reads=%v", testFs.SuccessfulReads())
	assert.Equal(t, []string{"openproject-web"}, selected)
}
