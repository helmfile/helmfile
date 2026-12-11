package app

import (
	"path"
	"sort"
	"strings"

	"github.com/gosuri/uitable"

	"github.com/helmfile/helmfile/pkg/state"
)

// The actions `helmfile diff --summary` reports, named after what `helmfile apply` would do.
const (
	DiffSummaryActionInstall  = "install"
	DiffSummaryActionUpgrade  = "upgrade"
	DiffSummaryActionDelete   = "delete"
	DiffSummaryActionNoChange = "no change"
	DiffSummaryActionError    = "error"
	// DiffSummaryActionUnknown marks a release that was neither diffed nor
	// reported as failed. It is not expected to happen.
	DiffSummaryActionUnknown = "unknown"
)

// diffSummaryRow is one release in the `helmfile diff --summary` table.
type diffSummaryRow struct {
	Name             string
	Namespace        string
	KubeContext      string
	Chart            string
	Version          string
	InstalledVersion string
	Action           string
}

// diffSummaryRows classifies the releases of a diffed state from what the diff recorded in summary.
func diffSummaryRows(st *state.HelmState, releases []state.ReleaseSpec, summary *state.DiffSummary) []diffSummaryRow {
	rows := make([]diffSummaryRow, 0, len(releases))
	for i := range releases {
		r := &releases[i]
		e, recorded := summary.Entry(r)

		row := newDiffSummaryRow(st, r)
		row.InstalledVersion = installedChartVersion(r.Chart, e.InstalledChart)
		row.Action = diffSummaryAction(r, e, recorded)
		rows = append(rows, row)
	}
	return rows
}

// diffSummaryFailedPrepareRows reports releases skipped because their chart could not be prepared.
func diffSummaryFailedPrepareRows(st *state.HelmState, failures []ReleasePrepareFailure) []diffSummaryRow {
	rows := make([]diffSummaryRow, 0, len(failures))
	for _, f := range failures {
		r := f.Release
		st.ApplyOverrides(&r)

		row := newDiffSummaryRow(st, &r)
		row.Action = DiffSummaryActionError
		rows = append(rows, row)
	}
	return rows
}

// newDiffSummaryRow describes a release with the namespace and kube context
// it is deployed to. ApplyOverrides already merged --kube-context and
// --namespace into r; the environment and helmDefaults kube contexts are
// resolved by the state. The kube context is empty only when the release
// follows the current context of the kubeconfig.
func newDiffSummaryRow(st *state.HelmState, r *state.ReleaseSpec) diffSummaryRow {
	kubeContext := r.KubeContext
	if kubeContext == "" {
		kubeContext = st.DefaultKubeContext()
	}

	return diffSummaryRow{
		Name:        r.Name,
		Namespace:   r.Namespace,
		KubeContext: kubeContext,
		Chart:       r.Chart,
		Version:     r.Version,
	}
}

func diffSummaryAction(r *state.ReleaseSpec, e state.DiffSummaryEntry, recorded bool) string {
	switch {
	case !recorded:
		return DiffSummaryActionUnknown
	case e.Err != nil:
		return DiffSummaryActionError
	case !r.Desired():
		if e.ToBeDeleted {
			return DiffSummaryActionDelete
		}
		return DiffSummaryActionNoChange
	case e.Changed:
		if e.Installed {
			return DiffSummaryActionUpgrade
		}
		return DiffSummaryActionInstall
	case e.Diffed:
		return DiffSummaryActionNoChange
	default:
		return DiffSummaryActionUnknown
	}
}

// installedChartVersion extracts the version from the "<name>-<version>"
// chart that helm reports for an installed release. It strips the chart name
// taken from chartRef when what follows looks like a version, and otherwise
// splits at the first "-" followed by a digit, since the installed chart can
// be named differently than its reference (local or chartified charts).
func installedChartVersion(chartRef, installedChart string) string {
	if installedChart == "" {
		return ""
	}

	name := path.Base(strings.TrimSuffix(chartRef, "/"))
	if v, ok := strings.CutPrefix(installedChart, name+"-"); ok && looksLikeChartVersion(v) {
		return v
	}

	for i := 0; i+1 < len(installedChart); i++ {
		if installedChart[i] == '-' && installedChart[i+1] >= '0' && installedChart[i+1] <= '9' {
			return installedChart[i+1:]
		}
	}

	return installedChart
}

// looksLikeChartVersion reports whether s starts like a chart version: with a
// digit, or with "v" followed by a digit. It tells "19.0.1" in "redis-19.0.1"
// from the rest of a longer chart name, "ha-5.0.0" in "redis-ha-5.0.0".
func looksLikeChartVersion(s string) bool {
	if s == "" {
		return false
	}
	if s[0] >= '0' && s[0] <= '9' {
		return true
	}
	return len(s) > 1 && s[0] == 'v' && s[1] >= '0' && s[1] <= '9'
}

// sortDiffSummaryRows orders rows by kube context, namespace and name, so
// that the output does not depend on the order states were visited.
func sortDiffSummaryRows(rows []diffSummaryRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.KubeContext != b.KubeContext {
			return a.KubeContext < b.KubeContext
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
}

// formatDiffSummary renders rows as a table. The KUBECONTEXT column is shown
// only when the releases target more than one kube context.
func formatDiffSummary(rows []diffSummaryRow) string {
	if len(rows) == 0 {
		return ""
	}

	withKubeContext := false
	for _, r := range rows {
		if r.KubeContext != rows[0].KubeContext {
			withKubeContext = true
			break
		}
	}

	table := uitable.New()
	header := []any{"NAME", "NAMESPACE"}
	if withKubeContext {
		header = append(header, "KUBECONTEXT")
	}
	table.AddRow(append(header, "CHART", "VERSION", "INSTALLED", "ACTION")...)

	for _, r := range rows {
		cells := []any{r.Name, r.Namespace}
		if withKubeContext {
			cells = append(cells, r.KubeContext)
		}
		table.AddRow(append(cells, r.Chart, r.Version, r.InstalledVersion, r.Action)...)
	}

	return trimTrailingWhitespace(table.String())
}
