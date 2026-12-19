package app

import (
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
)

// absKubeconfig makes a relative kubeconfig path absolute against the working directory
// helmfile was started in. A single-file run changes the working directory to the
// helmfile's directory before it runs helm (see within), so a relative path would
// otherwise name a file in the wrong directory.
func absKubeconfig(path string) (string, error) {
	if path == "" || filepath.IsAbs(path) {
		return path, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path, fmt.Errorf("failed to resolve kubeconfig path %q: %w", path, err)
	}
	return abs, nil
}

// absKubeconfigEnv applies absKubeconfig to every entry of the KUBECONFIG list, so helm,
// hooks and kubedog read the files the user named. Empty entries are kept as they are.
func absKubeconfigEnv() error {
	list := os.Getenv("KUBECONFIG")
	if list == "" {
		return nil
	}
	paths := filepath.SplitList(list)
	changed := false
	for i, path := range paths {
		abs, err := absKubeconfig(path)
		if err != nil {
			return fmt.Errorf("failed to make KUBECONFIG paths absolute: %w", err)
		}
		if abs != path {
			paths[i] = abs
			changed = true
		}
	}
	if !changed {
		return nil
	}
	absList := joinPathList(paths, os.PathListSeparator, goruntime.GOOS == "windows")
	if err := os.Setenv("KUBECONFIG", absList); err != nil {
		return fmt.Errorf("failed to make KUBECONFIG paths absolute: %w", err)
	}
	return nil
}

// joinPathList joins path-list entries with sep. On Windows, filepath.SplitList strips
// quotes around entries containing ';', so re-quote them when rebuilding the list.
func joinPathList(paths []string, sep rune, quoteOnSep bool) string {
	if !quoteOnSep {
		return strings.Join(paths, string(sep))
	}
	quoted := make([]string, len(paths))
	for i, path := range paths {
		quoted[i] = quotePathListEntry(path, sep)
	}
	return strings.Join(quoted, string(sep))
}

func quotePathListEntry(path string, sep rune) string {
	if strings.ContainsRune(path, sep) {
		return `"` + path + `"`
	}
	return path
}
