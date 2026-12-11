package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// absKubeconfig makes a relative kubeconfig path absolute against the working directory
// helmfile was started in. A single-file run changes the working directory to the
// helmfile's directory before it runs helm (see within), so a relative path would
// otherwise name a file in the wrong directory.
func absKubeconfig(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

// absKubeconfigEnv applies absKubeconfig to every entry of the KUBECONFIG list, so helm,
// hooks and kubedog read the files the user named. Empty entries are kept as they are.
func absKubeconfigEnv() error {
	list := os.Getenv("KUBECONFIG")
	if list == "" {
		return nil
	}
	paths := filepath.SplitList(list)
	for i, path := range paths {
		paths[i] = absKubeconfig(path)
	}
	absList := strings.Join(paths, string(os.PathListSeparator))
	if absList == list {
		return nil
	}
	if err := os.Setenv("KUBECONFIG", absList); err != nil {
		return fmt.Errorf("failed to make KUBECONFIG paths absolute: %w", err)
	}
	return nil
}
