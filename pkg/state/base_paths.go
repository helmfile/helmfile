package state

import (
	"path/filepath"
	"strings"

	"github.com/helmfile/helmfile/pkg/remote"
)

// rebaseBasePaths makes the relative paths a base helmfile declares resolve
// from the base's own directory.
//
// Every base is loaded with the including helmfile's directory as its base
// path, and is merged into one state with it. A relative path that exists
// under the base's directory is therefore rewritten to point there, relative
// to the including helmfile's directory. Any other path is left as written:
// it resolves from the including helmfile's directory as before, and a path
// found there gets a deprecation warning.
//
// It does nothing for a base in the including helmfile's directory.
func (st *HelmState) rebaseBasePaths(baseFileDir string) {
	if filepath.Clean(baseFileDir) == filepath.Clean(st.basePath) {
		return
	}
	r := basePathRebaser{st: st, baseFileDir: baseFileDir}

	st.DefaultValues = r.anyPaths(st.DefaultValues)
	for name, env := range st.Environments {
		env.Values = r.anyPaths(env.Values)
		env.Secrets = r.stringPaths(env.Secrets)
		st.Environments[name] = env
	}
	for i := range st.Releases {
		r.release(&st.Releases[i])
	}
	for name, tmpl := range st.Templates {
		r.release(&tmpl.ReleaseSpec)
		st.Templates[name] = tmpl
	}
	for i := range st.Helmfiles {
		st.Helmfiles[i].Path = r.path(st.Helmfiles[i].Path)
	}
}

type basePathRebaser struct {
	st          *HelmState
	baseFileDir string
}

func (r basePathRebaser) release(release *ReleaseSpec) {
	release.Chart = r.chart(release.Chart)
	for i := range release.Dependencies {
		release.Dependencies[i].Chart = r.chart(release.Dependencies[i].Chart)
	}
	// A values path prefix is joined in front of these paths when they are
	// read, so they cannot be rewritten on their own.
	if release.ValuesPathPrefix == "" {
		release.Values = r.anyPaths(release.Values)
		release.Secrets = r.anyPaths(release.Secrets)
	}
	release.JSONPatches = r.anyPaths(release.JSONPatches)
	release.StrategicMergePatches = r.anyPaths(release.StrategicMergePatches)
	release.Transformers = r.anyPaths(release.Transformers)
	for i := range release.SetValues {
		release.SetValues[i].File = r.path(release.SetValues[i].File)
	}
	for i := range release.SetStringValues {
		release.SetStringValues[i].File = r.path(release.SetStringValues[i].File)
	}
}

// anyPaths rewrites the string entries of a list that mixes file paths with
// inline values.
func (r basePathRebaser) anyPaths(entries []any) []any {
	for i, entry := range entries {
		if path, ok := entry.(string); ok {
			entries[i] = r.path(path)
		}
	}
	return entries
}

func (r basePathRebaser) stringPaths(paths []string) []string {
	for i := range paths {
		paths[i] = r.path(paths[i])
	}
	return paths
}

// chart rewrites a local chart path; a repository or remote chart is kept.
func (r basePathRebaser) chart(chart string) string {
	if chart == "" || !isLocalChart(chart) {
		return chart
	}
	rebased := r.path(chart)
	if rebased == chart || filepath.IsAbs(rebased) || strings.HasPrefix(rebased, "..") {
		return rebased
	}
	// Keep the leading ./ so that the chart still reads as a local path.
	return "." + string(filepath.Separator) + rebased
}

// path returns the path to use for a relative path written in the base.
func (r basePathRebaser) path(path string) string {
	if path == "" || filepath.IsAbs(path) || remote.IsRemote(path) ||
		strings.HasPrefix(path, "ref+") || strings.HasPrefix(path, "secretref+") {
		return path
	}
	inBase := filepath.Join(r.baseFileDir, path)
	inIncluding := filepath.Join(r.st.basePath, path)
	if r.exists(inBase) {
		// This path used to resolve from the including helmfile's directory,
		// so say so when it exists there too: the base's file wins now.
		if r.exists(inIncluding) {
			r.st.logger.Warnf("WARNING: %s: %q exists both next to this base and in %q, the directory of the helmfile that includes this base. "+
				"It now resolves from the base's own directory %q.",
				r.st.FilePath, path, r.st.basePath, r.baseFileDir)
		}
		return r.fromIncludingDir(inBase)
	}
	if r.exists(inIncluding) {
		r.st.logger.Warnf("WARNING: %s: %q is resolved from %q, the directory of the helmfile that includes this base. "+
			"Relative paths in a base resolve from the base's own directory; write this one relative to %q. "+
			"Resolving it from the including helmfile is deprecated.",
			r.st.FilePath, path, r.st.basePath, r.baseFileDir)
	}
	return path
}

func (r basePathRebaser) exists(path string) bool {
	if strings.ContainsAny(path, "*?[") {
		matches, err := r.st.fs.Glob(path)
		return err == nil && len(matches) > 0
	}
	return r.st.fs.FileExistsAt(path) || r.st.fs.DirectoryExistsAt(path)
}

// fromIncludingDir expresses a path under the base's directory so that it
// resolves from the including helmfile's directory.
func (r basePathRebaser) fromIncludingDir(path string) string {
	if filepath.IsAbs(r.baseFileDir) != filepath.IsAbs(r.st.basePath) {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return path
	}
	rel, err := filepath.Rel(r.st.basePath, path)
	if err != nil {
		return path
	}
	return rel
}
