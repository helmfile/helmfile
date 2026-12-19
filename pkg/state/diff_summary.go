package state

import (
	"sync"
)

// DiffSummary records what a diff found for each release, so that
// `helmfile diff --summary` can report the action `helmfile apply` would take.
// The zero value is not usable; create one with NewDiffSummary. A nil
// *DiffSummary is valid and records nothing. It is safe for concurrent use.
type DiffSummary struct {
	mu      sync.Mutex
	entries map[string]*DiffSummaryEntry
}

// DiffSummaryEntry is what a DiffSummary knows about one release.
type DiffSummaryEntry struct {
	// Installed reports whether the release exists in the cluster, whatever its status.
	Installed bool
	// InstalledChart is the chart of the release's latest revision as helm
	// reports it, "<name>-<version>". It is empty when the release is not
	// installed or when HELMFILE_USE_HELM_STATUS_TO_CHECK_RELEASE_EXISTENCE is set.
	InstalledChart string
	// Diffed reports whether the release was diffed, or skipped by --skip-diff-on-install.
	Diffed bool
	// Changed reports whether apply would install or upgrade the release.
	Changed bool
	// ToBeDeleted reports whether the release is installed but marked `installed: false`.
	ToBeDeleted bool
	// Err is the first error met while preparing, diffing or probing the release.
	Err error
}

// NewDiffSummary returns an empty DiffSummary.
func NewDiffSummary() *DiffSummary {
	return &DiffSummary{entries: map[string]*DiffSummaryEntry{}}
}

// Entry returns a copy of what was recorded for the release, and whether anything was.
func (s *DiffSummary) Entry(r *ReleaseSpec) (DiffSummaryEntry, bool) {
	if s == nil {
		return DiffSummaryEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.entries[ReleaseToID(r)]
	if !ok {
		return DiffSummaryEntry{}, false
	}
	return *e, true
}

func (s *DiffSummary) update(r *ReleaseSpec, f func(e *DiffSummaryEntry)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	id := ReleaseToID(r)
	e, ok := s.entries[id]
	if !ok {
		e = &DiffSummaryEntry{}
		s.entries[id] = e
	}
	f(e)
}

func (s *DiffSummary) recordInstallState(r *ReleaseSpec, installed bool, chart string) {
	s.update(r, func(e *DiffSummaryEntry) {
		e.Installed = installed
		e.InstalledChart = chart
	})
}

func (s *DiffSummary) recordDiff(r *ReleaseSpec, changed bool) {
	s.update(r, func(e *DiffSummaryEntry) {
		e.Diffed = true
		e.Changed = changed
	})
}

func (s *DiffSummary) recordToBeDeleted(r *ReleaseSpec) {
	s.update(r, func(e *DiffSummaryEntry) {
		e.ToBeDeleted = true
	})
}

func (s *DiffSummary) recordError(r *ReleaseSpec, err error) {
	s.update(r, func(e *DiffSummaryEntry) {
		if e.Err == nil {
			e.Err = err
		}
	})
}
