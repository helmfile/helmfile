package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/helmfile/helmfile/pkg/envvar"
)

// TestConcurrency tests the concurrency flag and HELMFILE_CONCURRENCY env var
// fallback for every command that accepts the flag.
func TestConcurrency(t *testing.T) {
	// A negative flag means it was not specified (CLI default sentinel).
	const unset = -1

	tests := []struct {
		name     string
		flag     int
		env      string
		expected int
	}{
		{name: "default (unset)", flag: unset, env: "", expected: 0},
		{name: "env set", flag: unset, env: "3", expected: 3},
		{name: "flag set", flag: 5, env: "", expected: 5},
		{name: "flag overrides env", flag: 5, env: "3", expected: 5},
		{name: "flag zero overrides env", flag: 0, env: "3", expected: 0},
		{name: "invalid env ignored", flag: unset, env: "abc", expected: 0},
		{name: "zero env is unlimited", flag: unset, env: "0", expected: 0},
		{name: "negative env ignored", flag: unset, env: "-1", expected: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envvar.Concurrency, tt.env)

			impls := map[string]interface{ Concurrency() int }{
				"apply":        &ApplyImpl{ApplyOptions: &ApplyOptions{Concurrency: tt.flag}},
				"deps":         &DepsImpl{DepsOptions: &DepsOptions{Concurrency: tt.flag}},
				"destroy":      &DestroyImpl{DestroyOptions: &DestroyOptions{Concurrency: tt.flag}},
				"diff":         &DiffImpl{DiffOptions: &DiffOptions{Concurrency: tt.flag}},
				"fetch":        &FetchImpl{FetchOptions: &FetchOptions{Concurrency: tt.flag}},
				"lint":         &LintImpl{LintOptions: &LintOptions{Concurrency: tt.flag}},
				"status":       &StatusImpl{StatusOptions: &StatusOptions{Concurrency: tt.flag}},
				"sync":         &SyncImpl{SyncOptions: &SyncOptions{Concurrency: tt.flag}},
				"template":     &TemplateImpl{TemplateOptions: &TemplateOptions{Concurrency: tt.flag}},
				"test":         &TestImpl{TestOptions: &TestOptions{Concurrency: tt.flag}},
				"unittest":     &UnittestImpl{UnittestOptions: &UnittestOptions{Concurrency: tt.flag}},
				"write-values": &WriteValuesImpl{WriteValuesOptions: &WriteValuesOptions{Concurrency: tt.flag}},
			}
			for name, impl := range impls {
				assert.Equal(t, tt.expected, impl.Concurrency(), name)
			}
		})
	}
}
