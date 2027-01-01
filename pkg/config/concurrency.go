package config

import (
	"os"
	"strconv"

	"github.com/helmfile/helmfile/pkg/envvar"
)

// resolveConcurrency returns the maximum number of concurrent helm processes to
// run, 0 being unlimited. A negative flag value means the flag was not specified,
// so the HELMFILE_CONCURRENCY env var is consulted; this lets --concurrency=0
// explicitly request unlimited concurrency even when the env var is set.
func resolveConcurrency(flag int) int {
	if flag >= 0 {
		return flag
	}
	if v, err := strconv.Atoi(os.Getenv(envvar.Concurrency)); err == nil && v > 0 {
		return v
	}
	return 0
}
