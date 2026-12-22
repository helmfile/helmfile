package argparser

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestIsNewFlag tests the isNewFlag function
func TestIsNewFlag(t *testing.T) {
	tests := []struct {
		arg      string
		expected bool
	}{
		{
			arg:      "-f",
			expected: true,
		},
		{
			arg:      "--file",
			expected: true,
		},
		{
			arg:      "file",
			expected: false,
		},
	}

	for _, test := range tests {
		received := isNewFlag(test.arg)
		require.Equalf(t, test.expected, received, "isNewFlag expected %t, received %t", test.expected, received)
	}
}

// TestRemoveEmptyArgs tests the removeEmptyArgs function
func TestRemoveEmptyArgs(t *testing.T) {
	args := []string{"", "--set", "", "app1.bootstrap=true", "", "--set", "", "app2.bootstrap=true", "", "--timeout", "", "3600", "", "--force", "", ""}
	expectArgs := []string{"--set", "app1.bootstrap=true", "--set", "app2.bootstrap=true", "--timeout", "3600", "--force"}

	receivedArgs := removeEmptyArgs(args)
	require.Equalf(t, expectArgs, receivedArgs, "removeEmptyArgs expected %s, received %s", expectArgs, receivedArgs)
}

// TestSetArg tests the SetArg function
func TestSetArg(t *testing.T) {
	ap := newArgMap()

	tests := []struct {
		// check if changes have been made to the map
		change    bool
		flag      string
		arg       string
		hasEquals bool
	}{
		{
			flag:      "--set",
			arg:       "app1.bootstrap=true",
			hasEquals: true,
			change:    true,
		},
		{
			flag:      "--set",
			arg:       "app2.bootstrap=true",
			hasEquals: true,
			change:    true,
		},
		{
			flag:      "--timeout",
			arg:       "3600",
			hasEquals: true,
			change:    true,
		},
		{
			flag:   "--force",
			arg:    "",
			change: true,
		},
		{
			flag:   "",
			arg:    "",
			change: false,
		},
	}

	for _, test := range tests {
		ap.SetArg(test.flag, test.arg, test.hasEquals)
		if test.change {
			require.Containsf(t, ap.flags, test.flag, "expected flag %s to be set", test.flag)
			require.Containsf(t, ap.m, test.flag, "expected m %s to be set", test.flag)
			kv := &keyVal{key: test.flag, val: test.arg, hasEquals: test.hasEquals}
			require.Containsf(t, ap.m[test.flag], kv, "expected %v in m[%s]", kv, test.flag)
		} else {
			require.NotContainsf(t, ap.flags, test.flag, "expected flag %s to be not set", test.flag)
			require.NotContainsf(t, ap.m, test.flag, "expected m %s to be not set", test.flag)
		}
	}
}

// TestAnalyzeArgs tests the analyzeArgs function
func TestAnalyzeArgs(t *testing.T) {
	ap := newArgMap()

	tests := []struct {
		arg       string
		flag      string
		val       string
		hasEquals bool
	}{
		{
			arg:  "--set app1.bootstrap=true",
			flag: "--set",
			val:  "app1.bootstrap=true",
		},
		{
			arg:       "--set=app2.bootstrap=true",
			flag:      "--set",
			val:       "app2.bootstrap=true",
			hasEquals: true,
		},
		{
			arg:       "--set=",
			flag:      "--set",
			val:       "",
			hasEquals: true,
		},
		{
			arg:  "-f",
			flag: "-f",
			val:  "",
		},
	}

	for _, test := range tests {
		analyzeArgs(ap, test.arg)
		require.Containsf(t, ap.flags, test.flag, "expected flag %s to be set", test.flag)
		require.Containsf(t, ap.m, test.flag, "expected m %s to be set", test.flag)
		kv := &keyVal{key: test.flag, val: test.val, hasEquals: test.hasEquals}
		require.Containsf(t, ap.m[test.flag], kv, "expected %v in m[%s]", kv, test.flag)
	}
}

// TestCollectArgs tests the CollectArgs function
func TestCollectArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     string
		expected []string
	}{
		{
			name:     "equals-separated value keeps its inner equals signs",
			args:     "--set=a=b=c",
			expected: []string{"--set=a=b=c"},
		},
		{
			name:     "space-separated value keeps its inner equals signs",
			args:     "--set a=b=c",
			expected: []string{"--set", "a=b=c"},
		},
		{
			name:     "bare flag",
			args:     "--wait",
			expected: []string{"--wait"},
		},
		{
			name:     "explicitly empty value keeps the equals sign",
			args:     "--description=",
			expected: []string{"--description="},
		},
		{
			name:     "explicitly empty value followed by a bare flag",
			args:     "--description= --wait",
			expected: []string{"--description=", "--wait"},
		},
		{
			name:     "explicitly empty value on a short flag",
			args:     "-f=",
			expected: []string{"-f="},
		},
		{
			name:     "repeated flag keeps every pair in insertion order",
			args:     "--set a=1 --set b=2",
			expected: []string{"--set", "a=1", "--set", "b=2"},
		},
		{
			name:     "double-quoted value with spaces",
			args:     `--description "my release notes" --wait`,
			expected: []string{"--description", "my release notes", "--wait"},
		},
		{
			name:     "single-quoted value with spaces",
			args:     `--set 'msg=hello big world'`,
			expected: []string{"--set", "msg=hello big world"},
		},
		{
			name:     "quoted value with spaces after equals",
			args:     `--description="my release notes"`,
			expected: []string{"--description=my release notes"},
		},
		{
			name:     "quoted value with spaces after a key",
			args:     `--set msg="hello big world"`,
			expected: []string{"--set", "msg=hello big world"},
		},
		{
			name:     "quotes inside a quoted value are kept",
			args:     `--set-json 'a={"b":"c d"}'`,
			expected: []string{"--set-json", `a={"b":"c d"}`},
		},
		{
			name:     "quotes without spaces are kept",
			args:     `--set a="b" --set-json c={"d":"e"}`,
			expected: []string{"--set", `a="b"`, "--set-json", `c={"d":"e"}`},
		},
		{
			name:     "unterminated quote is kept",
			args:     `--description "my --wait`,
			expected: []string{"--description", `"my`, "--wait"},
		},
		{
			name:     "backslashes are kept",
			args:     `--suppress-output-line-regex 'version: \d+\.\d+'`,
			expected: []string{"--suppress-output-line-regex", `version: \d+\.\d+`},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.expected, CollectArgs(test.args))
		})
	}
}
