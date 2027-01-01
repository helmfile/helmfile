package config

import (
	"fmt"
	"slices"
	"time"

	"github.com/spf13/cobra"
)

// defaultTrackLogsInterval is the default --track-logs-interval shared by
// the sync and apply commands. It mirrors kubedog's defaultLogsInterval;
// keep the two in sync.
const defaultTrackLogsInterval = 10 * time.Second

// SyncOptions is the options for the build command
type SyncOptions struct {
	// Set is the set flag
	Set []string
	// Values is the values flag
	Values []string
	// Concurrency is the concurrency flag
	Concurrency int
	// Validate is the validate flag
	Validate bool
	// IncludeCRDs is the include crds flag
	SkipNeeds bool
	// IncludeNeeds is the include needs flag
	IncludeNeeds bool
	// IncludeTransitiveNeeds is the include transitive needs flag
	IncludeTransitiveNeeds bool
	// EnforceNeedsAreInstalled indicates whether to error when there are unmeetable dependencies
	EnforceNeedsAreInstalled bool
	// SkipCrds is the skip crds flag
	SkipCRDs bool
	// Wait is the wait flag
	Wait bool
	// WaitRetries is the wait retries flag
	WaitRetries int
	// WaitForJobs is the wait for jobs flag
	WaitForJobs bool
	// Timeout is the timeout flag in seconds
	Timeout int
	// ReuseValues is true if the helm command should reuse the values
	ReuseValues bool
	// ResetValues is true if helm command should reset values to charts' default
	ResetValues bool
	// Propagate '--post-renderer' to helmv3 template and helm install
	PostRenderer string
	// Propagate '--post-renderer-args' to helmv3 template and helm install
	PostRendererArgs []string
	// Propagate '--skip-schema-validation' to helmv3 template and helm install
	SkipSchemaValidation bool
	// Cascade '--cascade' to helmv3 delete, available values: background, foreground, or orphan, default: background
	Cascade string
	// SyncArgs is the list of arguments to pass to the helm upgrade command.
	SyncArgs string
	// HideNotes is the hide notes flag
	HideNotes bool
	// TakeOwnership is the take ownership flag
	TakeOwnership bool
	// ServerSide controls the helm 4 --server-side flag. Must be "true", "false", or "auto".
	ServerSide string
	// SyncReleaseLabels is the sync release labels flag
	SyncReleaseLabels bool
	// TrackMode specifies whether to use 'helm' or 'kubedog' for tracking resources
	TrackMode string
	// TrackTimeout specifies timeout for kubedog tracking (in seconds)
	TrackTimeout int
	// TrackLogs enables log streaming with kubedog
	TrackLogs bool
	// TrackLogsUntilReady stops pod log streaming when each pod becomes ready. Requires TrackLogs.
	TrackLogsUntilReady bool
	// TrackFailedLogs streams logs only for pods that enter a failed state.
	TrackFailedLogs bool
	// TrackLogsInterval is the interval between kubedog log output updates.
	TrackLogsInterval time.Duration
	// HelmStuckGrace, when > 0, enables the helm-killer safety valve. See
	// ReleaseSpec.HelmStuckGrace for details. Value is in seconds.
	HelmStuckGrace int
	// TrackFailOnError controls whether kubedog tracking failures cause a non-zero exit code
	TrackFailOnError bool
	// Description is the description that will be passed to helm upgrade --description
	Description string
	// TemplateArgs are extra args appended to the helm template run by chartify
	// during chart preparation (e.g. "--dry-run=server" for lookup() support).
	TemplateArgs string

	// Diff-related options for --interactive mode
	SuppressOutputLineRegex     []string
	IncludeTests                bool
	Suppress                    []string
	SuppressSecrets             bool
	ShowSecrets                 bool
	NoHooks                     bool
	SuppressDiff                bool
	SkipDiffOnInstall           bool
	SkipDiffValidationOnInstall bool
	DiffArgs                    string
	DetailedExitcode            bool
	StripTrailingCR             bool
	Context                     int
	DiffOutput                  string
}

// NewSyncOptions creates a new Apply
func NewSyncOptions() *SyncOptions {
	return &SyncOptions{TrackLogsInterval: defaultTrackLogsInterval}
}

// SyncImpl is impl for applyOptions
type SyncImpl struct {
	*GlobalImpl
	*SyncOptions
	Cmd *cobra.Command
}

// NewSyncImpl creates a new SyncImpl
func NewSyncImpl(g *GlobalImpl, t *SyncOptions) *SyncImpl {
	return &SyncImpl{
		GlobalImpl:  g,
		SyncOptions: t,
	}
}

// Concurrency returns the concurrency
func (t *SyncImpl) Concurrency() int {
	return resolveConcurrency(t.SyncOptions.Concurrency)
}

// IncludeNeeds returns the include needs
func (t *SyncImpl) IncludeNeeds() bool {
	return t.SyncOptions.IncludeNeeds || t.IncludeTransitiveNeeds()
}

// IncludeTransitiveNeeds returns the include transitive needs
func (t *SyncImpl) IncludeTransitiveNeeds() bool {
	return t.SyncOptions.IncludeTransitiveNeeds
}

// EnforceNeedsAreInstalled errors if the transitive dependencies are not installable
func (t *SyncImpl) EnforceNeedsAreInstalled() bool {
	return t.SyncOptions.EnforceNeedsAreInstalled
}

// Set returns the Set
func (t *SyncImpl) Set() []string {
	return t.SyncOptions.Set
}

// SkipNeeds returns the skip needs
func (t *SyncImpl) SkipNeeds() bool {
	if !t.IncludeNeeds() {
		return t.SyncOptions.SkipNeeds
	}

	return false
}

// Validate returns the validate
func (t *SyncImpl) Validate() bool {
	return t.SyncOptions.Validate
}

// Values returns the values
func (t *SyncImpl) Values() []string {
	return t.SyncOptions.Values
}

// SkipCRDS returns the skip crds
func (t *SyncImpl) SkipCRDs() bool {
	return t.SyncOptions.SkipCRDs
}

// Wait returns the wait
func (t *SyncImpl) Wait() bool {
	return t.SyncOptions.Wait
}

// WaitRetries returns the wait retries
func (t *SyncImpl) WaitRetries() int {
	return t.SyncOptions.WaitRetries
}

// WaitForJobs returns the wait for jobs
func (t *SyncImpl) WaitForJobs() bool {
	return t.SyncOptions.WaitForJobs
}

// Timeout returns the timeout
func (t *SyncImpl) Timeout() int {
	return t.SyncOptions.Timeout
}

// ReuseValues returns the ReuseValues.
func (t *SyncImpl) ReuseValues() bool {
	if !t.ResetValues() {
		return t.SyncOptions.ReuseValues
	}
	return false
}
func (t *SyncImpl) ResetValues() bool {
	return t.SyncOptions.ResetValues
}

// PostRenderer returns the PostRenderer.
func (t *SyncImpl) PostRenderer() string {
	return t.SyncOptions.PostRenderer
}

// PostRendererArgs returns the PostRendererArgs.
func (t *SyncImpl) PostRendererArgs() []string {
	return t.SyncOptions.PostRendererArgs
}

// SkipSchemaValidation returns the SkipSchemaValidation.
func (t *SyncImpl) SkipSchemaValidation() bool {
	return t.SyncOptions.SkipSchemaValidation
}

// Cascade returns cascade flag
func (t *SyncImpl) Cascade() string {
	return t.SyncOptions.Cascade
}

// SyncArgs returns the sync args
func (t *SyncImpl) SyncArgs() string {
	return t.SyncOptions.SyncArgs
}

// HideNotes returns the hide notes
func (t *SyncImpl) HideNotes() bool {
	return t.SyncOptions.HideNotes
}

// TakeOwnership returns the take ownership
func (t *SyncImpl) TakeOwnership() bool {
	return t.SyncOptions.TakeOwnership
}

// ServerSide returns the server-side value.
func (t *SyncImpl) ServerSide() string {
	return t.SyncOptions.ServerSide
}

func (t *SyncImpl) SyncReleaseLabels() bool {
	return t.SyncOptions.SyncReleaseLabels
}

// TrackMode returns the track mode.
func (t *SyncImpl) TrackMode() string {
	return t.SyncOptions.TrackMode
}

// TrackTimeout returns the track timeout.
func (t *SyncImpl) TrackTimeout() int {
	return t.SyncOptions.TrackTimeout
}

// TrackLogs returns the track logs flag.
func (t *SyncImpl) TrackLogs() bool {
	return t.SyncOptions.TrackLogs
}

// TrackLogsUntilReady returns the track-logs-until-ready flag.
func (t *SyncImpl) TrackLogsUntilReady() bool {
	return t.SyncOptions.TrackLogsUntilReady
}

// TrackFailedLogs returns the track-failed-logs flag.
func (t *SyncImpl) TrackFailedLogs() bool {
	return t.SyncOptions.TrackFailedLogs
}

// TrackLogsInterval returns the CLI interval, or zero when the flag was not supplied.
func (t *SyncImpl) TrackLogsInterval() time.Duration {
	if t.Cmd != nil && !t.Cmd.Flags().Changed("track-logs-interval") {
		return 0
	}
	return t.SyncOptions.TrackLogsInterval
}

// HelmStuckGrace returns the helm-stuck-grace value (seconds, 0 = disabled).
func (t *SyncImpl) HelmStuckGrace() int {
	return t.SyncOptions.HelmStuckGrace
}

// TrackFailOnError returns whether kubedog tracking failures should cause a non-zero exit code.
func (t *SyncImpl) TrackFailOnError() bool {
	return t.SyncOptions.TrackFailOnError
}

// Description returns the description.
func (t *SyncImpl) Description() string {
	return t.SyncOptions.Description
}

// SuppressOutputLineRegex returns the SuppressOutputLineRegex.
func (t *SyncImpl) SuppressOutputLineRegex() []string {
	return t.SyncOptions.SuppressOutputLineRegex
}

// IncludeTests returns the IncludeTests.
func (t *SyncImpl) IncludeTests() bool {
	return t.SyncOptions.IncludeTests
}

// Suppress returns the Suppress.
func (t *SyncImpl) Suppress() []string {
	return t.SyncOptions.Suppress
}

// SuppressSecrets returns the SuppressSecrets.
func (t *SyncImpl) SuppressSecrets() bool {
	return t.SyncOptions.SuppressSecrets
}

// ShowSecrets returns the ShowSecrets.
func (t *SyncImpl) ShowSecrets() bool {
	return t.SyncOptions.ShowSecrets
}

// NoHooks returns the NoHooks.
func (t *SyncImpl) NoHooks() bool {
	return t.SyncOptions.NoHooks
}

// SuppressDiff returns the SuppressDiff.
func (t *SyncImpl) SuppressDiff() bool {
	return t.SyncOptions.SuppressDiff
}

// SkipDiffOnInstall returns the SkipDiffOnInstall.
func (t *SyncImpl) SkipDiffOnInstall() bool {
	return t.SyncOptions.SkipDiffOnInstall
}

// SkipDiffValidationOnInstall returns the SkipDiffValidationOnInstall.
func (t *SyncImpl) SkipDiffValidationOnInstall() bool {
	return t.SyncOptions.SkipDiffValidationOnInstall
}

// DiffArgs returns the DiffArgs.
func (t *SyncImpl) DiffArgs() string {
	return t.SyncOptions.DiffArgs
}

// DetailedExitcode returns the DetailedExitcode.
func (t *SyncImpl) DetailedExitcode() bool {
	return t.SyncOptions.DetailedExitcode
}

// StripTrailingCR returns the StripTrailingCR.
func (t *SyncImpl) StripTrailingCR() bool {
	return t.SyncOptions.StripTrailingCR
}

// Context returns the Context.
func (t *SyncImpl) Context() int {
	return t.SyncOptions.Context
}

// DiffOutput returns the DiffOutput.
func (t *SyncImpl) DiffOutput() string {
	return t.SyncOptions.DiffOutput
}

// TemplateArgs returns extra args to pass to chartify's helm template.
func (t *SyncImpl) TemplateArgs() string {
	return t.SyncOptions.TemplateArgs
}

func (t *SyncImpl) ValidateConfig() error {
	validTrackModes := []string{"helm", "helm-legacy", "kubedog"}
	if t.SyncOptions.TrackMode != "" && !slices.Contains(validTrackModes, t.SyncOptions.TrackMode) {
		return fmt.Errorf("--track-mode must be 'helm', 'helm-legacy', or 'kubedog', got: %s", t.SyncOptions.TrackMode)
	}
	if t.SyncOptions.TrackLogsInterval < time.Second {
		return fmt.Errorf("--track-logs-interval must be at least 1s, got: %s", t.SyncOptions.TrackLogsInterval)
	}
	return t.GlobalImpl.ValidateConfig()
}
