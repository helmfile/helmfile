package helmexec

import (
	"os"
	"os/exec"
	"reflect"
	"sync"
	"testing"

	actionv3 "helm.sh/helm/v3/pkg/action"
	cliv3 "helm.sh/helm/v3/pkg/cli"
	actionv4 "helm.sh/helm/v4/pkg/action"
	cliv4 "helm.sh/helm/v4/pkg/cli"
)

// isHelm4Enabled detects the installed Helm version for tests
func isHelm4Enabled() bool {
	// First try to detect actual Helm version
	helmBinary := os.Getenv("HELM_BIN")
	if helmBinary == "" {
		helmBinary = "helm"
	}

	cmd := exec.Command(helmBinary, "version", "--template={{.Version}}")
	output, err := cmd.CombinedOutput()
	if err == nil {
		version := string(output)
		// Simple check: if it starts with "v4." it's Helm 4
		if len(version) > 2 && version[0] == 'v' && version[1] == '4' {
			return true
		}
		if len(version) > 2 && version[0] == 'v' && version[1] == '3' {
			return false
		}
	}

	// Fallback to environment variable
	return os.Getenv("HELMFILE_HELM4") == "1"
}

// resetSupportedDependencyFlags drops the filter's cache of supported flags so that
// the next call rebuilds it, which lets a test select the Helm version through the
// HELMFILE_HELM4 environment variable first.
func resetSupportedDependencyFlags() {
	supportedDependencyFlagsOnce = sync.Once{}
	supportedDependencyFlags = nil
}

// TestFilterDependencyFlags_AllGlobalFlags verifies that all global flags
// from cli.EnvSettings are preserved by the filter
func TestFilterDependencyFlags_AllGlobalFlags(t *testing.T) {
	resetSupportedDependencyFlags()

	// Get all expected global flag names using reflection on the appropriate Helm version
	var envType reflect.Type
	if isHelm4Enabled() {
		envSettings := cliv4.New()
		envType = reflect.TypeOf(*envSettings)
	} else {
		envSettings := cliv3.New()
		envType = reflect.TypeOf(*envSettings)
	}

	var expectedFlags []string
	for field := range envType.Fields() {
		if field.IsExported() {
			flagName := "--" + toKebabCase(field.Name)
			expectedFlags = append(expectedFlags, flagName)
		}
	}

	// Add short form
	expectedFlags = append(expectedFlags, "-n")

	// Get the actual supported flags from getSupportedDependencyFlags which should match our Helm version
	actualSupportedFlags := getSupportedDependencyFlags()

	// Test that each global flag is preserved
	for _, flag := range expectedFlags {
		// Only test flags that are actually supported by the current Helm version
		// (Some flags exist in one version but not the other)
		if !actualSupportedFlags[flag] {
			t.Logf("Skipping flag %s - not supported in current Helm version", flag)
			continue
		}

		input := []string{flag}
		output := filterDependencyUnsupportedFlags(input)

		if len(output) != 1 || output[0] != flag {
			t.Errorf("global flag %s was not preserved: input=%v output=%v", flag, input, output)
		}
	}
}

// TestFilterDependencyFlags_AllDependencyFlags verifies that all dependency-specific flags
// from action.Dependency are preserved by the filter
func TestFilterDependencyFlags_AllDependencyFlags(t *testing.T) {
	resetSupportedDependencyFlags()

	// Get all expected dependency flag names using reflection on the appropriate Helm version
	var depType reflect.Type
	if isHelm4Enabled() {
		dep := actionv4.NewDependency()
		depType = reflect.TypeOf(*dep)
	} else {
		dep := actionv3.NewDependency()
		depType = reflect.TypeOf(*dep)
	}

	var expectedFlags []string
	for field := range depType.Fields() {
		if field.IsExported() {
			flagName := "--" + toKebabCase(field.Name)
			expectedFlags = append(expectedFlags, flagName)
		}
	}

	// Get the actual supported flags from getSupportedDependencyFlags which should match our Helm version
	actualSupportedFlags := getSupportedDependencyFlags()

	// Test that each dependency flag is preserved
	for _, flag := range expectedFlags {
		// Only test flags that are actually supported by the current Helm version
		if !actualSupportedFlags[flag] {
			t.Logf("Skipping flag %s - not supported in current Helm version", flag)
			continue
		}

		input := []string{flag}
		output := filterDependencyUnsupportedFlags(input)

		if len(output) != 1 || output[0] != flag {
			t.Errorf("dependency flag %s was not preserved: input=%v output=%v", flag, input, output)
		}
	}
}

// TestFilterDependencyFlags_FlagWithEqualsValue tests flags with = syntax
// The filter matches flag names only: it strips "=value" before matching, and a value
// given as a separate word follows its flag (see TestFilterDependencyFlags_SpaceSeparatedValues).
// "--namespace" is not registered (only "-n" is), so both "--namespace=default" and
// "--namespace default" are dropped.
func TestFilterDependencyFlags_FlagWithEqualsValue(t *testing.T) {
	testCases := []struct {
		name     string
		input    []string
		expected []string
		note     string
	}{
		{
			name:     "dry-run with value should be filtered",
			input:    []string{"--dry-run=server"},
			expected: []string{},
		},
		{
			name:     "namespace is filtered because only -n is registered (known limitation)",
			input:    []string{"--namespace=default"},
			expected: []string{}, // EnvSettings.namespace is unexported, so --namespace is never derived
			note:     "Workaround: use -n=default",
		},
		{
			name:     "debug flag should be preserved",
			input:    []string{"--debug"},
			expected: []string{"--debug"},
		},
		{
			name:     "keyring with value should be preserved",
			input:    []string{"--keyring=/path/to/keyring"},
			expected: []string{"--keyring=/path/to/keyring"},
		},
		{
			name:     "wait flag should be filtered",
			input:    []string{"--wait"},
			expected: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output := filterDependencyUnsupportedFlags(tc.input)
			if !reflect.DeepEqual(output, tc.expected) {
				if tc.note != "" {
					t.Logf("Note: %s", tc.note)
				}
				t.Errorf("filterDependencyUnsupportedFlags(%v) = %v, want %v",
					tc.input, output, tc.expected)
			}
		})
	}
}

// TestFilterDependencyFlags_SpaceSeparatedValues verifies that a value passed as its own
// element follows its flag, as argparser.CollectArgs emits "--flag value" as two elements:
// the value is kept with a supported flag and dropped with an unsupported one.
func TestFilterDependencyFlags_SpaceSeparatedValues(t *testing.T) {
	testCases := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "value of a supported flag is kept",
			input:    []string{"--repository-config", "/path/to/repositories.yaml"},
			expected: []string{"--repository-config", "/path/to/repositories.yaml"},
		},
		{
			name:     "value of a supported short flag is kept",
			input:    []string{"-n", "default"},
			expected: []string{"-n", "default"},
		},
		{
			name:     "value of an unsupported flag is dropped with it",
			input:    []string{"--timeout", "10m", "--debug"},
			expected: []string{"--debug"},
		},
		{
			name:     "value of an unregistered flag is dropped with it",
			input:    []string{"--namespace", "default", "-n", "default"},
			expected: []string{"-n", "default"},
		},
		{
			name: "supported flag does not swallow the next flag",
			input: []string{
				"--burst-limit", "200",
				"--timeout", "10m",
				"--keyring", "/path/to/keyring",
				"--wait",
			},
			expected: []string{"--burst-limit", "200", "--keyring", "/path/to/keyring"},
		},
		{
			name:     "flag with an inline value does not take the next element as its value",
			input:    []string{"--keyring=/path/to/keyring", "orphan", "--debug"},
			expected: []string{"--keyring=/path/to/keyring", "--debug"},
		},
		{
			name:     "value without a flag before it is dropped",
			input:    []string{"orphan", "--debug"},
			expected: []string{"--debug"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output := filterDependencyUnsupportedFlags(tc.input)
			if !reflect.DeepEqual(output, tc.expected) {
				t.Errorf("filterDependencyUnsupportedFlags(%v) = %v, want %v", tc.input, output, tc.expected)
			}
		})
	}
}

// TestFilterDependencyFlags_MixedFlags tests a mix of supported and unsupported flags
// Note: "--namespace=default" is filtered because only "-n" is registered for the namespace
func TestFilterDependencyFlags_MixedFlags(t *testing.T) {
	input := []string{
		"--debug",             // global: keep
		"--dry-run=server",    // template: filter
		"--verify",            // dependency: keep
		"--wait",              // template: filter
		"--namespace=default", // global: filter, only "-n" is registered for the namespace
		"--kube-context=prod", // global: keep
		"--atomic",            // template: filter
		"--keyring=/path",     // dependency: keep
	}

	expected := []string{
		"--debug",
		"--verify",
		"--kube-context=prod",
		"--keyring=/path",
	}

	output := filterDependencyUnsupportedFlags(input)

	if !reflect.DeepEqual(output, expected) {
		t.Errorf("filterDependencyUnsupportedFlags() =\n%v\nwant:\n%v", output, expected)
		t.Logf("Note: --namespace=default not preserved because only \"-n\" is registered for the namespace")
	}
}

// TestFilterDependencyFlags_EmptyInput tests empty input
func TestFilterDependencyFlags_EmptyInput(t *testing.T) {
	input := []string{}
	output := filterDependencyUnsupportedFlags(input)

	if len(output) != 0 {
		t.Errorf("expected empty output for empty input, got %v", output)
	}
}

// TestFilterDependencyFlags_TemplateSpecificFlags tests that template-specific flags are filtered
func TestFilterDependencyFlags_TemplateSpecificFlags(t *testing.T) {
	templateFlags := []string{
		"--dry-run",
		"--dry-run=client",
		"--dry-run=server",
		"--wait",
		"--atomic",
		"--timeout=5m",
		"--create-namespace",
		"--dependency-update",
		"--force",
		"--cleanup-on-fail",
		"--no-hooks",
	}

	for _, flag := range templateFlags {
		output := filterDependencyUnsupportedFlags([]string{flag})
		if len(output) != 0 {
			t.Errorf("template-specific flag %s should be filtered out, but got %v", flag, output)
		}
	}
}

// TestToKebabCase tests the toKebabCase conversion function, in particular the
// handling of acronyms and of the initialisms listed in kebabInitialisms.
func TestToKebabCase(t *testing.T) {
	testCases := []struct {
		input    string
		expected string
	}{
		// Plain words
		{"", ""},
		{"A", "a"},
		{"Debug", "debug"},
		{"SkipRefresh", "skip-refresh"},
		{"KubeContext", "kube-context"},
		{"kubeContext", "kube-context"},
		{"BurstLimit", "burst-limit"},
		{"RepositoryConfig", "repository-config"},
		// An acronym is one word, wherever it is
		{"QPS", "qps"},
		{"UserID", "user-id"},
		{"XMLParser", "xml-parser"},
		{"HTTPServer", "http-server"},
		{"HTTP2Client", "http2-client"}, // digits never start a new word
		{"PlainHTTP", "plain-http"},
		{"KubeInsecureSkipTLSVerify", "kube-insecure-skip-tls-verify"},
		// An initialism is a word of its own even when a lower-case letter follows.
		// InsecureSkipTLSverify is Helm 3's spelling of the field, Helm 4 spells it
		// InsecureSkipTLSVerify; both must map to the --insecure-skip-tls-verify flag.
		{"KubeTLSServerName", "kube-tls-server-name"},
		{"InsecureSkipTLSverify", "insecure-skip-tls-verify"},
		{"InsecureSkipTLSVerify", "insecure-skip-tls-verify"},
	}

	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			output := toKebabCase(tc.input)
			if output != tc.expected {
				t.Errorf("toKebabCase(%s) = %s, want %s", tc.input, output, tc.expected)
			}
		})
	}
}

// TestGetSupportedDependencyFlags_Consistency tests that the supported flags map
// is consistent across multiple calls (caching works)
func TestGetSupportedDependencyFlags_Consistency(t *testing.T) {
	// Call multiple times
	flags1 := getSupportedDependencyFlags()
	flags2 := getSupportedDependencyFlags()

	// Verify they have the same keys
	if len(flags1) != len(flags2) {
		t.Errorf("inconsistent number of flags: first call=%d, second call=%d",
			len(flags1), len(flags2))
	}

	for key := range flags1 {
		if !flags2[key] {
			t.Errorf("flag %s present in first call but not in second", key)
		}
	}
}

// TestGetSupportedDependencyFlags_ContainsExpectedFlags tests that the supported flags
// contain known important flags (based on actual reflection output)
func TestGetSupportedDependencyFlags_ContainsExpectedFlags(t *testing.T) {
	supportedFlags := getSupportedDependencyFlags()

	// Flags that should definitely be present based on reflection
	expectedFlags := []string{
		"--debug",
		"--verify",
		"--keyring",
		"--skip-refresh",
		"-n", // Short form is added explicitly
		"--kube-context",
		"--burst-limit",
		"--insecure-skip-tls-verify",
		"--plain-http",
		"--qps",
	}

	for _, flag := range expectedFlags {
		if !supportedFlags[flag] {
			t.Errorf("expected flag %s not found in supported flags map", flag)
		}
	}

	// Not every helm flag is derived: "--namespace" is not, because EnvSettings.namespace
	// is unexported (only "-n" is registered), and KubeConfig yields "--kube-config"
	// rather than helm's "--kubeconfig".
	t.Logf("Total flags discovered via reflection: %d", len(supportedFlags))
}

// TestGetSupportedDependencyFlags_AcronymFlags verifies that dependency flags whose
// field names contain an acronym are found for both Helm 3 and Helm 4, so that e.g.
// --plain-http is passed to helm dependency build instead of being dropped.
func TestGetSupportedDependencyFlags_AcronymFlags(t *testing.T) {
	for _, helm4 := range []string{"", "1"} {
		t.Run("HELMFILE_HELM4="+helm4, func(t *testing.T) {
			t.Setenv("HELMFILE_HELM4", helm4)
			supportedFlags := getSupportedDependencyFlags()
			for _, flag := range []string{"--insecure-skip-tls-verify", "--plain-http", "--qps"} {
				if !supportedFlags[flag] {
					t.Errorf("expected flag %s not found in supported flags map", flag)
				}
			}
		})
	}
}

// TestFilterDependencyFlags_AcronymFlags verifies end to end that the flags whose
// names contain an acronym survive the dependency flag filter for both Helm
// versions, while template-specific flags are still dropped.
func TestFilterDependencyFlags_AcronymFlags(t *testing.T) {
	input := []string{
		"--plain-http",               // dependency: keep
		"--insecure-skip-tls-verify", // dependency: keep
		"--qps",                      // global: keep
		"--kube-tls-server-name=x",   // global: keep
		"--wait",                     // template: filter
	}
	expected := []string{
		"--plain-http",
		"--insecure-skip-tls-verify",
		"--qps",
		"--kube-tls-server-name=x",
	}

	for _, helm4 := range []string{"", "1"} {
		t.Run("HELMFILE_HELM4="+helm4, func(t *testing.T) {
			t.Setenv("HELMFILE_HELM4", helm4)
			// Rebuild the filter's cache for the Helm version selected above, and drop
			// it again afterwards so that later tests use their own Helm version.
			resetSupportedDependencyFlags()
			t.Cleanup(resetSupportedDependencyFlags)

			output := filterDependencyUnsupportedFlags(input)
			if !reflect.DeepEqual(output, expected) {
				t.Errorf("filterDependencyUnsupportedFlags(%v) =\n%v\nwant:\n%v", input, output, expected)
			}
		})
	}
}
