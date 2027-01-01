package cmd

import (
	"github.com/spf13/pflag"
)

// bindConcurrencyFlag registers the --concurrency flag shared by every command
// that runs helm processes concurrently.
func bindConcurrencyFlag(f *pflag.FlagSet, concurrency *int) {
	f.IntVar(concurrency, "concurrency", -1, `maximum number of concurrent helm processes to run, 0 is unlimited. Overrides "HELMFILE_CONCURRENCY" OS environment variable when specified`)
	// The actual default is -1 (a sentinel meaning "flag not set, fall back to
	// the env var"); display "0" in --help to match the documented default.
	f.Lookup("concurrency").DefValue = "0"
}
