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
	r := basePathRebaser{st: st, baseFileDir: baseFileDir, warned: map[string]bool{}}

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
	// warned lists the paths already reported as resolved from the including
	// helmfile's directory, so that a path repeated in several fields is
	// reported once. The methods below take the rebaser by value; the map is
	// created once, with the rebaser, and shared by every copy. A base split
	// into several "---" documents is parsed one document at a time, each
	// with its own rebaser, so a path is reported once per document.
	warned map[string]bool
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
	for _, sets := range [][]SetValue{release.SetValues, release.SetStringValues} {
		for i := range sets {
			sets[i].File = r.path(sets[i].File)
		}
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
	// filepath.Rel cleans the result, so a parent directory is exactly ".."
	// or starts with ".." and a separator; a sibling named "..foo" is not.
	if rebased == chart || filepath.IsAbs(rebased) || rebased == ".." ||
		strings.HasPrefix(rebased, ".."+string(filepath.Separator)) {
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
		// A path to the including directory itself, like ".", always exists
		// there, and a path that reaches the same place from both directories,
		// like "../lib" from a base in a sibling directory, names one file:
		// neither is a second copy of the base's file. Any other path used to
		// resolve from the including helmfile's directory, so say so when it
		// exists there too: the base's file wins now.
		if inIncluding != filepath.Clean(r.st.basePath) && !r.samePath(inBase, inIncluding) && r.exists(inIncluding) {
			r.st.logger.Warnf("WARNING: %s: %q exists both next to this base and in %q, "+
				"the directory of the helmfile that includes this base. "+
				"It now resolves from the base's own directory %q.",
				r.st.FilePath, path, r.st.basePath, r.baseFileDir)
		}
		return r.fromIncludingDir(inBase)
	}
	// Report a path once, however many fields repeat it.
	if r.exists(inIncluding) && !r.warned[path] {
		r.warned[path] = true
		r.st.logger.Warnf("WARNING: %s: %q is resolved from %q, the directory of the helmfile that includes this base. "+
			"Relative paths in a base resolve from the base's own directory; write this one relative to %q. "+
			"Resolving it from the including helmfile is deprecated.",
			r.st.FilePath, path, r.st.basePath, r.baseFileDir)
	}
	return path
}

// samePath reports whether two paths name the same place, a relative one
// resolved from the working directory.
func (r basePathRebaser) samePath(a, b string) bool {
	if a == b {
		return true
	}
	absA, errA := r.st.fs.Abs(a)
	absB, errB := r.st.fs.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

func (r basePathRebaser) exists(path string) bool {
	if strings.ContainsAny(path, "*?[") {
		// A bad pattern is left as written and reported later by ExpandPaths.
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
