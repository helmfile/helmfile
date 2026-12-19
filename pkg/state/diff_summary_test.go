package state

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiffSummary_NilRecordsNothing(t *testing.T) {
	var s *DiffSummary
	r := &ReleaseSpec{Name: "app"}

	s.recordInstallState(r, true, "app-1.0.0")
	s.recordDiff(r, true)
	s.recordToBeDeleted(r)
	s.recordError(r, errors.New("boom"))

	_, ok := s.Entry(r)
	assert.False(t, ok)
}

func TestDiffSummary_Entry(t *testing.T) {
	s := NewDiffSummary()
	app := &ReleaseSpec{Name: "app", Namespace: "web"}
	sameNameOtherNamespace := &ReleaseSpec{Name: "app", Namespace: "other"}

	first := errors.New("first")
	s.recordInstallState(app, true, "app-1.0.0")
	s.recordDiff(app, true)
	s.recordError(app, first)
	s.recordError(app, errors.New("second"))

	e, ok := s.Entry(app)
	require.True(t, ok)
	assert.Equal(t, DiffSummaryEntry{Installed: true, InstalledChart: "app-1.0.0", Diffed: true, Changed: true, Err: first}, e)

	_, ok = s.Entry(sameNameOtherNamespace)
	assert.False(t, ok, "entries are keyed by release ID, not by name")

	e.Changed = false
	again, _ := s.Entry(app)
	assert.True(t, again.Changed, "Entry must return a copy")
}
