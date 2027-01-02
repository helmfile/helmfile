package state

import (
	"bytes"
	gocontext "context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"dario.cat/mergo"
	"github.com/Masterminds/semver/v3"
	"github.com/gofrs/flock"
	"github.com/helmfile/chartify"
	"github.com/helmfile/vals"
	"github.com/tatsushid/go-prettytable"
	"go.uber.org/zap"
	helmchart "helm.sh/helm/v3/pkg/chart"
	cliv3 "helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/strvals"
	cliv4 "helm.sh/helm/v4/pkg/cli"

	"github.com/helmfile/helmfile/pkg/agent/llm"
	"github.com/helmfile/helmfile/pkg/argparser"
	"github.com/helmfile/helmfile/pkg/environment"
	"github.com/helmfile/helmfile/pkg/envvar"
	"github.com/helmfile/helmfile/pkg/event"
	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/kubedog"
	"github.com/helmfile/helmfile/pkg/maputil"
	"github.com/helmfile/helmfile/pkg/remote"
	"github.com/helmfile/helmfile/pkg/tmpl"
	"github.com/helmfile/helmfile/pkg/yaml"
)

const (
	// EmptyTimeout represents the `--timeout` value passed to helm commands not being specified via helmfile flags.
	// This is used by an interim solution to make the urfave/cli command report to the helmfile internal about that the
	// --timeout flag is missingl
	EmptyTimeout = -1

	// Valid enum for updateStrategy values
	UpdateStrategyReinstallIfForbidden = "reinstallIfForbidden"

	// Valid values for environment mergeStrategy.
	// MergeStrategyOverride (default) makes later values files override earlier ones.
	// MergeStrategyFallback flips the precedence: earlier files win and later files only fill gaps.
	MergeStrategyOverride = "override"
	MergeStrategyFallback = "fallback"
)

// ReleaseSetSpec is release set spec
type ReleaseSetSpec struct {
	DefaultHelmBinary      string `yaml:"helmBinary,omitempty"`
	DefaultKustomizeBinary string `yaml:"kustomizeBinary,omitempty"`

	// DefaultValues is the default values to be overrode by environment values and command-line overrides
	DefaultValues []any `yaml:"values,omitempty"`

	Environments map[string]EnvironmentSpec `yaml:"environments,omitempty"`

	Bases        []string          `yaml:"bases,omitempty"`
	HelmDefaults HelmSpec          `yaml:"helmDefaults,omitempty"`
	Helmfiles    []SubHelmfileSpec `yaml:"helmfiles,omitempty"`

	OverrideKubeContext string            `yaml:"kubeContext,omitempty"`
	OverrideNamespace   string            `yaml:"namespace,omitempty"`
	OverrideChart       string            `yaml:"chart,omitempty"`
	Repositories        []RepositorySpec  `yaml:"repositories,omitempty"`
	CommonLabels        map[string]string `yaml:"commonLabels,omitempty"`
	Releases            []ReleaseSpec     `yaml:"releases,omitempty"`
	OrginReleases       []ReleaseSpec     `yaml:"-"`
	Selectors           []string          `yaml:"-"`

	// LLM is the optional OpenAI-compatible configuration used by AI-assisted
	// subcommands such as `helmfile doctor`. When absent (the default),
	// those commands degrade to their non-AI equivalents (e.g. plain `diff`).
	// This field is read at app layer; the state layer treats it as inert.
	LLM llm.Config `yaml:"llm,omitempty"`

	// Capabilities.APIVersions
	ApiVersions []string `yaml:"apiVersions,omitempty"`

	// Capabilities.KubeVersion
	KubeVersion string `yaml:"kubeVersion,omitempty"`

	// Hooks is a list of extension points paired with operations, that are executed in specific points of the lifecycle of releases defined in helmfile
	Hooks []event.Hook `yaml:"hooks,omitempty"`

	Templates map[string]TemplateSpec `yaml:"templates"`

	// DefaultInherit is a list of template names that all releases inherit by default.
	// Each release will automatically inherit these templates unless it already explicitly
	// inherits from the same template.
	DefaultInherit DefaultInherits `yaml:"defaultInherit,omitempty"`

	Env environment.Environment `yaml:"-"`

	// If set to "Error", return an error when a subhelmfile points to a
	// non-existent path. The default behavior is to print a warning. Note the
	// differing default compared to other MissingFileHandlers.
	MissingFileHandler *string `yaml:"missingFileHandler,omitempty"`
	// MissingFileHandlerConfig is composed of various settings for the MissingFileHandler
	MissingFileHandlerConfig *MissingFileHandlerConfig `yaml:"missingFileHandlerConfig,omitempty"`

	LockFile string `yaml:"lockFilePath,omitempty"`
}

type MissingFileHandlerConfig struct {
	// IgnoreMissingGitBranch is set to true in order to let the missing file handler
	// treat missing git branch errors like `pathspec 'develop' did not match any file(s) known to git` safe
	// and ignored when the handler is set to Warn or Info.
	IgnoreMissingGitBranch bool `yaml:"ignoreMissingGitBranch,omitempty"`
}

// helmStateAlias is helm state alias
type helmStateAlias HelmState

func (hs *HelmState) UnmarshalYAML(unmarshal func(any) error) error {
	helmStateInfo := make(map[string]any)
	if err := unmarshal(&helmStateInfo); err != nil {
		return err
	}

	return unmarshal((*helmStateAlias)(hs))
}

// HelmState structure for the helmfile
type HelmState struct {
	basePath string
	FilePath string

	// traceCtx parents per-release spans; set via SetTraceContext (see span.go).
	traceCtx gocontext.Context

	// cancelCtx is canceled with the app on SIGINT/SIGTERM. Kubedog tracking
	// and its buffered helm subprocesses derive from it so Ctrl+C reaches them
	// (see issue #2770). Set via SetCancelContext; nil falls back to Background.
	cancelCtx gocontext.Context

	// rootDir is the absolute directory of the top-level helmfile. Set once
	// by the loader and inherited unchanged by nested states. Used as the
	// anchor for the "dir" auto-label applied to releases during selector
	// matching. Set via SetRootDir.
	rootDir string

	ReleaseSetSpec `yaml:",inline"`

	logger  *zap.SugaredLogger
	fs      *filesystem.FileSystem
	tempDir func(string, string) (string, error)

	valsRuntime vals.Evaluator

	// valsExcludeSecretRuntime is a vals evaluator created with vals'
	// ExcludeSecret option: `secretref+...` entries stay unresolved so that
	// secret values never reach temporary values files (used while diffing
	// without --show-secrets). See https://github.com/helmfile/helmfile/issues/2738
	valsExcludeSecretRuntime vals.Evaluator

	kubeconfig string

	// chartifyTempDirs tracks temporary directories created by chartify during
	// chart preparation. These directories contain the chartified charts and must
	// survive until all helm operations complete, after which they are cleaned up
	// via CleanupChartifyTempDirs. It is a pointer so that copying HelmState
	// (which happens in several places) does not copy the embedded mutex.
	// See issue #1799.
	chartifyTempDirs *chartifyTempDirTracker

	// RenderedValues is the helmfile-wide values that is `.Values`
	// which is accessible from within the whole helmfile go template.
	// Note that this is usually computed by DesiredStateLoader from ReleaseSetSpec.Env
	RenderedValues map[string]any
}

// chartifyTempDirTracker holds the set of chartify output directories to be
// cleaned up after helm operations complete. The mutex guards concurrent access
// from chart-preparation workers. See issue #1799.
type chartifyTempDirTracker struct {
	mu   sync.Mutex
	dirs []string
}

func (st *HelmState) SetKubeconfig(kubeconfig string) {
	st.kubeconfig = kubeconfig
}

// SetRootDir sets the absolute directory of the top-level helmfile. Used by
// the app loader to anchor the "dir" auto-label so it stays stable across
// nested states.
func (st *HelmState) SetRootDir(rootDir string) {
	st.rootDir = rootDir
}

// SubHelmfileSpec defines the subhelmfile path and options
type SubHelmfileSpec struct {
	//path or glob pattern for the sub helmfiles
	Path string `yaml:"path,omitempty"`
	//chosen selectors for the sub helmfiles
	Selectors []string `yaml:"selectors,omitempty"`
	//do the sub helmfiles inherits from parent selectors
	SelectorsInherited bool `yaml:"selectorsInherited,omitempty"`

	// Inherits is the list of parent-helmfile config categories this
	// sub-helmfile inherits. Allowed values are listed in AllowedInherits
	// (repositories, helmDefaults, commonLabels, apiVersions, kubeVersion,
	// templates, environments). Child values win; parent fills gaps. See
	// MergeInherited. Empty (the default) preserves the historical behavior
	// where sub-helmfiles are independent.
	Inherits []string `yaml:"inherits,omitempty"`

	Environment SubhelmfileEnvironmentSpec
}

// SubhelmfileEnvironmentSpec is the environment spec for a subhelmfile
type SubhelmfileEnvironmentSpec struct {
	OverrideValues       []any `yaml:"values,omitempty"`
	OverrideCLISetValues []any `yaml:"-"` // CLI --state-values-set values only, merged element-by-element
}

// HelmSpec to defines helmDefault values
type HelmSpec struct {
	KubeContext string   `yaml:"kubeContext,omitempty"`
	Args        []string `yaml:"args,omitempty"`
	DiffArgs    []string `yaml:"diffArgs,omitempty"`
	SyncArgs    []string `yaml:"syncArgs,omitempty"`
	// TemplateArgs are extra args appended to the helm template / helm diff rendering
	// (e.g. "--dry-run=server" to enable the helm lookup function). Overridden by the
	// --template-args CLI flag on a per-invocation basis.
	TemplateArgs []string `yaml:"templateArgs,omitempty"`
	Verify       bool     `yaml:"verify"`
	Keyring      string   `yaml:"keyring,omitempty"`
	// EnableDNS, when set to true, enable DNS lookups when rendering templates
	EnableDNS bool `yaml:"enableDNS"`
	// Propagate '--skip-schema-validation' to helmv3 template and helm install
	SkipSchemaValidation *bool `yaml:"skipSchemaValidation,omitempty"`
	// Devel, when set to true, use development versions, too. Equivalent to version '>0.0.0-0'
	Devel bool `yaml:"devel"`
	// Wait, if set to true, will wait until all Pods, PVCs, Services, and minimum number of Pods of a Deployment are in a ready state before marking the release as successful
	Wait bool `yaml:"wait"`
	// WaitRetries, if set and --wait enabled, will retry any failed check on resource state, except if HTTP status code < 500 is received, subject to the specified number of retries
	// DEPRECATED: This field is ignored as the --wait-retries flag was removed from Helm. Preserved for backward compatibility.
	WaitRetries int `yaml:"waitRetries"`
	// WaitForJobs, if set and --wait enabled, will wait until all Jobs have been completed before marking the release as successful. It will wait for as long as --timeout
	WaitForJobs bool `yaml:"waitForJobs"`
	// Timeout is the time in seconds to wait for any individual Kubernetes operation (like Jobs for hooks, and waits on pod/pvc/svc/deployment readiness) (default 300)
	Timeout int `yaml:"timeout"`
	// RecreatePods, when set to true, instruct helmfile to perform pods restart for the resource if applicable
	RecreatePods bool `yaml:"recreatePods"`
	// Force, when set to true, forces resource update through delete/recreate if needed
	Force bool `yaml:"force"`
	// Atomic, when set to true, restore previous state in case of a failed install/upgrade attempt
	Atomic bool `yaml:"atomic"`
	// RollbackOnFailure, when set to true, restores previous state on a failed install/upgrade via the
	// Helm 4 --rollback-on-failure flag (the successor to the deprecated --atomic flag). Requires Helm 4 or greater.
	RollbackOnFailure bool `yaml:"rollbackOnFailure"`
	// CleanupOnFail, when set to true, the --cleanup-on-fail helm flag is passed to the upgrade command
	CleanupOnFail bool `yaml:"cleanupOnFail,omitempty"`
	// ForceConflicts, when set to true, force server-side apply changes against conflicts (Helm 4 only)
	ForceConflicts bool `yaml:"forceConflicts"`
	// HistoryMax, limit the maximum number of revisions saved per release. Use 0 for no limit (default 10)
	HistoryMax *int `yaml:"historyMax,omitempty"`
	// CreateNamespace, when set to true (default), --create-namespace is passed to helm on install/upgrade
	CreateNamespace *bool `yaml:"createNamespace,omitempty"`
	// SkipCRDs passes the --skip-crds flag to helm upgrade --install to ensure any CRDs contained in the crds/
	// subdirectory of a helm chart are not automatically applied with every helmfile sync or apply
	SkipCRDs bool `yaml:"skipCRDs,omitempty"`
	// SkipDeps disables running `helm dependency up` and `helm dependency build` on this release's chart.
	// This is relevant only when your release uses a local chart or a directory containing K8s manifests or a Kustomization
	// as a Helm chart.
	SkipDeps bool `yaml:"skipDeps"`
	// SkipRefresh disables running `helm dependency up`
	SkipRefresh bool `yaml:"skipRefresh"`
	// ResolveOCIVersions, when set (default true), resolves an OCI chart's semver
	// constraint version (e.g. "~1", "^2.0.0", "*") to a concrete registry tag
	// before helmfile derives the on-disk cache path. This makes the shared chart
	// cache under $XDG_CACHE_HOME/helmfile content-addressable by resolved version
	// so that a newer tag matching the same constraint is picked up on the next
	// invocation instead of returning a stale, previously-resolved version. Set
	// to false to preserve the pre-fix behavior of caching under the raw
	// constraint string. Exact-version releases (no constraint characters in
	// `version:`) are unaffected. Ignored for non-OCI releases.
	ResolveOCIVersions *bool `yaml:"resolveOCIVersions,omitempty"`
	// on helm upgrade/diff, reuse values currently set in the release and merge them with the ones defined within helmfile
	ReuseValues bool `yaml:"reuseValues"`
	// Propagate '--post-renderer' to helmv3 template and helm install
	PostRenderer *string `yaml:"postRenderer,omitempty"`
	// Propagate '--post-renderer-args' to helmv3 template and helm install
	PostRendererArgs []string `yaml:"postRendererArgs,omitempty"`
	// Cascade '--cascade' to helmv3 delete, available values: background, foreground, or orphan, default: background
	Cascade *string `yaml:"cascade,omitempty"`
	// SuppressOutputLineRegex is a list of regexes to suppress output lines
	SuppressOutputLineRegex []string `yaml:"suppressOutputLineRegex,omitempty"`
	// DisableAutoDetectedKubeVersionForDiff controls whether auto-detected kubeVersion should be passed
	// to helm diff. When false (default), auto-detected kubeVersion is passed to fix issue #2275.
	// Set to true to only pass explicit kubeVersion from helmfile.yaml, preventing helm-diff from
	// normalizing server-side defaults which could hide real changes (e.g., ipFamilyPolicy, ipFamilies).
	DisableAutoDetectedKubeVersionForDiff *bool `yaml:"disableAutoDetectedKubeVersionForDiff,omitempty"`

	DisableValidation        *bool `yaml:"disableValidation,omitempty"`
	DisableOpenAPIValidation *bool `yaml:"disableOpenAPIValidation,omitempty"`
	// InsecureSkipTLSVerify is true if the TLS verification should be skipped when fetching remote chart
	InsecureSkipTLSVerify bool `yaml:"insecureSkipTLSVerify,omitempty"`
	// PlainHttp is true if the remote charte should be fetched using HTTP and not HTTPS
	PlainHttp bool `yaml:"plainHttp,omitempty"`
	// Wait, if set to true, will wait until all resources are deleted before mark delete command as successful
	DeleteWait bool `yaml:"deleteWait,omitempty"`
	// Timeout is the time in seconds to wait for helmfile delete command (default 300)
	DeleteTimeout int `yaml:"deleteTimeout,omitempty"`
	// SyncReleaseLabels is true if the release labels should be synced with the helmfile labels
	SyncReleaseLabels *bool `yaml:"syncReleaseLabels,omitempty"`
	// TakeOwnership is true if the helmfile should take ownership of the release
	TakeOwnership *bool `yaml:"takeOwnership,omitempty"`
	// ServerSide controls the helm 4 --server-side flag for upgrade. Must be "true", "false", or "auto".
	ServerSide *string `yaml:"serverSide,omitempty"`
	// TrackMode specifies whether to use 'helm' or 'kubedog' for tracking resources
	TrackMode string `yaml:"trackMode,omitempty"`
	// HelmStuckGrace, when > 0, enables the helmfile-side safety-valve
	// helm-killer for releases using --track-mode kubedog. See
	// ReleaseSpec.HelmStuckGrace for semantics.
	HelmStuckGrace int `yaml:"helmStuckGrace,omitempty"`
}

// RepositorySpec that defines values for a helm repo
type RepositorySpec struct {
	Name            string `yaml:"name,omitempty"`
	URL             string `yaml:"url,omitempty"`
	CaFile          string `yaml:"caFile,omitempty"`
	CertFile        string `yaml:"certFile,omitempty"`
	KeyFile         string `yaml:"keyFile,omitempty"`
	Username        string `yaml:"username,omitempty"`
	Password        string `yaml:"password,omitempty"`
	RegistryConfig  string `yaml:"registryConfig,omitempty"`
	Managed         string `yaml:"managed,omitempty"`
	OCI             bool   `yaml:"oci,omitempty"`
	Verify          bool   `yaml:"verify,omitempty"`
	Keyring         string `yaml:"keyring,omitempty"`
	PassCredentials bool   `yaml:"passCredentials,omitempty"`
	SkipTLSVerify   bool   `yaml:"skipTLSVerify,omitempty"`
	PlainHttp       bool   `yaml:"plainHttp,omitempty"`
}

type Inherit struct {
	Template string   `yaml:"template,omitempty"`
	Except   []string `yaml:"except,omitempty"`
}

type Inherits []Inherit

// ReleaseSpec defines the configuration for a Helm release managed by helmfile.
type ReleaseSpec struct {
	// Chart is the name of the chart being installed to create this release
	Chart string `yaml:"chart,omitempty"`

	// ChartPath is the downloaded and modified version of the remote Chart specified by the Chart field.
	// This field is empty when the release is going to use the remote chart as-is, without any modifications(e.g. chartify).
	ChartPath string `yaml:"chartPath,omitempty"`

	// Directory is an alias to Chart which may be of more fit when you want to use a local/remote directory containing
	// K8s manifests or Kustomization as a chart
	Directory string `yaml:"directory,omitempty"`
	// Version is the semver version or version constraint for the chart
	Version string `yaml:"version,omitempty"`
	// Verify enables signature verification on fetched chart.
	// Beware some (or many?) chart repositories and charts don't seem to support it.
	Verify  *bool  `yaml:"verify,omitempty"`
	Keyring string `yaml:"keyring,omitempty"`
	// EnableDNS, when set to true, enable DNS lookups when rendering templates
	EnableDNS *bool `yaml:"enableDNS,omitempty"`
	// Devel, when set to true, use development versions, too. Equivalent to version '>0.0.0-0'
	Devel *bool `yaml:"devel,omitempty"`
	// Wait, if set to true, will wait until all Pods, PVCs, Services, and minimum number of Pods of a Deployment are in a ready state before marking the release as successful
	Wait *bool `yaml:"wait,omitempty"`
	// WaitRetries, if set and --wait enabled, will retry any failed check on resource state, except if HTTP status code < 500 is received, subject to the specified number of retries
	// DEPRECATED: This field is ignored as the --wait-retries flag was removed from Helm. Preserved for backward compatibility.
	WaitRetries *int `yaml:"waitRetries,omitempty"`
	// WaitForJobs, if set and --wait enabled, will wait until all Jobs have been completed before marking the release as successful. It will wait for as long as --timeout
	WaitForJobs *bool `yaml:"waitForJobs,omitempty"`
	// Timeout is the time in seconds to wait for any individual Kubernetes operation (like Jobs for hooks, and waits on pod/pvc/svc/deployment readiness) (default 300)
	Timeout *int `yaml:"timeout,omitempty"`
	// RecreatePods, when set to true, instruct helmfile to perform pods restart for the resource if applicable
	RecreatePods *bool `yaml:"recreatePods,omitempty"`
	// Force, when set to true, forces resource update through delete/recreate if needed
	Force *bool `yaml:"force,omitempty"`
	// Installed, when set to true, `delete --purge` the release
	Installed *bool `yaml:"installed,omitempty"`
	// UpdateStrategy, when set, indicate the strategy to use to update the release
	UpdateStrategy string `yaml:"updateStrategy,omitempty"`
	// Atomic, when set to true, restore previous state in case of a failed install/upgrade attempt
	Atomic *bool `yaml:"atomic,omitempty"`
	// RollbackOnFailure, when set to true, restores previous state on a failed install/upgrade via the
	// Helm 4 --rollback-on-failure flag (the successor to the deprecated --atomic flag). Requires Helm 4 or greater.
	RollbackOnFailure *bool `yaml:"rollbackOnFailure,omitempty"`
	// CleanupOnFail, when set to true, the --cleanup-on-fail helm flag is passed to the upgrade command
	CleanupOnFail *bool `yaml:"cleanupOnFail,omitempty"`
	// ForceConflicts, when set to true, force server-side apply changes against conflicts (Helm 4 only)
	ForceConflicts *bool `yaml:"forceConflicts,omitempty"`
	// HistoryMax, limit the maximum number of revisions saved per release. Use 0 for no limit (default 10)
	HistoryMax *int `yaml:"historyMax,omitempty"`
	// Condition, when set, evaluate the mapping specified in this string to a boolean which decides whether or not to process the release
	Condition string `yaml:"condition,omitempty"`
	// CreateNamespace, when set to true (default), --create-namespace is passed to helm on install
	CreateNamespace *bool `yaml:"createNamespace,omitempty"`
	// ReuseValues, on helm upgrade/diff, reuse values currently set in the release and merge them with the ones defined within helmfile
	ReuseValues *bool `yaml:"reuseValues,omitempty"`

	// DisableOpenAPIValidation is rarely used to bypass OpenAPI validations only that is used for e.g.
	// work-around against broken CRs
	// See also:
	// - https://github.com/helm/helm/pull/6819
	// - https://github.com/roboll/helmfile/issues/1167
	DisableOpenAPIValidation *bool `yaml:"disableOpenAPIValidation,omitempty"`

	// DisableValidation is rarely used to bypass the whole validation of manifests against the Kubernetes cluster
	// so that `helm diff` can be run containing a chart that installs both CRD and CRs on first install.
	// FYI, such diff without `--disable-validation` fails on first install because the K8s cluster doesn't have CRDs registered yet.
	DisableValidation *bool `yaml:"disableValidation,omitempty"`

	// DisableValidationOnInstall disables the K8s API validation while running helm-diff on the release being newly installed on helmfile-apply.
	// It is useful when any release contains custom resources for CRDs that is not yet installed onto the cluster.
	DisableValidationOnInstall *bool `yaml:"disableValidationOnInstall,omitempty"`

	// MissingFileHandler is set to either "Error" or "Warn". "Error" instructs helmfile to fail when unable to find a values or secrets file. When "Warn", it prints the file and continues.
	// The default value for MissingFileHandler is "Error".
	MissingFileHandler *string `yaml:"missingFileHandler,omitempty"`

	// MissingFileHandlerConfig is composed of various settings for the MissingFileHandler
	MissingFileHandlerConfig *MissingFileHandlerConfig `yaml:"missingFileHandlerConfig,omitempty"`

	// Needs is the [KUBECONTEXT/][NS/]NAME representations of releases that this release depends on.
	Needs []string `yaml:"needs,omitempty"`
	// ContinueOnError, when set to true, allows helmfile to keep processing independent releases after this release fails.
	// The default behavior remains fail-fast when the field is absent or false.
	ContinueOnError *bool `yaml:"continueOnError,omitempty"`

	// Hooks is a list of extension points paired with operations, that are executed in specific points of the lifecycle of releases defined in helmfile
	Hooks []event.Hook `yaml:"hooks,omitempty"`

	// UnitTests is a list of test file or directory paths for helm-unittest integration.
	// When specified, `helmfile unittest` will run `helm unittest` with the merged values and these test paths.
	UnitTests []string `yaml:"unitTests,omitempty"`

	// Name is the name of this release
	Name string `yaml:"name,omitempty"`

	// Description is the description for this release that will be passed to helm upgrade with --description flag
	Description     string            `yaml:"description,omitempty"`
	Namespace       string            `yaml:"namespace,omitempty"`
	Labels          map[string]string `yaml:"labels,omitempty"`
	Values          []any             `yaml:"values,omitempty"`
	Secrets         []any             `yaml:"secrets,omitempty"`
	SetValues       []SetValue        `yaml:"set,omitempty"`
	SetStringValues []SetValue        `yaml:"setString,omitempty"`
	duration        time.Duration

	ValuesTemplate    []any      `yaml:"valuesTemplate,omitempty"`
	SetValuesTemplate []SetValue `yaml:"setTemplate,omitempty"`

	// Capabilities.APIVersions
	ApiVersions []string `yaml:"apiVersions,omitempty"`

	// Capabilities.KubeVersion
	KubeVersion string `yaml:"kubeVersion,omitempty"`

	// The 'env' section is not really necessary any longer, as 'set' would now provide the same functionality
	EnvValues []SetValue `yaml:"env,omitempty"`

	ValuesPathPrefix string `yaml:"valuesPathPrefix,omitempty"`

	KubeContext string `yaml:"kubeContext,omitempty"`

	// InsecureSkipTLSVerify is true if the TLS verification should be skipped when fetching remote chart.
	InsecureSkipTLSVerify bool `yaml:"insecureSkipTLSVerify,omitempty"`

	// PlainHttp is true if the remote charte should be fetched using HTTP and not HTTPS
	PlainHttp bool `yaml:"plainHttp,omitempty"`

	// These values are used in templating
	VerifyTemplate    *string `yaml:"verifyTemplate,omitempty"`
	WaitTemplate      *string `yaml:"waitTemplate,omitempty"`
	InstalledTemplate *string `yaml:"installedTemplate,omitempty"`
	ConditionTemplate *string `yaml:"conditionTemplate,omitempty"`

	// These settings requires helm-x integration to work
	Dependencies          []Dependency `yaml:"dependencies,omitempty"`
	JSONPatches           []any        `yaml:"jsonPatches,omitempty"`
	StrategicMergePatches []any        `yaml:"strategicMergePatches,omitempty"`

	// Transformers is the list of Kustomize transformers
	//
	// Each item can be a path to a YAML or go template file, or an embedded transformer declaration as a YAML hash.
	// It's often used to add common labels and annotations to your resources.
	// See https://github.com/kubernetes-sigs/kustomize/blob/master/examples/configureBuiltinPlugin.md#configuring-the-builtin-plugins-instead for more information.
	Transformers []any    `yaml:"transformers,omitempty"`
	Adopt        []string `yaml:"adopt,omitempty"`

	//version of the chart that has really been installed cause desired version may be fuzzy (~2.0.0)
	installedVersion string

	// ForceGoGetter forces the use of go-getter for fetching remote directory as maniefsts/chart/kustomization
	// by parsing the url from `chart` field of the release.
	// This is handy when getting the go-getter url parsing error when it doesn't work as expected.
	// Without this, any error in url parsing result in silently falling-back to normal process of treating `chart:` as the regular
	// helm chart name.
	ForceGoGetter bool `yaml:"forceGoGetter,omitempty"`

	// ForceNamespace is an experimental feature to set metadata.namespace in every K8s resource rendered by the chart,
	// regardless of the template, even when it doesn't have `namespace: {{ .Namespace | quote }}`.
	// This is only needed when you can't FIX your chart to have `namespace: {{ .Namespace }}` AND you're using `helmfile template`.
	// In standard use-cases, `Namespace` should be sufficient.
	// Use this only when you know what you want to do!
	ForceNamespace string `yaml:"forceNamespace,omitempty"`

	// SkipDeps disables running `helm dependency up` and `helm dependency build` on this release's chart.
	// This is relevant only when your release uses a local chart or a directory containing K8s manifests or a Kustomization
	// as a Helm chart.
	SkipDeps *bool `yaml:"skipDeps,omitempty"`

	// SkipRefresh disables running `helm dependency up`
	SkipRefresh *bool `yaml:"skipRefresh,omitempty"`

	// ResolveOCIVersions overrides helmDefaults.resolveOCIVersions for this release.
	// See HelmSpec.ResolveOCIVersions for details.
	ResolveOCIVersions *bool `yaml:"resolveOCIVersions,omitempty"`

	// Propagate '--post-renderer' to helmv3 template and helm install
	PostRenderer *string `yaml:"postRenderer,omitempty"`

	// Propagate '--skip-schema-validation' to helmv3 template and helm install
	SkipSchemaValidation *bool `yaml:"skipSchemaValidation,omitempty"`

	// Propagate '--post-renderer-args' to helmv3 template and helm install
	PostRendererArgs []string `yaml:"postRendererArgs,omitempty"`

	// Cascade '--cascade' to helmv3 delete, available values: background, foreground, or orphan, default: background
	Cascade *string `yaml:"cascade,omitempty"`

	// SuppressOutputLineRegex is a list of regexes to suppress output lines
	SuppressOutputLineRegex []string `yaml:"suppressOutputLineRegex,omitempty"`
	// DisableAutoDetectedKubeVersionForDiff controls whether auto-detected kubeVersion should be passed
	// to helm diff for this release. See HelmSpec.DisableAutoDetectedKubeVersionForDiff for details.
	DisableAutoDetectedKubeVersionForDiff *bool `yaml:"disableAutoDetectedKubeVersionForDiff,omitempty"`

	// Inherit is used to inherit a release template from a release or another release template
	Inherit Inherits `yaml:"inherit,omitempty"`

	// SuppressDiff skip the helm diff output. Useful for charts which produces large not helpful diff.
	SuppressDiff *bool `yaml:"suppressDiff,omitempty"`

	// --wait flag for destroy/delete, if set to true, will wait until all resources are deleted before mark delete command as successful
	DeleteWait *bool `yaml:"deleteWait,omitempty"`
	// Timeout is the time in seconds to wait for helmfile delete command (default 300)
	DeleteTimeout *int `yaml:"deleteTimeout,omitempty"`
	// SyncReleaseLabels is true if the release labels should be synced with the helmfile labels
	SyncReleaseLabels *bool `yaml:"syncReleaseLabels,omitempty"`
	// TakeOwnership is true if release should take ownership of resources
	TakeOwnership *bool `yaml:"takeOwnership,omitempty"`
	// ServerSide controls the helm 4 --server-side flag for this release. Must be "true", "false", or "auto".
	ServerSide *string `yaml:"serverSide,omitempty"`
	// TrackMode specifies whether to use 'helm' or 'kubedog' for tracking resources
	TrackMode string `yaml:"trackMode,omitempty"`
	// TrackTimeout specifies timeout for kubedog tracking (in seconds)
	TrackTimeout *int `yaml:"trackTimeout,omitempty"`
	// TrackLogs enables log streaming with kubedog
	TrackLogs *bool `yaml:"trackLogs,omitempty"`
	// TrackLogsInterval specifies how often captured logs are printed. The minimum is 1s.
	TrackLogsInterval *time.Duration `yaml:"trackLogsInterval,omitempty"`
	// TrackLogsUntilReady stops pod log streaming when each pod becomes ready. Requires TrackLogs.
	TrackLogsUntilReady *bool `yaml:"trackLogsUntilReady,omitempty"`
	// TrackFailedLogs streams logs only for pods that enter a failed state
	// (CrashLoopBackOff, Error, etc.). Pods that succeed produce no output.
	// Has no effect when TrackLogs is true (TrackLogs wins).
	TrackFailedLogs *bool `yaml:"trackFailedLogs,omitempty"`
	// HelmStuckGrace, when > 0, enables the safety-valve helm-killer for
	// kubedog tracking: if the cluster confirms every tracked resource has
	// converged but the helm subprocess is still running, helmfile waits
	// this many seconds before sending SIGINT to helm. Targets the helm v4
	// hook waiter wedge that --track-timeout would otherwise resolve only
	// after hours. Zero (or absent) disables the killer.
	HelmStuckGrace *int `yaml:"helmStuckGrace,omitempty"`
	// TrackKinds is a whitelist of resource kinds to track
	TrackKinds []string `yaml:"trackKinds,omitempty"`
	// SkipKinds is a blacklist of resource kinds to skip tracking
	SkipKinds []string `yaml:"skipKinds,omitempty"`
	// TrackResources is a whitelist of specific resources to track
	TrackResources []TrackResourceSpec `yaml:"trackResources,omitempty"`
	// KubedogQPS specifies the QPS (queries per second) for kubedog kubernetes client
	KubedogQPS *float32 `yaml:"kubedogQPS,omitempty"`
	// KubedogBurst specifies the burst for kubedog kubernetes client
	KubedogBurst *int `yaml:"kubedogBurst,omitempty"`
	// TrackFailOnError controls whether kubedog tracking failures cause a non-zero exit code
	TrackFailOnError *bool `yaml:"trackFailOnError,omitempty"`
}

// TrackResourceSpec specifies a resource to track
type TrackResourceSpec struct {
	Kind      string `yaml:"kind,omitempty"`
	Name      string `yaml:"name,omitempty"`
	Namespace string `yaml:"namespace,omitempty"`
}

func (r *Inherits) UnmarshalYAML(unmarshal func(any) error) error {
	var v0151 []Inherit
	if err := unmarshal(&v0151); err != nil {
		var v0150 Inherit
		if err := unmarshal(&v0150); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "releases[].inherit of map(%+v) has been deprecated and will be removed in v0.152.0. Wrap it into an array: %v\n", v0150, err)
		*r = []Inherit{v0150}
		return nil
	}
	*r = v0151
	return nil
}

type DefaultInherits []string

func (r *DefaultInherits) UnmarshalYAML(unmarshal func(any) error) error {
	var list []string
	if err := unmarshal(&list); err == nil {
		*r = normalizeDefaultInherits(list)
		return nil
	}

	var single string
	if err := unmarshal(&single); err != nil {
		return err
	}
	*r = normalizeDefaultInherits([]string{single})
	return nil
}

// normalizeDefaultInherits trims names, drops empty entries, and returns nil for an empty result.
func normalizeDefaultInherits(in []string) []string {
	if len(in) == 0 {
		return nil
	}

	out := make([]string, 0, len(in))
	for _, name := range in {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out = append(out, name)
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

// ChartPathOrName returns ChartPath if it is non-empty, and returns Chart otherwise.
// This is useful to redirect helm commands like `helm template`, `helm dependency update`, `helm diff`, and `helm upgrade --install` to
// our modified version of the chart, in case the user configured Helmfile to do modify the chart before being passed to Helm.
func (r ReleaseSpec) ChartPathOrName() string {
	if r.ChartPath != "" {
		return r.ChartPath
	}
	return r.Chart
}

type Release struct {
	ReleaseSpec

	Filtered bool
}

// SetValue are the key values to set on a helm release
type SetValue struct {
	Name string `yaml:"name,omitempty"`
	// Value is nil if it is omitted or null, so that an explicit empty string can be passed to helm
	Value  *string `yaml:"value,omitempty"`
	File   string  `yaml:"file,omitempty"`
	Values []any   `yaml:"values,omitempty"`
}

// AffectedReleases hold the list of released that where updated, deleted, or in error
type AffectedReleases struct {
	Upgraded     []*ReleaseSpec
	Reinstalled  []*ReleaseSpec
	Deleted      []*ReleaseSpec
	Failed       []*ReleaseSpec
	DeleteFailed []*ReleaseSpec
}

// DefaultEnv is the default environment to use for helm commands
const DefaultEnv = "default"

// MissingFileHandlerError is the error returned when a file is missing
const MissingFileHandlerError = "Error"

// MissingFileHandlerInfo is the info returned when a file is missing
const MissingFileHandlerInfo = "Info"

// MissingFileHandlerWarn is the warning returned when a file is missing
const MissingFileHandlerWarn = "Warn"

// MissingFileHandlerDebug is the debug returned when a file is missing
const MissingFileHandlerDebug = "Debug"

var DefaultFetchOutputDirTemplate = filepath.Join(
	"{{ .OutputDir }}{{ if .Release.Namespace }}",
	"{{ .Release.Namespace }}{{ end }}{{ if .Release.KubeContext }}",
	"{{ .Release.KubeContext }}{{ end }}",
	"{{ .Release.Name }}",
	"{{ .ChartName }}",
	"{{ or .Release.Version \"latest\" }}",
)

func (st *HelmState) reformat(spec *ReleaseSpec) []string {
	var needs []string
	releaseInstalledInfo := make(map[string]bool)
	for _, r := range st.OrginReleases {
		kubecontext := r.KubeContext
		namespace := r.Namespace

		if st.OverrideKubeContext != "" {
			kubecontext = st.OverrideKubeContext
		}
		if st.OverrideNamespace != "" {
			namespace = st.OverrideNamespace
		}

		releaseInstalledInfo[fmt.Sprintf("%s/%s/%s", kubecontext, namespace, r.Name)] = r.Desired()
	}

	// Since the representation differs between needs and id,
	// correct it by prepending Namespace and KubeContext.
	for i := 0; i < len(spec.Needs); i++ {
		n := spec.Needs[i]

		var kubecontext, ns, name string

		components := strings.Split(n, "/")

		name = components[len(components)-1]

		if len(components) > 1 {
			ns = components[len(components)-2]
		} else {
			ns = spec.Namespace
		}

		if len(components) > 2 {
			// Join all ID components except last 2 (namespace and name) into kubecontext.
			// Should be safe because resource names do not contain slashes.
			kubecontext = strings.Join(components[:len(components)-2], "/")
		} else {
			kubecontext = spec.KubeContext
		}

		// The overrides apply to every release, including the needed one.
		if st.OverrideKubeContext != "" {
			kubecontext = st.OverrideKubeContext
		}
		if st.OverrideNamespace != "" {
			ns = st.OverrideNamespace
		}

		if spec.Desired() && !releaseInstalledInfo[fmt.Sprintf("%s/%s/%s", kubecontext, ns, name)] {
			st.logger.Warnf("WARNING: %s", fmt.Sprintf("release %s needs %s, but %s is not installed due to installed: false. Either mark %s as installed or remove %s from %s's needs", spec.Name, name, name, name, name, spec.Name))
		}

		var componentsAfterOverride []string

		if kubecontext != "" {
			componentsAfterOverride = append(componentsAfterOverride, kubecontext)
		}

		// This is intentionally `kubecontext != "" || ns != ""`, but "ns != ""
		// To avoid conflating kubecontext=,namespace=foo,name=bar and kubecontext=foo,namespace=,name=bar
		// as they are both `foo/bar`, we explicitly differentiate each with `foo//bar` and `foo/bar`.
		// Note that `foo//bar` is not always a equivalent to `foo/default/bar` as the default namespace is dependent on
		// the user's kubeconfig.
		if kubecontext != "" || ns != "" {
			componentsAfterOverride = append(componentsAfterOverride, ns)
		}

		componentsAfterOverride = append(componentsAfterOverride, name)

		// Different needs can become the same release ID once overridden.
		if id := strings.Join(componentsAfterOverride, "/"); !slices.Contains(needs, id) {
			needs = append(needs, id)
		}
	}
	return needs
}

func (st *HelmState) ApplyOverrides(spec *ReleaseSpec) {
	if st.OverrideKubeContext != "" {
		spec.KubeContext = st.OverrideKubeContext
	}
	if st.OverrideNamespace != "" {
		spec.Namespace = st.OverrideNamespace
	}

	spec.Needs = st.reformat(spec)
}

type RepoUpdater interface {
	IsHelm3() bool
	IsHelm4() bool
	AddRepo(name, repository, cafile, certfile, keyfile, username, password string, managed string, passCredentials, skipTLSVerify bool) error
	UpdateRepo() error
	RegistryLogin(name, username, password, caFile, certFile, keyFile string, skipTLSVerify bool) error
}

// SyncOption configures SyncRepos behavior.
type SyncOption func(*syncConfig)

type syncConfig struct {
	ociOnly bool
}

// WithOCIOnly limits repo processing to OCI registries (helm registry login),
// skipping classic repo add/update. This allows callers that skip classic repos
// to still authenticate with OCI registries before chart pulls (issue #1847).
func WithOCIOnly() SyncOption {
	return func(c *syncConfig) {
		c.ociOnly = true
	}
}

func (st *HelmState) SyncRepos(helm RepoUpdater, shouldSkip map[string]bool, opts ...SyncOption) ([]string, error) {
	cfg := syncConfig{}
	for _, o := range opts {
		o(&cfg)
	}

	var updated []string

	for _, repo := range st.Repositories {
		if shouldSkip[repo.Name] {
			continue
		}
		if cfg.ociOnly && !repo.OCI {
			continue
		}
		username, password := gatherUsernamePassword(repo.Name, repo.Username, repo.Password)
		var err error
		if repo.OCI {
			// For OCI registries, we only need the registry host for login, not the full URL with chart path.
			// e.g., "123456789012.dkr.ecr.us-east-1.amazonaws.com/charts" -> "123456789012.dkr.ecr.us-east-1.amazonaws.com"
			registryHost := extractRegistryHost(repo.URL)
			err = helm.RegistryLogin(registryHost, username, password, repo.CaFile, repo.CertFile, repo.KeyFile, repo.SkipTLSVerify)
		} else {
			err = helm.AddRepo(repo.Name, repo.URL, repo.CaFile, repo.CertFile, repo.KeyFile, username, password, repo.Managed, repo.PassCredentials, repo.SkipTLSVerify)
		}

		if err != nil {
			return nil, err
		}

		updated = append(updated, repo.Name)
	}

	return updated, nil
}

func gatherUsernamePassword(repoName string, username string, password string) (string, string) {
	var user, pass string

	replacedRepoName := strings.ToUpper(strings.ReplaceAll(repoName, "-", "_"))
	if username != "" {
		user = username
	} else if u := os.Getenv(fmt.Sprintf("%s_USERNAME", replacedRepoName)); u != "" {
		user = u
	}

	if password != "" {
		pass = password
	} else if p := os.Getenv(fmt.Sprintf("%s_PASSWORD", replacedRepoName)); p != "" {
		pass = p
	}

	return user, pass
}

// extractRegistryHost extracts just the registry host from an OCI repository URL.
// For "helm registry login", we only need the registry host, not the full path including chart location.
// Examples:
//   - "123456789012.dkr.ecr.us-west-2.amazonaws.com/charts" -> "123456789012.dkr.ecr.us-west-2.amazonaws.com"
//   - "ghcr.io/deliveryhero/helm-charts" -> "ghcr.io"
//   - "registry.example.com:5000/charts" -> "registry.example.com:5000"
//
// Note: This function does not handle URLs with query parameters or fragments, as these
// are not typically used in OCI registry URLs.
func extractRegistryHost(url string) string {
	// Remove any protocol prefix if present
	url = strings.TrimPrefix(url, "oci://")
	url = strings.TrimPrefix(url, "https://")
	url = strings.TrimPrefix(url, "http://")

	// Find the first slash that separates the host from the path
	if idx := strings.Index(url, "/"); idx != -1 {
		return url[:idx]
	}
	// No path, return as-is
	return url
}

type syncResult struct {
	errors []*ReleaseError
}

type syncPrepareResult struct {
	release *ReleaseSpec
	flags   []string
	errors  []*ReleaseError
	files   []string
}

// SyncReleases wrapper for executing helm upgrade on the releases
func (st *HelmState) prepareSyncReleases(helm helmexec.Interface, additionalValues []string, concurrency int, opt ...SyncOpt) ([]syncPrepareResult, []error) {
	opts := &SyncOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	releases := []*ReleaseSpec{}
	for i := range st.Releases {
		releases = append(releases, &st.Releases[i])
	}

	numReleases := len(releases)
	jobs := make(chan *ReleaseSpec, numReleases)
	results := make(chan syncPrepareResult, numReleases)

	res := []syncPrepareResult{}
	errs := []error{}

	mut := sync.Mutex{}

	st.scatterGather(
		concurrency,
		numReleases,
		func() {
			for i := range numReleases {
				jobs <- releases[i]
			}
			close(jobs)
		},
		func(workerIndex int) {
			for release := range jobs {
				errs := []*ReleaseError{}
				st.ApplyOverrides(release)

				// If `installed: false`, the only potential operation on this release would be uninstalling.
				// We skip generating values files in that case, because for an uninstall with `helm delete`, we don't need to those.
				// The values files are for `helm upgrade -f values.yaml` calls that happens when the release has `installed: true`.
				// This logic addresses:
				// - https://github.com/roboll/helmfile/issues/519
				// - https://github.com/roboll/helmfile/issues/616
				if !release.Desired() {
					results <- syncPrepareResult{release: release, flags: []string{}, errors: []*ReleaseError{}}
					continue
				}

				// TODO We need a long-term fix for this :)
				// See https://github.com/roboll/helmfile/issues/737
				mut.Lock()
				flags, files, flagsErr := st.flagsForUpgrade(helm, release, workerIndex, opts)
				mut.Unlock()
				if flagsErr != nil {
					results <- syncPrepareResult{errors: []*ReleaseError{newReleaseFailedError(release, flagsErr)}, files: files}
					continue
				}

				for _, value := range additionalValues {
					valfile, err := filepath.Abs(value)
					if err != nil {
						errs = append(errs, newReleaseFailedError(release, err))
					}

					ok, err := st.fs.FileExists(valfile)
					if err != nil {
						errs = append(errs, newReleaseFailedError(release, err))
					} else if !ok {
						errs = append(errs, newReleaseFailedError(release, fmt.Errorf("file does not exist: %s", valfile)))
					}
					flags = append(flags, "--values", valfile)
				}

				if opts.Set != nil {
					for _, s := range opts.Set {
						flags = append(flags, "--set", s)
					}
				}

				if st.HelmDefaults.SkipCRDs || opts.SkipCRDs {
					flags = append(flags, "--skip-crds")
				}

				flags = st.appendValuesControlModeFlag(flags, opts.ReuseValues, opts.ResetValues, release)

				if len(errs) > 0 {
					results <- syncPrepareResult{errors: errs, files: files}
					continue
				}

				results <- syncPrepareResult{release: release, flags: flags, errors: []*ReleaseError{}, files: files}
			}
		},
		func() {
			for i := 0; i < numReleases; {
				r := <-results
				for _, e := range r.errors {
					errs = append(errs, e)
				}
				res = append(res, r)
				i++
			}
		},
	)

	return res, errs
}

// isReleaseInstalled reports whether the release exists in the cluster, and
// whether it is in the "deployed" state. apply uses the second value to force
// an upgrade for releases that exist but never reached "deployed" (e.g.
// failed or pending), so that an unchanged helm-diff does not silently skip
// them. The `helm status` existence-check path cannot distinguish states, so
// it conservatively reports deployed=true to preserve its historical
// skip-on-no-change behavior.
func (st *HelmState) isReleaseInstalled(context helmexec.HelmContext, helm helmexec.Interface, release ReleaseSpec) (bool, bool, error) {
	installed, deployed, _, err := st.releaseInstallState(context, helm, release)
	return installed, deployed, err
}

// releaseInstallState reports whether the release exists, whether it is in the
// "deployed" status, and the chart of its latest revision ("<name>-<version>").
// The chart is empty when the release is not found or when existence is
// checked with `helm status`.
func (st *HelmState) releaseInstallState(context helmexec.HelmContext, helm helmexec.Interface, release ReleaseSpec) (bool, bool, string, error) {
	if os.Getenv(envvar.UseHelmStatusToCheckReleaseExistence) != "" {
		st.logger.Debugf("Checking release existence using `helm status` for release %s", release.Name)

		flags := st.kubeConnectionFlags(&release)
		if release.Namespace != "" {
			flags = append(flags, "--namespace", release.Namespace)
		}
		err := helm.ReleaseStatus(context, release.Name, flags...)
		if err != nil && strings.Contains(err.Error(), "Error: release: not found") {
			return false, false, "", nil
		}
		return true, true, "", err
	}

	out, err := st.listReleases(context, helm, &release)
	if err != nil {
		return false, false, "", err
	}
	if out.Status == "" {
		return false, false, "", nil
	}
	return true, out.Status == "deployed", out.Chart, nil
}

// DetectReleasesToBeDeletedForDiffSummary is like DetectReleasesToBeDeletedForSync,
// but it checks every release even when one check fails, returns one
// ReleaseError per failed check, and records what it finds in summary.
func (st *HelmState) DetectReleasesToBeDeletedForDiffSummary(helm helmexec.Interface, releases []ReleaseSpec, summary *DiffSummary) ([]ReleaseSpec, []error) {
	deleted := []ReleaseSpec{}
	var errs []error
	for i := range releases {
		release := releases[i]
		if release.Desired() {
			continue
		}

		installed, _, chart, err := st.releaseInstallState(st.createHelmContext(&release, 0), helm, release)
		if err != nil {
			relErr := newReleaseFailedError(&release, err)
			summary.recordError(&release, relErr)
			errs = append(errs, relErr)
			continue
		}
		summary.recordInstallState(&release, installed, chart)
		if installed {
			summary.recordToBeDeleted(&release)
			deleted = append(deleted, release)
		}
	}
	return deleted, errs
}

func (st *HelmState) DetectReleasesToBeDeletedForSync(helm helmexec.Interface, releases []ReleaseSpec) ([]ReleaseSpec, error) {
	deleted := []ReleaseSpec{}
	checked := make(map[string]bool)

	for i := range releases {
		release := releases[i]

		if !release.Desired() {
			id := ReleaseToID(&release)
			if checked[id] {
				continue
			}
			checked[id] = true

			installed, _, err := st.isReleaseInstalled(st.createHelmContext(&release, 0), helm, release)
			if err != nil {
				return nil, err
			}
			if installed {
				// Otherwise `release` messed up(https://github.com/roboll/helmfile/issues/554)
				r := release
				deleted = append(deleted, r)
			}
		}
	}
	return deleted, nil
}

func (st *HelmState) DetectReleasesToBeDeleted(helm helmexec.Interface, releases []ReleaseSpec) ([]ReleaseSpec, error) {
	detected := []ReleaseSpec{}
	for i := range releases {
		release := releases[i]

		installed, _, err := st.isReleaseInstalled(st.createHelmContext(&release, 0), helm, release)
		if err != nil {
			return nil, err
		} else if installed {
			// Otherwise `release` messed up(https://github.com/roboll/helmfile/issues/554)
			r := release
			detected = append(detected, r)
		}
	}
	return detected, nil
}

type SyncOpts struct {
	Set                  []string
	SkipCleanup          bool
	SkipCRDs             bool
	Wait                 bool
	WaitRetries          int
	WaitForJobs          bool
	Timeout              int
	SyncReleaseLabels    bool
	ReuseValues          bool
	ResetValues          bool
	PostRenderer         string
	SkipSchemaValidation bool
	PostRendererArgs     []string
	SyncArgs             string
	HideNotes            bool
	TakeOwnership        bool
	ServerSide           string
	TrackMode            string
	TrackTimeout         int
	TrackLogs            bool
	TrackLogsUntilReady  bool
	TrackFailedLogs      bool
	TrackLogsInterval    time.Duration
	HelmStuckGrace       int
	TrackFailOnError     bool
	Description          string
	Color                bool
	NoColor              bool
}

type SyncOpt interface{ Apply(*SyncOpts) }

func (o *SyncOpts) Apply(opts *SyncOpts) {
	*opts = *o
}

func ReleaseToID(r *ReleaseSpec) string {
	var id string

	kc := r.KubeContext
	if kc != "" {
		id += kc + "/"
	}

	ns := r.Namespace

	if ns != "" {
		id += ns + "/"
	}

	if kc != "" {
		if ns == "" {
			// This is intentional to avoid conflating kc=,ns=foo,name=bar and kc=foo,ns=,name=bar.
			// Before https://github.com/roboll/helmfile/pull/1823 they were both `foo/bar` which turned out to break `needs` in many ways.
			//
			// We now explicitly differentiate each with `foo//bar` and `foo/bar`.
			// Note that `foo//bar` is not always a equivalent to `foo/default/bar` as the default namespace is dependent on
			// the user's kubeconfig.
			// That's why we use `foo//bar` even if it looked unintuitive.
			id += "/"
		}
	}

	id += r.Name

	return id
}

func (st *HelmState) appendDeleteWaitFlags(args []string, release *ReleaseSpec) []string {
	if release.DeleteWait != nil && *release.DeleteWait || release.DeleteWait == nil && st.HelmDefaults.DeleteWait {
		args = append(args, "--wait")
		timeout := st.HelmDefaults.DeleteTimeout
		if release.DeleteTimeout != nil {
			timeout = *release.DeleteTimeout
		}
		if timeout != 0 {
			duration := strconv.Itoa(timeout)
			duration += "s"
			args = append(args, "--timeout", duration)
		}
	}
	return args
}

// DeleteReleasesForSync deletes releases that are marked for deletion
func (st *HelmState) DeleteReleasesForSync(affectedReleases *AffectedReleases, helm helmexec.Interface, workerLimit int, cascade string) []error {
	errs := []error{}

	releases := st.Releases

	jobQueue := make(chan *ReleaseSpec, len(releases))
	results := make(chan syncResult, len(releases))
	if workerLimit == 0 {
		workerLimit = len(releases)
	}

	m := new(sync.Mutex)

	st.scatterGather(
		workerLimit,
		len(releases),
		func() {
			for i := range releases {
				jobQueue <- &releases[i]
			}
			close(jobQueue)
		},
		func(workerIndex int) {
			for release := range jobQueue {
				var relErr *ReleaseError
				itemStart := time.Now()
				relCtx, relSpan := st.startReleaseSpan("delete", release)
				context := st.createHelmContext(release, workerIndex)
				context.Ctx = relCtx

				if _, err := st.triggerPresyncEvent(release, "sync", relCtx); err != nil {
					relErr = newReleaseFailedError(release, err)
				} else {
					var args []string
					if release.Namespace != "" {
						args = append(args, "--namespace", release.Namespace)
					}
					args = st.appendDeleteWaitFlags(args, release)
					args = st.appendConnectionFlags(args, release)
					deletionFlags := st.appendCascadeFlags(args, helm, release, cascade)

					m.Lock()
					start := time.Now()
					if _, err := st.triggerReleaseEvent("preuninstall", nil, release, "sync", context.Ctx); err != nil {
						affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
						relErr = newReleaseFailedError(release, err)
					} else if err := helm.DeleteRelease(context, release.Name, deletionFlags...); err != nil {
						affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
						relErr = newReleaseFailedError(release, err)
					} else if _, err := st.triggerReleaseEvent("postuninstall", nil, release, "sync", context.Ctx); err != nil {
						affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
						relErr = newReleaseFailedError(release, err)
					} else {
						affectedReleases.Deleted = append(affectedReleases.Deleted, release)
					}
					release.duration = time.Since(start)
					m.Unlock()
				}

				if _, err := st.triggerPostsyncEvent(release, relErr, "sync", relCtx); err != nil {
					st.logger.Warnf("warn: %v\n", err)
				}

				if _, err := st.TriggerCleanupEvent(release, "sync", relCtx); err != nil {
					st.logger.Warnf("warn: %v\n", err)
				}

				endReleaseSpan(relSpan, "delete", release, itemStart, releaseErrAsError(relErr))

				if relErr == nil {
					results <- syncResult{}
				} else {
					results <- syncResult{errors: []*ReleaseError{relErr}}
				}
			}
		},
		func() {
			for i := 0; i < len(releases); {
				res := <-results
				if len(res.errors) > 0 {
					for _, e := range res.errors {
						errs = append(errs, e)
					}
				}
				i++
			}
		},
	)
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// SyncReleases wrapper for executing helm upgrade on the releases
func (st *HelmState) SyncReleases(affectedReleases *AffectedReleases, helm helmexec.Interface, additionalValues []string, workerLimit int, opt ...SyncOpt) []error {
	opts := &SyncOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	preps, prepErrs := st.prepareSyncReleases(helm, additionalValues, workerLimit, opts)

	if !opts.SkipCleanup {
		defer func() {
			for _, p := range preps {
				st.removeFiles(p.files)
			}
		}()
	}

	if len(prepErrs) > 0 {
		return prepErrs
	}

	errs := []error{}
	jobQueue := make(chan *syncPrepareResult, len(preps))
	results := make(chan syncResult, len(preps))
	if workerLimit == 0 {
		workerLimit = len(preps)
	}

	m := new(sync.Mutex)

	st.scatterGather(
		workerLimit,
		len(preps),
		func() {
			for i := range preps {
				jobQueue <- &preps[i]
			}
			close(jobQueue)
		},
		func(workerIndex int) {
			for prep := range jobQueue {
				release := prep.release
				flags := prep.flags
				// Use ChartPath directly if already set (normalized during chart preparation),
				// otherwise normalize the original chart name.
				chart := release.ChartPathOrName()
				if release.ChartPath == "" {
					chart = normalizeChart(st.basePath, chart)
				}
				var relErr *ReleaseError
				relCtx, relSpan := st.startReleaseSpan("sync", release)
				context := st.createHelmContext(release, workerIndex)
				context.Ctx = relCtx

				start := time.Now()
				if _, err := st.triggerPresyncEvent(release, "sync", relCtx); err != nil {
					relErr = newReleaseFailedError(release, err)
				} else if !release.Desired() {
					relErr = st.syncUninstallRelease(affectedReleases, helm, context, release, m)
				} else if release.UpdateStrategy == UpdateStrategyReinstallIfForbidden {
					relErr = st.performSyncOrReinstallOfRelease(affectedReleases, helm, context, release, chart, m, flags...)
					if relErr == nil {
						relErr = st.trackReleaseIfEnabled(st.releaseCancelContext(), release, helm, opts)
					}
				} else {
					trackHandle, trackStarted := st.startBackgroundKubedogTracking(st.releaseCancelContext(), release, helm, opts)
					// trackHandle.Helm is a logger-scoped helm clone that
					// captures output to an in-memory buffer while tracking is
					// active. When tracking isn't running it's the original
					// helm — either path is safe to call directly.
					releaseHelm := trackHandle.Helm
					helmErr := st.withChartOperationLock(release, chart, func() error {
						return releaseHelm.SyncRelease(context, release.Name, chart, release.Namespace, flags...)
					})
					if helmErr != nil && trackStarted && trackHandle.WasHelmKilled() {
						// The kubedog safety valve sent SIGINT to helm because
						// the cluster confirmed convergence while helm was
						// wedged on its hook waiter. Treat the resulting helm
						// error as success and proceed via the post-helm-done
						// path.
						helmErr = nil
					}
					if helmErr != nil {
						if trackStarted {
							trackHandle.Cancel()
							_ = trackHandle.Wait()
						} else {
							trackHandle.FlushBufferedHelmOutput()
						}
						m.Lock()
						affectedReleases.Failed = append(affectedReleases.Failed, release)
						m.Unlock()
						relErr = newReleaseFailedError(release, helmErr)
					} else {
						if trackStarted {
							trackHandle.NotifyHelmDone()
						}
						m.Lock()
						affectedReleases.Upgraded = append(affectedReleases.Upgraded, release)
						m.Unlock()
						// Skip the deployed-version probe when helm was killed
						// by the safety valve — releaseHelm's context is now
						// canceled so the probe would just fail noisily, and
						// the release secret is likely in pending-install
						// state anyway.
						if !(trackStarted && trackHandle.WasHelmKilled()) {
							installedVersion, err := st.getDeployedVersion(context, releaseHelm, release)
							if err != nil { // err is not really impacting so just log it
								st.logger.Debugf("getting deployed release version failed: %v", err)
							} else {
								release.installedVersion = installedVersion
							}
						}

						var trackErr *ReleaseError
						if trackStarted {
							trackErr = trackHandle.Wait()
						} else {
							trackErr = st.trackReleaseIfEnabled(st.releaseCancelContext(), release, helm, opts)
						}
						if trackErr != nil {
							m.Lock()
							affectedReleases.Failed = append(affectedReleases.Failed, release)
							m.Unlock()
							relErr = trackErr
						}
					}
				}

				if _, err := st.triggerPostsyncEvent(release, relErr, "sync", relCtx); err != nil {
					if relErr == nil {
						relErr = newReleaseFailedError(release, err)
					} else {
						st.logger.Warnf("warn: %v\n", err)
					}
				}

				if _, err := st.TriggerCleanupEvent(release, "sync", relCtx); err != nil {
					if relErr == nil {
						relErr = newReleaseFailedError(release, err)
					} else {
						st.logger.Warnf("warn: %v\n", err)
					}
				}
				release.duration = time.Since(start)

				endReleaseSpan(relSpan, "sync", release, start, releaseErrAsError(relErr))

				if relErr == nil {
					results <- syncResult{}
				} else {
					results <- syncResult{errors: []*ReleaseError{relErr}}
				}
			}
		},
		func() {
			for i := 0; i < len(preps); {
				res := <-results
				if len(res.errors) > 0 {
					for _, e := range res.errors {
						errs = append(errs, e)
					}
				}
				i++
			}
		},
	)
	if len(errs) > 0 {
		return errs
	}
	return nil
}

func (st *HelmState) syncUninstallRelease(affectedReleases *AffectedReleases, helm helmexec.Interface, context helmexec.HelmContext, release *ReleaseSpec, m *sync.Mutex) *ReleaseError {
	var relErr *ReleaseError
	installed, _, err := st.isReleaseInstalled(context, helm, *release)
	if err != nil {
		relErr = newReleaseFailedError(release, err)
	} else if installed {
		var args []string
		deletionFlags := st.appendConnectionFlags(args, release)
		m.Lock()
		if _, err := st.triggerReleaseEvent("preuninstall", nil, release, "sync", context.Ctx); err != nil {
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
			relErr = newReleaseFailedError(release, err)
		} else if err := helm.DeleteRelease(context, release.Name, deletionFlags...); err != nil {
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
			relErr = newReleaseFailedError(release, err)
		} else if _, err := st.triggerReleaseEvent("postuninstall", nil, release, "sync", context.Ctx); err != nil {
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, release)
			relErr = newReleaseFailedError(release, err)
		} else {
			affectedReleases.Deleted = append(affectedReleases.Deleted, release)
		}
		m.Unlock()
	}
	return relErr
}

func (st *HelmState) performSyncOrReinstallOfRelease(affectedReleases *AffectedReleases, helm helmexec.Interface, context helmexec.HelmContext, release *ReleaseSpec, chart string, m *sync.Mutex, flags ...string) *ReleaseError {
	if err := st.withChartOperationLock(release, chart, func() error {
		return helm.SyncRelease(context, release.Name, chart, release.Namespace, flags...)
	}); err != nil {
		st.logger.Debugf("update strategy - sync failed: %s", err.Error())
		// Only fail if a different error than forbidden updates
		if !strings.Contains(err.Error(), "Forbidden: updates") {
			st.logger.Debugf("update strategy - sync failed not due to Forbidden updates")
			m.Lock()
			affectedReleases.Failed = append(affectedReleases.Failed, release)
			m.Unlock()
			return newReleaseFailedError(release, err)
		}
	} else {
		st.logger.Debugf("update strategy - sync success")
		m.Lock()
		affectedReleases.Upgraded = append(affectedReleases.Upgraded, release)
		m.Unlock()
		installedVersion, err := st.getDeployedVersion(context, helm, release)
		if err != nil { // err is not really impacting so just log it
			st.logger.Debugf("update strategy - getting deployed release version failed: %v", err)
		} else {
			release.installedVersion = installedVersion
		}
		return nil
	}

	st.logger.Infof("Failed to sync due to forbidden updates, attempting to reinstall %q allowed by update strategy", release.Name)
	installed, _, err := st.isReleaseInstalled(context, helm, *release)
	if err != nil {
		return newReleaseFailedError(release, err)
	}
	if installed {
		var args []string
		if release.Namespace != "" {
			args = append(args, "--namespace", release.Namespace)
		}
		deleteWaitFlag := true
		release.DeleteWait = &deleteWaitFlag
		args = st.appendDeleteWaitFlags(args, release)
		deletionFlags := st.appendConnectionFlags(args, release)
		var relErr *ReleaseError
		m.Lock()
		if _, err := st.triggerReleaseEvent("preuninstall", nil, release, "sync", context.Ctx); err != nil {
			affectedReleases.Failed = append(affectedReleases.Failed, release)
			relErr = newReleaseFailedError(release, err)
		} else if err := helm.DeleteRelease(context, release.Name, deletionFlags...); err != nil {
			affectedReleases.Failed = append(affectedReleases.Failed, release)
			relErr = newReleaseFailedError(release, err)
		} else if _, err := st.triggerReleaseEvent("postuninstall", nil, release, "sync", context.Ctx); err != nil {
			affectedReleases.Failed = append(affectedReleases.Failed, release)
			relErr = newReleaseFailedError(release, err)
		}
		m.Unlock()
		if relErr != nil {
			return relErr
		}
	}
	if err := st.withChartOperationLock(release, chart, func() error {
		return helm.SyncRelease(context, release.Name, chart, release.Namespace, flags...)
	}); err != nil {
		m.Lock()
		affectedReleases.Failed = append(affectedReleases.Failed, release)
		m.Unlock()
		return newReleaseFailedError(release, err)
	} else {
		m.Lock()
		affectedReleases.Reinstalled = append(affectedReleases.Reinstalled, release)
		m.Unlock()
		installedVersion, err := st.getDeployedVersion(context, helm, release)
		if err != nil { // err is not really impacting so just log it
			st.logger.Debugf("update strategy - getting deployed release version failed: %v", err)
		} else {
			release.installedVersion = installedVersion
		}
	}
	return nil
}

func (st *HelmState) listReleases(context helmexec.HelmContext, helm helmexec.Interface, release *ReleaseSpec) (helmexec.HelmReleaseOutput, error) {
	flags := st.kubeConnectionFlags(release)
	if release.Namespace != "" {
		flags = append(flags, "--namespace", release.Namespace)
	}
	flags = append(flags, "--uninstalling")
	flags = append(flags, "--deployed", "--failed", "--pending")
	flags = append(flags, "-o", "yaml")
	// helm treats --filter as a regexp; quote the name so that release names
	// containing regex metacharacters (e.g. ".") match exactly.
	filter := "^" + regexp.QuoteMeta(release.Name) + "$"
	return helm.List(context, filter, flags...)
}

// latestReleaseRevision returns the latest revision of the release. It prefers
// `helm history <name> --max 1`, which only reads the records of this release,
// over `helm list --filter`, which makes helm fetch and decode every release
// record in the namespace. With many releases in a namespace and a concurrent
// sync, running one such list per release puts a large, avoidable load on the
// API server. Falls back to listReleases when the helm implementation does not
// implement helmexec.ReleaseHistoryReader.
func (st *HelmState) latestReleaseRevision(context helmexec.HelmContext, helm helmexec.Interface, release *ReleaseSpec) (helmexec.HelmReleaseOutput, error) {
	reader, ok := helm.(helmexec.ReleaseHistoryReader)
	if !ok {
		return st.listReleases(context, helm, release)
	}
	flags := st.kubeConnectionFlags(release)
	if release.Namespace != "" {
		flags = append(flags, "--namespace", release.Namespace)
	}
	return reader.LatestRevision(context, release.Name, flags...)
}

func (st *HelmState) getDeployedVersion(context helmexec.HelmContext, helm helmexec.Interface, release *ReleaseSpec) (string, error) {
	//retrieve the version
	if out, err := st.latestReleaseRevision(context, helm, release); err == nil {
		chartName := filepath.Base(release.Chart)
		pat := regexp.MustCompile(regexp.QuoteMeta(chartName) + "-(.*)")
		versions := pat.FindStringSubmatch(out.Chart)
		if len(versions) > 0 {
			return versions[1], nil
		} else {
			chartMetadata, err := helm.ShowChart(release.Chart)
			if err != nil {
				return "failed to get version", errors.New("Failed to get the version for: " + chartName)
			}
			return chartMetadata.Version, nil
		}
	} else {
		return "failed to get version", err
	}
}

func releasesNeedCharts(releases []ReleaseSpec) []ReleaseSpec {
	var result []ReleaseSpec

	for _, r := range releases {
		if r.Desired() {
			result = append(result, r)
		}
	}

	return result
}

func filterReleasesForBuild(releases []ReleaseSpec) []ReleaseSpec {
	var filteredReleases []ReleaseSpec
	for _, r := range releases {
		if len(r.Dependencies) == 0 && r.ForceNamespace == "" &&
			len(r.JSONPatches) == 0 && len(r.StrategicMergePatches) == 0 && len(r.Transformers) == 0 {
			filteredReleases = append(filteredReleases, r)
		}
	}
	return filteredReleases
}

type ChartPrepareOptions struct {
	ForceDownload bool
	// PrefetchSharedRemoteCharts forces a single materialized download for any remote chart
	// (chart+version) used by more than one selected release, so those releases stop being
	// serialized by withChartOperationLock during sync/diff. See issue #2741.
	PrefetchSharedRemoteCharts bool
	SkipRepos                  bool
	SkipDeps                   bool
	SkipRefresh                bool
	AllowFailedReleases        bool
	SkipResolve                bool
	SkipCleanup                bool
	// SkipSchemaValidation configures chartify to pass --skip-schema-validation to helm-template run by it.
	SkipSchemaValidation bool
	// Validate configures chartify to pass --validate to helm-template run by it.
	// It's required when one of your chart relies on Capabilities.APIVersions in a template
	Validate               bool
	IncludeCRDs            *bool
	Wait                   bool
	WaitRetries            int
	WaitForJobs            bool
	OutputDir              string
	OutputDirTemplate      string
	IncludeNeeds           bool
	IncludeTransitiveNeeds bool
	Concurrency            int
	KubeVersion            string
	Set                    []string
	Values                 []string
	// HelmOCIPlainHTTP uses plain HTTP for OCI registries (required for local/insecure registries in Helm 4)
	HelmOCIPlainHTTP bool
	// TemplateArgs are extra args appended to the helm template run by chartify
	// during chart preparation (e.g. "--dry-run=server" to enable the lookup() function).
	TemplateArgs string
}

type chartPrepareResult struct {
	releaseName            string
	releaseNamespace       string
	releaseContext         string
	chartName              string
	chartPath              string
	err                    error
	buildDeps              bool
	skipRefresh            bool
	chartFetchedByGoGetter bool
}

func (st *HelmState) GetRepositoryAndNameFromChartName(chartName string) (*RepositorySpec, string) {
	chart := strings.Split(chartName, "/")
	if len(chart) == 1 {
		return nil, chartName
	}
	repo := chart[0]
	for _, r := range st.Repositories {
		if r.Name == repo {
			return &r, strings.Join(chart[1:], "/")
		}
	}
	return nil, chartName
}

// resolveOCIAdhocDepChart rewrites a release `dependencies[].chart` value that
// uses the named-repo prefix form ("repoName/chartName") into a full oci:// URL
// when the prefix matches a `repositories:` entry with `oci: true`. It returns
// (rewritten, true) on a hit and ("", false) otherwise.
//
// This avoids the chartify path that does `helm repo list` to look up the
// repository URL: that lookup never finds OCI repos because helm 3+ does not
// register OCI registries as named repos (it uses `helm registry login`
// instead). By the time chartify sees an `oci://` URL it already takes the
// correct branch, so rewriting here is enough to make the named-repo form
// behave the same as the explicit URL form.
func (st *HelmState) resolveOCIAdhocDepChart(chart string) (string, bool) {
	if strings.HasPrefix(chart, "oci://") {
		return "", false
	}
	repo, name := st.GetRepositoryAndNameFromChartName(chart)
	if repo == nil || !repo.OCI {
		return "", false
	}
	return "oci://" + strings.TrimSuffix(repo.URL, "/") + "/" + name, true
}

var rwMutexMap sync.Map

// getNamedRWMutex retrieves or creates a sync.RWMutex for a given name.
// This is used for reader-writer locking where multiple readers can access
// the resource simultaneously, but writers need exclusive access.
func (st *HelmState) getNamedRWMutex(name string) *sync.RWMutex {
	mu, ok := rwMutexMap.Load(name)
	if ok {
		return mu.(*sync.RWMutex)
	}
	newMu := &sync.RWMutex{}
	actualMu, _ := rwMutexMap.LoadOrStore(name, newMu)
	return actualMu.(*sync.RWMutex)
}

// withChartOperationLock serializes helm operations (upgrade, diff) per
// chart+version for remote charts to prevent concurrent download races on
// helm's repository cache (issue #768). When multiple releases use the same
// remote chart, concurrent `helm upgrade`/`helm diff` calls race on helm's
// internal cache file rename, causing "Access is denied" errors on Windows.
//
// For local charts or pre-fetched charts (release.ChartPath is set), no lock
// is acquired because the chart is already available locally and helm won't
// download it.
//
// Trade-off: the lock wraps the entire helm operation (download + template +
// deploy), not just the download. Same-chart releases are fully serialized.
// This is unavoidable without pre-fetching because helm downloads and deploys
// atomically. Releases with different charts are unaffected and remain fully
// parallel. If kubedog tracking is enabled, note that it starts before this
// lock is acquired, so a release waiting on the lock may have its kubedog
// watcher active before helm begins.
func (st *HelmState) withChartOperationLock(release *ReleaseSpec, chart string, fn func() error) error {
	if release.ChartPath != "" || isLocalChart(chart) {
		return fn()
	}
	mu := st.getNamedRWMutex("helm-op:" + chart + ":" + release.Version)
	mu.Lock()
	defer mu.Unlock()
	return fn()
}

type PrepareChartKey struct {
	Namespace, Name, KubeContext string
}

// rewriteChartDependencies rewrites relative file:// dependencies in Chart.yaml to absolute paths
// to ensure they can be resolved from chartify's temporary directory.
// Instead of modifying the original chart in-place (which causes race conditions when multiple
// releases reference the same local chart), it creates a temporary copy only when a rewrite is
// needed and rewrites that copy. When a temp copy is created, it reflects the current chart
// contents so prepare hooks or other steps that mutate the local chart directory are honored.
// The returned cleanup function removes the temporary directory when one was created and is
// otherwise a no-op.
func (st *HelmState) rewriteChartDependencies(chartPath string) (string, func(), error) {
	chartYamlPath := filepath.Join(chartPath, "Chart.yaml")

	if _, err := st.fs.Stat(chartYamlPath); os.IsNotExist(err) {
		return chartPath, func() {}, nil
	} else if err != nil {
		return chartPath, func() {}, err
	}

	data, err := st.fs.ReadFile(chartYamlPath)
	if err != nil {
		return chartPath, func() {}, err
	}

	type ChartDependency struct {
		Name       string         `yaml:"name"`
		Repository string         `yaml:"repository"`
		Data       map[string]any `yaml:",inline"`
	}
	type ChartMeta struct {
		Dependencies []ChartDependency `yaml:"dependencies,omitempty"`
		Data         map[string]any    `yaml:",inline"`
	}

	var chartMeta ChartMeta
	if err := yaml.Unmarshal(data, &chartMeta); err != nil {
		return chartPath, func() {}, err
	}

	modified := false
	// rewrittenRepos maps each relative file:// repository to its absolute form.
	rewrittenRepos := map[string]string{}
	for i := range chartMeta.Dependencies {
		dep := &chartMeta.Dependencies[i]
		if after, ok := strings.CutPrefix(dep.Repository, "file://"); ok {
			relPath := after

			if !filepath.IsAbs(relPath) {
				absPath := filepath.Join(chartPath, relPath)
				absPath, err = filepath.Abs(absPath)
				if err != nil {
					return chartPath, func() {}, fmt.Errorf("failed to resolve absolute path for dependency %s: %w", dep.Name, err)
				}

				st.logger.Debugf("Rewriting Chart dependency %s from %s to file://%s", dep.Name, dep.Repository, absPath)
				rewrittenRepos[dep.Repository] = "file://" + absPath
				dep.Repository = "file://" + absPath
				modified = true
			}
		}
	}

	if !modified {
		return chartPath, func() {}, nil
	}

	updatedData, err := yaml.Marshal(&chartMeta)
	if err != nil {
		return chartPath, func() {}, fmt.Errorf("failed to marshal Chart.yaml: %w", err)
	}

	tempDir, err := st.fs.MkdirTemp("", "chart-deps-rewrite-*")
	if err != nil {
		return chartPath, func() {}, fmt.Errorf("failed to create temp directory for chart rewrite: %w", err)
	}

	if err := st.fs.CopyDir(chartPath, tempDir); err != nil {
		if removeErr := st.fs.RemoveAll(tempDir); removeErr != nil {
			st.logger.Warnf("Failed to remove temp chart directory %s: %v", tempDir, removeErr)
		}
		return chartPath, func() {}, fmt.Errorf("failed to copy chart to temp directory: %w", err)
	}

	tempChartYamlPath := filepath.Join(tempDir, "Chart.yaml")
	if err := st.fs.WriteFile(tempChartYamlPath, updatedData, 0644); err != nil {
		if removeErr := st.fs.RemoveAll(tempDir); removeErr != nil {
			st.logger.Warnf("Failed to remove temp chart directory %s: %v", tempDir, removeErr)
		}
		return chartPath, func() {}, fmt.Errorf("failed to write Chart.yaml: %w", err)
	}

	st.logger.Debugf("Rewrote Chart.yaml with absolute dependency paths at %s", tempChartYamlPath)

	// Rewriting Chart.yaml invalidates Chart.lock's digest, since helm computes the
	// digest over the JSON-marshaled dependencies block. If the lock isn't refreshed,
	// downstream `helm dependency build` errors with "lock file is out of sync with
	// the dependencies file" and falls back to `dependency update`, which re-resolves
	// version constraints (e.g. `version: "*"`) against the chart repo and silently
	// pulls newer dependency versions. The version pins in the lock are still the
	// intended truth — only the rewritten file:// repository URL changed. Mirror the
	// rewrite into the lock and recompute the digest so `dep build` accepts it.
	tempChartLockPath := filepath.Join(tempDir, "Chart.lock")
	lockData, lockErr := st.fs.ReadFile(tempChartLockPath)
	if lockErr != nil && !os.IsNotExist(lockErr) {
		st.logger.Warnf("Failed to read Chart.lock at %s: %v", tempChartLockPath, lockErr)
	}
	if lockErr == nil {
		var lock struct {
			Dependencies []*helmchart.Dependency `yaml:"dependencies,omitempty"`
			Digest       string                  `yaml:"digest,omitempty"`
			Generated    string                  `yaml:"generated,omitempty"`
		}
		if err := yaml.Unmarshal(lockData, &lock); err != nil {
			st.logger.Warnf("Failed to parse Chart.lock at %s: %v", tempChartLockPath, err)
		} else {
			// Build the request slice (rewritten Chart.yaml dependencies) using helm's
			// own chart.Dependency type so the JSON used for hashing matches helm's
			// exactly. All supported fields must be mapped, not just name/repository/
			// version, because helm's digest algorithm hashes the full Dependency struct.
			req := make([]*helmchart.Dependency, 0, len(chartMeta.Dependencies))
			for _, d := range chartMeta.Dependencies {
				dep := &helmchart.Dependency{
					Name:       d.Name,
					Repository: d.Repository,
				}
				if v, ok := d.Data["version"].(string); ok {
					dep.Version = v
				}
				if v, ok := d.Data["condition"].(string); ok {
					dep.Condition = v
				}
				if v, ok := d.Data["alias"].(string); ok {
					dep.Alias = v
				}
				if v, ok := d.Data["enabled"].(bool); ok {
					dep.Enabled = v
				}
				if v, ok := d.Data["tags"].([]any); ok {
					tags := make([]string, 0, len(v))
					for _, t := range v {
						if s, ok := t.(string); ok {
							tags = append(tags, s)
						}
					}
					dep.Tags = tags
				}
				if v, ok := d.Data["import-values"].([]any); ok {
					normalized, err := maputil.RecursivelyStringifyMapKey(v)
					if err != nil {
						st.logger.Warnf("Failed to normalize import-values for dependency %s: %v", d.Name, err)
					} else {
						dep.ImportValues = normalized.([]any)
					}
				}
				req = append(req, dep)
			}

			rewriteLockedDependencyRepositories(lock.Dependencies, req, rewrittenRepos)

			// Normalize lock.Dependencies ImportValues to avoid json.Marshal failures
			// when go-yaml v2 decodes nested maps as map[interface{}]interface{}.
			for _, ld := range lock.Dependencies {
				if ld.ImportValues != nil {
					normalized, err := maputil.RecursivelyStringifyMapKey(ld.ImportValues)
					if err != nil {
						st.logger.Warnf("Failed to normalize import-values in Chart.lock for dependency %s: %v", ld.Name, err)
					} else {
						ld.ImportValues = normalized.([]any)
					}
				}
			}

			// Replicates helm's resolver.HashReq:
			//   json.Marshal([2][]*chart.Dependency{req, lock}) → sha256 hex.
			// resolver.HashReq lives in helm.sh/helm/v3/internal/resolver, so we
			// inline the (small, stable) algorithm rather than importing it.
			if payload, err := json.Marshal([2][]*helmchart.Dependency{req, lock.Dependencies}); err != nil {
				st.logger.Warnf("Failed to marshal deps for Chart.lock digest at %s: %v", tempChartLockPath, err)
			} else {
				sum := sha256.Sum256(payload)
				lock.Digest = "sha256:" + hex.EncodeToString(sum[:])
				if updated, err := yaml.Marshal(&lock); err != nil {
					st.logger.Warnf("Failed to marshal Chart.lock at %s: %v", tempChartLockPath, err)
				} else if err := st.fs.WriteFile(tempChartLockPath, updated, 0644); err != nil {
					st.logger.Warnf("Failed to write Chart.lock at %s: %v", tempChartLockPath, err)
				} else {
					st.logger.Debugf("Refreshed Chart.lock digest at %s after Chart.yaml rewrite", tempChartLockPath)
				}
			}
		}
	}

	cleanup := func() {
		if removeErr := st.fs.RemoveAll(tempDir); removeErr != nil {
			st.logger.Warnf("Failed to remove temp chart directory %s: %v", tempDir, removeErr)
		}
	}

	return tempDir, cleanup, nil
}

// rewriteLockedDependencyRepositories mirrors rewritten file:// repository URLs
// onto matching lock entries. Without this, helm dependency build would resolve
// relative paths against the moved chart directory and fail. Versions in the lock
// are left untouched. Helm copies the repository of Chart.yaml into the lock as is
// but leaves out the alias, so the original repository identifies the entry, even
// when several dependencies have the same name. A lock that is older than Chart.yaml
// can have another repository; such an entry is matched on Name + Alias.
func rewriteLockedDependencyRepositories(locked, requested []*helmchart.Dependency, rewrittenRepos map[string]string) {
	for _, ld := range locked {
		if repo, ok := rewrittenRepos[ld.Repository]; ok {
			ld.Repository = repo
			continue
		}
		if !strings.HasPrefix(ld.Repository, "file://") {
			continue
		}
		for _, rd := range requested {
			if rd.Name == ld.Name && rd.Alias == ld.Alias && strings.HasPrefix(rd.Repository, "file://") {
				ld.Repository = rd.Repository
				break
			}
		}
	}
}

// Otherwise, if a chart is not a helm chart, it will call "chartify" to turn it into a chart.
//
// If exists, it will also patch resources by json patches, strategic-merge patches, and injectors.
// processChartification handles the chartification process
func (st *HelmState) processChartification(chartification *Chartify, release *ReleaseSpec, chartPath string, opts ChartPrepareOptions, skipDeps bool, helmfileCommand string) (string, bool, error) {
	// Rewrite relative file:// dependencies in Chart.yaml to absolute paths before chartify processes them
	// This prevents errors like "Error: directory /tmp/chartify.../argocd-application not found"
	// when Chart.yaml contains dependencies like "file://../argocd-application"
	if st.fs.DirectoryExistsAt(chartPath) {
		rewrittenPath, cleanupTempChart, err := st.rewriteChartDependencies(chartPath)
		if err != nil {
			return "", false, fmt.Errorf("failed to rewrite chart dependencies: %w", err)
		}
		chartPath = rewrittenPath
		defer cleanupTempChart()
	}

	c := chartify.New(
		chartify.HelmBin(st.DefaultHelmBinary),
		chartify.KustomizeBin(st.DefaultKustomizeBinary),
		// Auto-detect Helm version (works with both Helm 3 and Helm 4)
		chartify.WithLogf(st.logger.Debugf),
	)

	chartifyOpts := chartification.Opts

	if skipDeps {
		chartifyOpts.SkipDeps = true
	}

	// Pass --oci-plain-http flag to chartify for Helm 4 OCI support
	if opts.HelmOCIPlainHTTP {
		chartifyOpts.OCIPlainHTTP = true
	}

	includeCRDs := true
	if opts.IncludeCRDs != nil {
		includeCRDs = *opts.IncludeCRDs
	}
	chartifyOpts.IncludeCRDs = includeCRDs

	chartifyOpts.Validate = opts.Validate

	chartifyOpts.KubeVersion = st.getKubeVersion(release, opts.KubeVersion)
	chartifyOpts.ApiVersions = st.getApiVersions(release)

	// The --values files go after the release's own values files, as they do for helm,
	// so that they override the release's values.
	if opts.Values != nil {
		chartifyOpts.ValuesFiles = append(chartifyOpts.ValuesFiles, opts.Values...)
	}

	// https://github.com/helmfile/helmfile/pull/867
	// https://github.com/helmfile/helmfile/issues/895
	var flags []string
	for _, s := range opts.Set {
		flags = append(flags, "--set", s)
	}
	chartifyOpts.SetFlags = append(chartifyOpts.SetFlags, flags...)

	// Build chartify's TemplateArgs: merge user-provided args (from --template-args
	// or helmDefaults.templateArgs) and inject cluster-connectivity flags so the
	// helm lookup() function can reach the cluster. See buildChartifyTemplateArgs.
	chartifyOpts.TemplateArgs = st.buildChartifyTemplateArgs(
		helmfileCommand,
		st.getKubeContext(release),
		opts.Validate,
		strings.Join(st.effectiveTemplateArgs(opts.TemplateArgs), " "),
		chartifyOpts.TemplateArgs,
	)

	chartifyOpts.TemplateArgs = st.appendSkipSchemaValidationFlagToChartifyTemplateArgs(
		chartifyOpts.TemplateArgs,
		release,
		opts.SkipSchemaValidation,
	)

	out, err := c.Chartify(release.Name, chartPath, chartify.WithChartifyOpts(chartifyOpts))
	if err != nil {
		return "", false, err
	}

	chartPath = out
	// Track the chartify output directory for cleanup after all helm operations
	// complete. The chartified chart at `out` is used by subsequent helm commands,
	// so it cannot be removed yet. See issue #1799.
	st.addChartifyTempDir(out)
	// Skip `helm dep build` and `helm dep up` altogether when the chart is from remote or the dep is
	// explicitly skipped.
	buildDeps := !skipDeps
	return chartPath, buildDeps, nil
}

func (st *HelmState) appendSkipSchemaValidationFlagToChartifyTemplateArgs(templateArgs string, release *ReleaseSpec, skipSchemaValidation bool) string {
	if !st.shouldSkipSchemaValidation(release, skipSchemaValidation) || hasTemplateArg(templateArgs, "--skip-schema-validation") {
		return templateArgs
	}

	return appendTemplateArg(templateArgs, "--skip-schema-validation")
}

func hasTemplateArg(templateArgs, arg string) bool {
	for token := range strings.FieldsSeq(templateArgs) {
		if token == arg || strings.HasPrefix(token, arg+"=") {
			return true
		}
	}
	return false
}

func appendTemplateArg(templateArgs, arg string) string {
	if templateArgs == "" {
		return arg
	}
	return templateArgs + " " + arg
}

// resolveLocalChart is normalizeChart that also finds a local chart written
// without "./", such as "charts/foo", which reads like "repo/chart". It is local
// if that directory next to the state file has a Chart.yaml or kustomization.yaml
// and no repository "charts" is declared. The working directory cannot tell, as
// it is another one when helmfile.d holds several files.
func (st *HelmState) resolveLocalChart(chart string) string {
	if _, _, ok := resolveRemoteChart(chart); !ok {
		return normalizeChart(st.basePath, chart)
	}
	// A chart of a repository listed in `repositories:` is never taken for a local one.
	if repo, _ := st.GetRepositoryAndNameFromChartName(chart); repo != nil {
		return normalizeChart(st.basePath, chart)
	}
	if dir := filepath.Join(st.basePath, chart); st.isChartDirectory(dir) {
		return dir
	}

	return normalizeChart(st.basePath, chart)
}

// isChartDirectory reports whether dir is a helm chart or a kustomization, the
// two layouts chartify builds into a chart. Any other directory may just share
// the name of a remote chart, like "charts/foo" for the repository "charts".
func (st *HelmState) isChartDirectory(dir string) bool {
	return st.fs.FileExistsAt(filepath.Join(dir, "Chart.yaml")) ||
		st.fs.FileExistsAt(filepath.Join(dir, "kustomization.yaml"))
}

// processLocalChart handles local chart processing
func (st *HelmState) processLocalChart(normalizedChart, dir string, release *ReleaseSpec, helmfileCommand string, opts ChartPrepareOptions, isLocal bool) (string, error) {
	chartPath := normalizedChart
	if helmfileCommand == "pull" && isLocal {
		chartAbsPath := strings.TrimSuffix(filepath.Clean(normalizedChart), "/")
		var err error
		chartPath, err = st.generateChartPath(filepath.Base(chartAbsPath), dir, release, opts.OutputDirTemplate)
		if err != nil {
			return "", err
		}
		if err := st.fs.CopyDir(normalizedChart, filepath.Clean(chartPath)); err != nil {
			return "", err
		}
	}
	return chartPath, nil
}

// chartFetchFlags builds the `helm fetch` flags for a remote chart download, mirroring
// the flags flagsForUpgrade applies for chart acquisition (version, verify, keyring,
// TLS/plain-http) so a prefetched chart behaves identically to one helm would have
// downloaded itself during `helm upgrade`. See issue #2741.
func (st *HelmState) chartFetchFlags(release *ReleaseSpec) []string {
	flags := st.chartVersionFlags(release)

	// non-OCI chart should be verified here, matching flagsForUpgrade.
	if !st.IsOCIChart(release.Chart) {
		flags = st.appendVerifyFlags(flags, release)
		flags = st.appendKeyringFlags(flags, release)
	}

	flags = st.appendChartDownloadFlags(flags, release)

	return flags
}

// forcedDownloadChart handles forced chart downloads.
// Locks are acquired during download and released immediately after.
// A per-chart+version mutex serializes downloads within the process so that
// concurrent releases using the same chart don't race on helm's repository
// cache (issue #768).
func (st *HelmState) forcedDownloadChart(chartName, dir string, release *ReleaseSpec, helm helmexec.Interface, opts ChartPrepareOptions) (string, error) {
	cacheKey := st.getChartCacheKey(release)

	// Fast path: check in-process cache without acquiring any lock.
	// If found, another worker in this process already downloaded the chart.
	// We don't need to acquire a lock - the tempDir won't be deleted until
	// after helm operations complete (cleanup is deferred in withPreparedCharts).
	if cachedPath, exists := st.checkChartCache(cacheKey); exists && st.fs.DirectoryExistsAt(cachedPath) {
		st.logger.Debugf("Chart %s:%s already downloaded, using cached version at %s", chartName, release.Version, cachedPath)
		return cachedPath, nil
	}

	// Serialize downloads per chart+version within this process.
	// The chartPath generated below includes the release name (see
	// DefaultFetchOutputDirTemplate), so per-chartPath file locks do NOT
	// prevent concurrent `helm fetch` of the same chart by different releases.
	// Without this mutex, two workers downloading the same chart concurrently
	// race on helm's repository cache on Windows (issue #768).
	downloadMu := st.getNamedRWMutex("chart-download:" + cacheKey.Chart + ":" + cacheKey.Version)
	downloadMu.Lock()
	defer downloadMu.Unlock()

	// Double-check: another worker may have completed the download while we waited.
	if cachedPath, exists := st.checkChartCache(cacheKey); exists && st.fs.DirectoryExistsAt(cachedPath) {
		st.logger.Debugf("Chart %s:%s downloaded by another worker, using cached version at %s", chartName, release.Version, cachedPath)
		return cachedPath, nil
	}

	chartPath, err := st.generateChartPath(chartName, dir, release, opts.OutputDirTemplate)
	if err != nil {
		return "", err
	}

	// Acquire locks and determine action
	// Pass a callback that checks if another worker in this process has already cached the chart.
	// This prevents deleting and re-downloading a chart that was just downloaded by another worker.
	lockResult, err := st.acquireChartLock(chartPath, opts, func() bool {
		_, exists := st.checkChartCache(cacheKey)
		return exists
	})
	if err != nil {
		return "", err
	}

	// If cached on filesystem, release lock and return
	if lockResult.action == chartActionUseCached {
		st.addToChartCache(cacheKey, lockResult.cachedPath)
		lockResult.Release(st.logger)
		return lockResult.cachedPath, nil
	}

	// Download the chart
	fetchFlags := st.chartFetchFlags(release)
	fetchFlags = append(fetchFlags, "--untar", "--untardir", chartPath)
	if err := helm.Fetch(chartName, fetchFlags...); err != nil {
		// `helm pull --untar` extracts in place, so a failed fetch can leave a partially
		// extracted chart behind. Chart.yaml is the first entry in a chart archive, so the
		// leftover often contains a complete Chart.yaml and nothing else -- which
		// findChartDirectory accepts, making the next run reuse it as a valid cache entry
		// and render zero manifests without error. Remove it so the failure stays a failure.
		if rmErr := os.RemoveAll(chartPath); rmErr != nil {
			st.logger.Warnf("failed to remove partial chart download at %s: %v", chartPath, rmErr)
		}
		lockResult.Release(st.logger)
		return "", err
	}

	// Set chartPath to be the path containing Chart.yaml, if found
	fullChartPath, err := findChartDirectory(chartPath)
	if err == nil {
		chartPath = filepath.Dir(fullChartPath)
	}

	// Add to global chart cache
	st.addToChartCache(cacheKey, chartPath)

	// Release lock immediately after download - the tempDir cleanup is deferred
	// until after helm operations complete, so the chart won't be deleted mid-use.
	lockResult.Release(st.logger)

	return chartPath, nil
}

// prepareChartForRelease processes a single release and prepares its chart
func (st *HelmState) prepareChartForRelease(release *ReleaseSpec, helm helmexec.Interface, dir string, helmfileCommand string, opts ChartPrepareOptions, workerIndex int) *chartPrepareResult {
	if st.OverrideChart != "" {
		release.Chart = st.OverrideChart
	}

	// Call user-defined `prepare` hooks to create/modify local charts to be used by
	// the later process.
	//
	// If it wasn't called here, Helmfile can end up an issue like
	// https://github.com/roboll/helmfile/issues/1328
	if _, err := st.triggerPrepareEvent(release, helmfileCommand); err != nil {
		return &chartPrepareResult{err: err}
	}

	chartName := release.Chart

	chartPath, err := st.downloadChartWithGoGetter(release)
	if err != nil {
		return &chartPrepareResult{err: fmt.Errorf("release %q: %w", release.Name, err)}
	}
	chartFetchedByGoGetter := chartPath != chartName

	if !chartFetchedByGoGetter {
		ociChartPath, err := st.getOCIChart(release, dir, helm, opts)
		if err != nil {
			return &chartPrepareResult{err: fmt.Errorf("release %q: %w", release.Name, err)}
		}

		if ociChartPath != nil {
			chartPath = *ociChartPath
		}
	}

	isLocal := st.fs.DirectoryExistsAt(st.resolveLocalChart(chartName))

	chartification, clean, err := st.PrepareChartify(helm, release, chartPath, workerIndex)

	if !opts.SkipCleanup {
		// nolint: staticcheck
		defer clean()
	}

	if err != nil {
		return &chartPrepareResult{err: err}
	}

	var buildDeps bool

	skipDepsGlobal := opts.SkipDeps
	skipDepsRelease := release.SkipDeps != nil && *release.SkipDeps
	skipDepsDefault := release.SkipDeps == nil && st.HelmDefaults.SkipDeps
	skipDeps := (!isLocal && !chartFetchedByGoGetter) || skipDepsGlobal || skipDepsRelease || skipDepsDefault

	skipRefreshGlobal := opts.SkipRefresh
	skipRefreshRelease := release.SkipRefresh != nil && *release.SkipRefresh
	skipRefreshDefault := release.SkipRefresh == nil && st.HelmDefaults.SkipRefresh
	skipRefresh := !isLocal || skipRefreshGlobal || skipRefreshRelease || skipRefreshDefault

	if chartification != nil && (helmfileCommand != "pull" || chartification.NeedsChartifyForLocalDir) {
		// Issue #2297: Normalize local chart paths before chartification
		// When using transformers with local charts like "../chart", the chartify process
		// needs an absolute path, otherwise it tries "helm pull ../chart" which fails
		if isLocal {
			chartPath = st.resolveLocalChart(chartPath)
		}
		chartPath, buildDeps, err = st.processChartification(chartification, release, chartPath, opts, skipDeps, helmfileCommand)
		if err != nil {
			return &chartPrepareResult{err: err}
		}
	} else if normalizedChart := st.resolveLocalChart(chartPath); st.fs.DirectoryExistsAt(normalizedChart) {
		chartPath, err = st.processLocalChart(normalizedChart, dir, release, helmfileCommand, opts, isLocal)
		if err != nil {
			return &chartPrepareResult{err: err}
		}
		buildDeps = !skipDeps
	} else if !opts.ForceDownload {
		// At this point, we are sure that either:
		// 1. It is a local chart and we can use it in later process (helm upgrade/template/lint/etc)
		//    without any modification, or
		// 2. It is a remote chart which can be safely handed over to helm,
		//    because the version of Helm used in this transaction (helm v3 or greater) support downloading
		//    the chart instead, AND we don't need any modification to the chart
		//
		//    Also see HelmState.chartVersionFlags(). For `helmfile template`, it's called before `helm template`
		//    only on helm v3.
		//    For helm 2, we `helm fetch` with the version flags and call `helm template`
		//    WITHOUT the version flags.
	} else {
		chartPath, err = st.forcedDownloadChart(chartName, dir, release, helm, opts)
		if err != nil {
			return &chartPrepareResult{err: err}
		}
	}

	return &chartPrepareResult{
		releaseName:            release.Name,
		chartName:              chartName,
		releaseNamespace:       release.Namespace,
		releaseContext:         release.KubeContext,
		chartPath:              chartPath,
		buildDeps:              buildDeps,
		skipRefresh:            skipRefresh,
		chartFetchedByGoGetter: chartFetchedByGoGetter,
	}
}

// PrepareCharts downloads and prepares all charts for the selected releases.
// It returns the chart paths for the successfully prepared releases, the set of
// releases that failed to prepare (keyed by release, with their errors), and any
// errors encountered.
//
// Note: OCI chart locks are acquired and released during chart download within this function.
// The tempDir cleanup is deferred until after helm operations complete in the caller,
// so charts remain available during helm commands even though locks are released.
func (st *HelmState) PrepareCharts(helm helmexec.Interface, dir string, concurrency int, helmfileCommand string, opts ChartPrepareOptions) (map[PrepareChartKey]string, map[PrepareChartKey]error, []error) {
	if !opts.SkipResolve {
		updated, err := st.ResolveDeps()
		if err != nil {
			return nil, nil, []error{err}
		}
		*st = *updated
	}
	selected, err := st.GetSelectedReleases(opts.IncludeNeeds, opts.IncludeTransitiveNeeds)
	if err != nil {
		return nil, nil, []error{err}
	}

	releases := releasesNeedCharts(selected)

	// For build command, skip releases that require chartify (jsonPatches, etc.)
	// as we only need to output state, not actually template the charts
	if helmfileCommand == "build" {
		releases = filterReleasesForBuild(releases)
	}

	// Apply -chart override here, before the shared-chart grouping below reads
	// release.Chart. It was previously applied later inside prepareChartForRelease,
	// which meant grouping ran on each release's original chart and never noticed
	// that all of them resolve to the same overridden chart.
	if st.OverrideChart != "" {
		for i := range releases {
			releases[i].Chart = st.OverrideChart
		}
	}

	// Initialize the chartify temp dir tracker before concurrent workers start,
	// so that all workers share a single tracker instance. See issue #1799.
	st.chartifyTempDirs = &chartifyTempDirTracker{}

	// Issue #2741: releases sharing a remote chart+version are otherwise serialized by
	// withChartOperationLock for the whole sync/diff, not just the download. Force a
	// single materialized download per shared chart key here so release.ChartPath gets
	// populated and withChartOperationLock's ChartPath != "" guard skips the lock for them.
	// Charts unique to one release are left alone to preserve current behavior.
	sharedChartKeys := map[ChartCacheKey]bool{}
	if opts.PrefetchSharedRemoteCharts {
		type prefetchStats struct {
			count       int
			flagSigs    map[string]bool
			sampleFlags []string
		}
		stats := map[ChartCacheKey]*prefetchStats{}
		for i := range releases {
			release := &releases[i]
			key := st.getChartCacheKey(release)
			s, ok := stats[key]
			if !ok {
				s = &prefetchStats{flagSigs: map[string]bool{}}
				stats[key] = s
			}
			s.count++
			flags := st.chartFetchFlags(release)
			// NUL can't appear in an OS argument, so this join is injective —
			// unlike a space-joined signature, it can't collide two different
			// flag slices (e.g. a keyring path containing a space and a
			// flag-like token) into the same string.
			s.flagSigs[strings.Join(flags, "\x00")] = true
			s.sampleFlags = flags
		}
		for key, s := range stats {
			// The download cache (checkChartCache/addToChartCache) is keyed by
			// chart+version+repository URL alone, not by acquisition flags. If releases sharing a
			// chart+version disagree on --verify/--keyring/--plain-http/
			// --insecure-skip-tls-verify/--devel, whichever release's worker wins the
			// download race would silently decide those settings for the others. Only
			// prefetch when every release sharing this key resolves to identical flags;
			// otherwise fall back to today's per-release fetch (still correct, just not
			// deduplicated).
			//
			// Only chart strings that resolve to a configured repository (or an OCI
			// reference) are unambiguously remote. A bare "dir/chart"-shaped string with
			// no matching `repositories:` entry is conventionally a local chart path
			// (e.g. "charts/frontend") and must be left to the existing local-directory
			// resolution, not force-fetched as if it were a registry chart.
			//
			// --verify is also disqualifying: forcedDownloadChart untars the chart, and
			// flagsForUpgrade later re-adds --verify for the upgrade itself (it can't
			// tell the chart was already verified at fetch time). Helm's VerifyChart only
			// accepts a packaged .tgz/provenance pair, not an unpacked directory, so
			// upgrading a prefetched chart with verify enabled would fail. Leave verified
			// charts on the existing serialized remote-chart path instead.
			if s.count > 1 && len(s.flagSigs) == 1 && !slices.Contains(s.sampleFlags, "--verify") && st.isPrefetchEligibleChart(key.Chart) {
				sharedChartKeys[key] = true
			}
		}
	}

	var prepareChartInfoMutex sync.Mutex

	prepareChartInfo := make(map[PrepareChartKey]string, len(releases))

	// Releases that failed to prepare. When opts.AllowFailedReleases is set,
	// these releases are excluded from the returned chart paths so that callers
	// can skip them instead of executing them against their un-prepared chart
	// references.
	failedReleases := make(map[PrepareChartKey]error)

	errs := []error{}

	jobQueue := make(chan *ReleaseSpec, len(releases))
	results := make(chan *chartPrepareResult, len(releases))

	var builds []*chartPrepareResult

	st.scatterGather(
		concurrency,
		len(releases),
		func() {
			for i := 0; i < len(releases); i++ {
				jobQueue <- &releases[i]
			}
			close(jobQueue)
		},
		func(workerIndex int) {
			for release := range jobQueue {
				releaseOpts := opts
				if sharedChartKeys[st.getChartCacheKey(release)] {
					releaseOpts.ForceDownload = true
				}
				_, relSpan := st.startReleaseSpan("prepare", release)
				prepareStart := time.Now()
				result := st.prepareChartForRelease(release, helm, dir, helmfileCommand, releaseOpts, workerIndex)
				endReleaseSpan(relSpan, "prepare", release, prepareStart, result.err)
				if result.err != nil {
					// Error results returned by prepareChartForRelease may lack the
					// release identity. Complete it here, so that the failure can be
					// attributed to the correct release in failedReleases below.
					result.releaseName = release.Name
					result.releaseNamespace = release.Namespace
					result.releaseContext = release.KubeContext
				}
				results <- result
			}
		},
		func() {
			for i := 0; i < len(releases); i++ {
				downloadRes := <-results

				if downloadRes.err != nil {
					errs = append(errs, downloadRes.err)

					if !opts.AllowFailedReleases {
						return
					}

					// Continue processing the other releases and record which one
					// failed, so that the caller can skip it during execution.
					failedReleases[chartPrepareResultKey(downloadRes)] = downloadRes.err
					continue
				}
				func() {
					prepareChartInfoMutex.Lock()
					defer prepareChartInfoMutex.Unlock()
					key := PrepareChartKey{
						Namespace:   downloadRes.releaseNamespace,
						KubeContext: downloadRes.releaseContext,
						Name:        downloadRes.releaseName,
					}
					prepareChartInfo[key] = downloadRes.chartPath
				}()

				if downloadRes.buildDeps {
					builds = append(builds, downloadRes)
				}
			}
		},
	)

	if len(errs) > 0 && !opts.AllowFailedReleases {
		return nil, nil, errs
	}

	if len(builds) > 0 {
		if err := st.runHelmDepBuilds(helm, concurrency, builds, opts, failedReleases); err != nil {
			if !opts.AllowFailedReleases {
				return nil, nil, []error{err}
			}
			errs = append(errs, err)
		}
	}

	// Drop the chart paths of releases whose `helm dep build` failed (only
	// possible with opts.AllowFailedReleases), so that callers skip them too.
	for key := range failedReleases {
		delete(prepareChartInfo, key)
	}

	return prepareChartInfo, failedReleases, errs
}

// chartPrepareResultKey returns the map key identifying the release a chart
// preparation result belongs to.
func chartPrepareResultKey(r *chartPrepareResult) PrepareChartKey {
	return PrepareChartKey{
		Name:        r.releaseName,
		Namespace:   r.releaseNamespace,
		KubeContext: r.releaseContext,
	}
}

// nolint: unparam
func (st *HelmState) runHelmDepBuilds(helm helmexec.Interface, concurrency int, builds []*chartPrepareResult, opts ChartPrepareOptions, failedReleases map[PrepareChartKey]error) error {
	// NOTES:
	// 1. `helm dep build` fails when it was run concurrency on the same chart.
	//    To avoid that, we run `helm dep build` only once per each local chart.
	//
	//    See https://github.com/roboll/helmfile/issues/1438
	// 2. Even if it isn't on the same local chart, `helm dep build` intermittently fails when run concurrentl
	//    So we shouldn't use goroutines like we do for other helm operations here.
	//
	//    See https://github.com/roboll/helmfile/issues/1521

	// Only run a global repo update when at least one build will actually use --skip-refresh.
	// If all builds have skipRefresh=false, each `helm dep build` will refresh repos itself,
	// so calling `helm.UpdateRepo()` here would be redundant.
	anySkipRefresh := false
	for _, b := range builds {
		if b.skipRefresh {
			anySkipRefresh = true
			break
		}
	}

	if anySkipRefresh && !opts.SkipRefresh && !st.HelmDefaults.SkipRefresh && st.NeedsRepoUpdate() {
		if err := helm.UpdateRepo(); err != nil {
			err = fmt.Errorf("updating repo: %w", err)
			if opts.AllowFailedReleases {
				// None of the dep builds below can be trusted to produce usable
				// charts: mark all of them as failed and let the caller skip them.
				for _, r := range builds {
					failedReleases[chartPrepareResultKey(r)] = err
				}
			}
			return err
		}
	}

	for _, r := range builds {
		// skipRefresh for each release is precomputed in prepareChartForRelease to:
		// - avoid redundant repo updates for non-local charts when helm repo update has run
		// - preserve refresh behavior for local charts that may depend on external repos
		// not listed in helmfile.yaml (fixes issue #2431).
		// We intentionally do not modify r.skipRefresh here.

		buildDepsFlags := getBuildDepsFlags(r)
		if err := helm.BuildDeps(r.releaseName, r.chartPath, buildDepsFlags...); err != nil {
			if r.chartFetchedByGoGetter {
				diagnostic := fmt.Sprintf(
					"WARN: `helm dep build` failed. While processing release %q, Helmfile observed that remote chart %q fetched by go-getter is seemingly broken. "+
						"One of well-known causes of this is that the chart has outdated Chart.lock, which needs the chart maintainer needs to run `helm dep up`. "+
						"Helmfile is tolerating the error to avoid blocking you until the remote chart gets fixed. "+
						"But this may result in any failure later if the chart is broken badly. FYI, the tolerated error was: %v",
					r.releaseName,
					r.chartName,
					err.Error(),
				)

				st.logger.Warn(diagnostic)

				continue
			}

			err = fmt.Errorf("building dependencies of local chart %q for release %q: %w", r.chartName, r.releaseName, err)
			if opts.AllowFailedReleases {
				// Record the failed release and keep building the remaining charts.
				failedReleases[chartPrepareResultKey(r)] = err
				continue
			}

			return err
		}
	}

	return nil
}

type TemplateOpts struct {
	Set               []string
	SkipCleanup       bool
	OutputDirTemplate string
	IncludeCRDs       bool
	NoHooks           bool
	SkipTests         bool
	PostRenderer      string
	PostRendererArgs  []string
	KubeVersion       string
	ShowOnly          []string
	// Propagate '--skip-schema-validation' to helmv3 template and helm install
	SkipSchemaValidation bool
	// TemplateArgs are extra args appended to "helm template" (e.g. "--dry-run=server"
	// to enable the lookup() function for `helmfile template`).
	TemplateArgs string
}

type TemplateOpt interface{ Apply(*TemplateOpts) }

func (o *TemplateOpts) Apply(opts *TemplateOpts) {
	*opts = *o
}

// TemplateReleases wrapper for executing helm template on the releases
func (st *HelmState) TemplateReleases(helm helmexec.Interface, outputDir string, additionalValues []string, args []string, workerLimit int,
	validate bool, opt ...TemplateOpt) []error {
	opts := &TemplateOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	errs := []error{}

	for i := range st.Releases {
		release := &st.Releases[i]

		if !release.Desired() {
			continue
		}

		st.ApplyOverrides(release)

		flags, files, err := st.flagsForTemplate(helm, release, 0, opts)

		if !opts.SkipCleanup {
			defer st.removeFiles(files)
		}

		if err != nil {
			errs = append(errs, err)
		}

		for _, value := range additionalValues {
			valfile, err := filepath.Abs(value)
			if err != nil {
				errs = append(errs, err)
			}

			if _, err := os.Stat(valfile); os.IsNotExist(err) {
				errs = append(errs, err)
			}
			flags = append(flags, "--values", valfile)
		}

		if opts.Set != nil {
			for _, s := range opts.Set {
				flags = append(flags, "--set", s)
			}
		}

		if len(outputDir) > 0 || len(opts.OutputDirTemplate) > 0 {
			releaseOutputDir, err := st.GenerateOutputDir(outputDir, release, opts.OutputDirTemplate)
			if err != nil {
				errs = append(errs, err)
			}

			flags = append(flags, "--output-dir", releaseOutputDir)
			st.logger.Debugf("Generating templates to : %s\n", releaseOutputDir)
			err = os.MkdirAll(releaseOutputDir, 0755)
			if err != nil {
				errs = append(errs, err)
			}
		}

		if validate {
			flags = append(flags, "--validate")
		}

		if opts.IncludeCRDs {
			flags = append(flags, "--include-crds")
		}

		if opts.NoHooks {
			flags = append(flags, "--no-hooks")
		}

		if opts.SkipTests {
			flags = append(flags, "--skip-tests")
		}

		if len(errs) == 0 {
			if err := helm.TemplateRelease(release.Name, release.ChartPathOrName(), flags...); err != nil {
				errs = append(errs, err)
			}
		}

		if _, err := st.TriggerCleanupEvent(release, "template"); err != nil {
			st.logger.Warnf("warn: %v\n", err)
		}
	}

	if len(errs) != 0 {
		return errs
	}

	return nil
}

type WriteValuesOpts struct {
	Set                []string
	OutputFileTemplate string
	SkipCleanup        bool
}

type WriteValuesOpt interface{ Apply(*WriteValuesOpts) }

func (o *WriteValuesOpts) Apply(opts *WriteValuesOpts) {
	*opts = *o
}

// WriteReleasesValues writes values files for releases
func (st *HelmState) WriteReleasesValues(helm helmexec.Interface, additionalValues []string, opt ...WriteValuesOpt) []error {
	opts := &WriteValuesOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	for i := range st.Releases {
		release := &st.Releases[i]

		if !release.Desired() {
			continue
		}

		st.ApplyOverrides(release)

		generatedFiles, err := st.generateValuesFiles(helm, release, i, false)
		if err != nil {
			return []error{err}
		}

		if !opts.SkipCleanup {
			defer st.removeFiles(generatedFiles)
		}

		for _, value := range additionalValues {
			valfile, err := filepath.Abs(value)
			if err != nil {
				return []error{err}
			}

			if _, err := os.Stat(valfile); os.IsNotExist(err) {
				return []error{err}
			}
		}

		outputValuesFile, err := st.GenerateOutputFilePath(release, opts.OutputFileTemplate)
		if err != nil {
			return []error{err}
		}

		if err := os.MkdirAll(filepath.Dir(outputValuesFile), 0755); err != nil {
			return []error{err}
		}

		st.logger.Infof("Writing values file %s", outputValuesFile)

		merged := map[string]any{}

		for _, f := range append(generatedFiles, additionalValues...) {
			src := map[string]any{}

			srcBytes, err := st.fs.ReadFile(f)
			if err != nil {
				return []error{fmt.Errorf("reading %s: %w", f, err)}
			}

			if err := yaml.Unmarshal(srcBytes, &src); err != nil {
				return []error{fmt.Errorf("unmarshalling yaml %s: %w", f, err)}
			}

			if err := mergo.Merge(&merged, &src, mergo.WithOverride); err != nil {
				return []error{fmt.Errorf("merging %s: %w", f, err)}
			}
		}

		if len(release.SetValues) > 0 || len(release.SetStringValues) > 0 || len(opts.Set) > 0 {
			// Normalize nested YAML maps to the string keys Helm's parser expects.
			merged = maputil.DeepCopyMap(merged)
			if err := st.applyWriteValuesSet(release, opts.Set, merged); err != nil {
				return []error{fmt.Errorf("applying set values for release %s: %w", release.Name, err)}
			}
		}

		var buf bytes.Buffer

		encoder := yaml.NewEncoder(&buf)
		if err := encoder.Encode(merged); err != nil {
			return []error{err}
		}

		if err := os.WriteFile(outputValuesFile, buf.Bytes(), 0644); err != nil {
			return []error{fmt.Errorf("writing values file %s: %w", outputValuesFile, err)}
		}

		if _, err := st.TriggerCleanupEvent(release, "write-values"); err != nil {
			st.logger.Warnf("warn: %v\n", err)
		}
	}

	return nil
}

// applyWriteValuesSet applies the release's set, setString and set.file entries and the
// CLI --set values onto merged, in the order Helm applies the corresponding flags:
// --set, then --set-string, then --set-file. The entries are rendered into the exact
// flags the release would pass to Helm and replayed with Helm's own strvals parser, so
// the written values match what the release gets when templating. Secrets are resolved
// (excludeSecrets is false): like decrypted `secrets:` files, the output is sensitive.
func (st *HelmState) applyWriteValuesSet(release *ReleaseSpec, cliSet []string, merged map[string]any) error {
	flags, err := st.setFlags(release.SetValues, false)
	if err != nil {
		return err
	}

	var values, files []string
	for pair := range slices.Chunk(flags, 2) {
		switch pair[0] {
		case "--set":
			values = append(values, pair[1])
		case "--set-file":
			files = append(files, pair[1])
		default:
			return fmt.Errorf("unexpected flag %q rendered from the set entries", pair[0])
		}
	}

	for _, value := range append(values, cliSet...) {
		if err := strvals.ParseInto(value, merged); err != nil {
			return err
		}
	}

	stringFlags, err := st.setStringFlags(release.SetStringValues, false)
	if err != nil {
		return err
	}
	for _, value := range flagValues(stringFlags) {
		if err := strvals.ParseIntoString(value, merged); err != nil {
			return err
		}
	}

	for _, file := range files {
		if err := strvals.ParseIntoFile(file, merged, func(path []rune) (any, error) {
			data, err := st.fs.ReadFile(string(path))
			return string(data), err
		}); err != nil {
			return err
		}
	}
	return nil
}

// flagValues returns the value of every "flag value" pair in flags, e.g. the --set-string
// pairs rendered by setStringFlags.
func flagValues(flags []string) []string {
	values := make([]string, 0, len(flags)/2)
	for pair := range slices.Chunk(flags, 2) {
		values = append(values, pair[1])
	}
	return values
}

type LintOpts struct {
	Set         []string
	SkipCleanup bool
}

type LintOpt interface{ Apply(*LintOpts) }

func (o *LintOpts) Apply(opts *LintOpts) {
	*opts = *o
}

// LintReleases wrapper for executing helm lint on the releases
func (st *HelmState) LintReleases(helm helmexec.Interface, additionalValues []string, args []string, workerLimit int, opt ...LintOpt) []error {
	opts := &LintOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	// Reset the extra args if already set, not to break `helm fetch` by adding the args intended for `lint`
	helm.SetExtraArgs()

	errs := []error{}

	if len(args) > 0 {
		helm.SetExtraArgs(args...)
	}

	for i := range st.Releases {
		release := st.Releases[i]

		if !release.Desired() {
			continue
		}

		flags, files, err := st.flagsForLint(helm, &release, 0)

		if !opts.SkipCleanup {
			defer st.removeFiles(files)
		}

		if err != nil {
			errs = append(errs, err)
		}
		// helm lint renders the templates, so give it the kubeVersion that helm template gets.
		// It is not part of flagsForLint, which helm unittest shares.
		if kubeVersion := st.getKubeVersion(&release, ""); kubeVersion != "" {
			flags = append(flags, "--kube-version", kubeVersion)
		}
		for _, value := range additionalValues {
			valfile, err := filepath.Abs(value)
			if err != nil {
				errs = append(errs, err)
			}

			if _, err := os.Stat(valfile); os.IsNotExist(err) {
				errs = append(errs, err)
			}
			flags = append(flags, "--values", valfile)
		}

		if opts.Set != nil {
			for _, s := range opts.Set {
				flags = append(flags, "--set", s)
			}
		}

		if len(errs) == 0 {
			if err := helm.Lint(release.Name, release.ChartPathOrName(), flags...); err != nil {
				errs = append(errs, err)
			}
		}

		if _, err := st.TriggerCleanupEvent(&release, "lint"); err != nil {
			st.logger.Warnf("warn: %v\n", err)
		}
	}

	if len(errs) != 0 {
		return errs
	}

	return nil
}

// UnittestOpts is the options for the unittest command
type UnittestOpts struct {
	Set         []string
	SkipCleanup bool
	FailFast    bool
	Color       bool
	DebugPlugin bool
}

// UnittestOpt is a functional option for UnittestOpts
type UnittestOpt interface {
	Apply(*UnittestOpts)
}

// Apply implements UnittestOpt
func (o *UnittestOpts) Apply(opts *UnittestOpts) {
	*opts = *o
}

// UnittestReleases runs helm unittest on each release that has unitTests defined.
// The workerLimit parameter is currently unused but kept for API consistency with
// similar methods (e.g., LintReleases).
func (st *HelmState) UnittestReleases(helm helmexec.Interface, additionalValues []string, args []string, _ int, opt ...UnittestOpt) []error {
	opts := &UnittestOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	helm.SetExtraArgs()

	errs := []error{}

	if len(args) > 0 {
		helm.SetExtraArgs(args...)
	}

	for i := range st.Releases {
		// With --fail-fast, stop before starting the next release once any error
		// has been reported, whether it came from helm unittest itself or from
		// the per-release validation below.
		if opts.FailFast && len(errs) > 0 {
			break
		}

		release := st.Releases[i]

		if !release.Desired() {
			continue
		}

		if len(release.UnitTests) == 0 {
			continue
		}

		flags, files, err := st.flagsForLint(helm, &release, 0)

		if !opts.SkipCleanup {
			defer st.removeFiles(files)
		}

		releaseErr := false
		if err != nil {
			errs = append(errs, err)
			releaseErr = true
		}
		for _, value := range additionalValues {
			valfile, err := filepath.Abs(value)
			if err != nil {
				errs = append(errs, err)
				releaseErr = true
				break
			}

			// Check for any stat error (not just IsNotExist) to also catch
			// permission denied, I/O errors, etc. before passing to helm.
			// This intentionally differs from LintReleases which only checks IsNotExist.
			if _, err := os.Stat(valfile); err != nil {
				errs = append(errs, err)
				releaseErr = true
				break
			}
			flags = append(flags, "--values", valfile)
		}

		if releaseErr {
			continue
		}

		if opts.Set != nil {
			for _, s := range opts.Set {
				flags = append(flags, "--set", s)
			}
		}

		if opts.FailFast {
			flags = append(flags, "--failfast")
		}

		if opts.Color {
			// In Helm 4, --color is parsed by Helm itself before reaching the plugin.
			// See https://github.com/helmfile/helmfile/issues/2280 for details.
			// Skip the flag with a warning since helm-unittest does not currently
			// support an env var alternative for colored output.
			if helm.IsHelm4() {
				st.logger.Warnf("warn: --color flag is not supported with Helm 4 due to flag parsing issues, ignoring\n")
			} else {
				flags = append(flags, "--color")
			}
		}

		if opts.DebugPlugin {
			flags = append(flags, "--debugPlugin")
		}

		// Add unit test file/directory paths as glob patterns for --file flag.
		// Paths are relative to the chart directory (matching helm-unittest conventions).
		// If the path has no glob characters and does not look like a YAML file,
		// treat it as a directory and append a glob suffix.
		// Validate and add unit test file/directory paths.
		// Reject absolute paths and paths that escape the chart directory via "..".
		for _, testPath := range release.UnitTests {
			cleanPath := filepath.Clean(testPath)
			if filepath.IsAbs(cleanPath) || cleanPath == ".." || strings.HasPrefix(cleanPath, ".."+string(filepath.Separator)) {
				errs = append(errs, fmt.Errorf("release %q: unitTests path %q must be a relative path within the chart directory", release.Name, testPath))
				releaseErr = true
				break
			}
			if !strings.ContainsAny(testPath, "*?[") {
				lowerPath := strings.ToLower(testPath)
				if !strings.HasSuffix(lowerPath, ".yaml") && !strings.HasSuffix(lowerPath, ".yml") {
					testPath = strings.TrimRight(testPath, "/") + "/*_test.yaml"
				}
			}
			flags = append(flags, "--file", testPath)
		}

		// A rejected path leaves the --file flags incomplete, so the release must
		// not be unit-tested at all (and gets no cleanup event for that reason).
		if releaseErr {
			continue
		}

		if err := helm.Unittest(release.Name, release.ChartPathOrName(), flags...); err != nil {
			errs = append(errs, err)
		}

		if _, err := st.TriggerCleanupEvent(&release, "unittest"); err != nil {
			st.logger.Warnf("warn: %v\n", err)
		}
	}

	if len(errs) != 0 {
		return errs
	}

	return nil
}

type diffResult struct {
	release *ReleaseSpec
	err     *ReleaseError
	buf     *bytes.Buffer
}

type diffPrepareResult struct {
	release                 *ReleaseSpec
	flags                   []string
	errors                  []*ReleaseError
	files                   []string
	upgradeDueToSkippedDiff bool
	suppressDiff            bool
	// deployed reports whether the release exists in the "deployed" state.
	// It is only populated when the caller acts on the diff result
	// (detailedExitCode); it is always false for a plain diff.
	deployed bool
}

// commonDiffFlags returns common flags for helm diff, not in release-specific context
func (st *HelmState) commonDiffFlags(detailedExitCode bool, stripTrailingCR bool, includeTests bool, suppress []string, suppressSecrets bool, showSecrets bool, noHooks bool, opt *DiffOpts) []string {
	var flags = []string{}

	if detailedExitCode {
		flags = append(flags, "--detailed-exitcode")
	}

	if stripTrailingCR {
		flags = append(flags, "--strip-trailing-cr")
	}

	if includeTests {
		flags = append(flags, "--include-tests")
	}

	for _, s := range suppress {
		flags = append(flags, "--suppress", s)
	}

	if suppressSecrets {
		flags = append(flags, "--suppress-secrets")
	}

	if showSecrets {
		flags = append(flags, "--show-secrets")
	}

	if noHooks {
		flags = append(flags, "--no-hooks")
	}

	if opt.NoColor {
		flags = append(flags, "--no-color")
	} else if opt.Color {
		flags = append(flags, "--color")
	}

	if opt.Context > 0 {
		flags = append(flags, "--context", fmt.Sprintf("%d", opt.Context))
	}

	if opt.Output != "" {
		flags = append(flags, "--output", opt.Output)
	}

	if opt.Set != nil {
		for _, s := range opt.Set {
			flags = append(flags, "--set", s)
		}
	}
	flags = st.appendExtraDiffFlags(flags, opt)

	return flags
}

func (st *HelmState) prepareDiffReleases(helm helmexec.Interface, additionalValues []string, concurrency int, detailedExitCode bool, stripTrailingCR bool, includeTests bool, suppress []string, suppressSecrets bool, showSecrets bool, noHooks bool, opts ...DiffOpt) ([]diffPrepareResult, []error) {
	opt := &DiffOpts{}
	for _, o := range opts {
		o.Apply(opt)
	}
	// While diffing without --show-secrets, keep `secretref+...` entries
	// unresolved in temporary values files so secret values don't leak into
	// the diff output. See https://github.com/helmfile/helmfile/issues/2738
	opt.ExcludeSecrets = !showSecrets

	mu := &sync.RWMutex{}
	deployedReleases := map[string]bool{}

	isDeployed := func(r *ReleaseSpec) (bool, error) {
		id := ReleaseToID(r)

		mu.RLock()
		v, ok := deployedReleases[id]
		mu.RUnlock()

		if ok {
			return v, nil
		}

		// A release that exists but is not in the "deployed" state (failed,
		// pending, ...) is reported as not-deployed so that the diff/apply
		// pipeline below triggers the upgrade instead of skipping it.
		installed, v, chart, err := st.releaseInstallState(st.createHelmContext(r, 0), helm, *r)
		if err != nil {
			return false, err
		}
		opt.Summary.recordInstallState(r, installed, chart)

		mu.Lock()
		deployedReleases[id] = v
		mu.Unlock()

		return v, nil
	}

	releases := []*ReleaseSpec{}
	for i := range st.Releases {
		if !st.Releases[i].Desired() {
			continue
		}
		if st.Releases[i].Installed != nil && !*(st.Releases[i].Installed) {
			continue
		}
		releases = append(releases, &st.Releases[i])
	}

	numReleases := len(releases)
	jobs := make(chan *ReleaseSpec, numReleases)
	results := make(chan diffPrepareResult, numReleases)
	resultsMap := map[string]diffPrepareResult{}
	commonDiffFlags := st.commonDiffFlags(detailedExitCode, stripTrailingCR, includeTests, suppress, suppressSecrets, showSecrets, noHooks, opt)

	rs := []diffPrepareResult{}
	errs := []error{}

	mut := sync.Mutex{}

	st.scatterGather(
		concurrency,
		numReleases,
		func() {
			for i := range numReleases {
				jobs <- releases[i]
			}
			close(jobs)
		},
		func(workerIndex int) {
			for release := range jobs {
				errs := []error{}

				st.ApplyOverrides(release)

				suppressDiff := false
				if release.SuppressDiff != nil && *release.SuppressDiff {
					suppressDiff = true
				}

				if opt.SkipDiffOnInstall {
					deployed, err := isDeployed(release)
					if err != nil {
						errs = append(errs, err)
					} else if !deployed {
						results <- diffPrepareResult{release: release, upgradeDueToSkippedDiff: true, suppressDiff: suppressDiff}
						continue
					}
				}

				var disableValidation bool
				if (release.DisableValidationOnInstall != nil && *release.DisableValidationOnInstall) || opt.SkipDiffValidationOnInstall {
					deployed, err := isDeployed(release)
					if err != nil {
						errs = append(errs, err)
					} else {
						disableValidation = !deployed
					}
				}

				// TODO We need a long-term fix for this :)
				// See https://github.com/roboll/helmfile/issues/737
				mut.Lock()
				// release level diff flags in here
				flags, files, err := st.flagsForDiff(helm, release, disableValidation, workerIndex, opt)
				mut.Unlock()
				if err != nil {
					errs = append(errs, err)
				}

				for _, value := range additionalValues {
					valfile, err := filepath.Abs(value)
					if err != nil {
						errs = append(errs, err)
					}

					if _, err := os.Stat(valfile); os.IsNotExist(err) {
						errs = append(errs, err)
					}
					flags = append(flags, "--values", valfile)
				}

				flags = st.appendValuesControlModeFlag(flags, opt.ReuseValues, opt.ResetValues, release)

				// Determine the deployed state for every diffed release, but
				// only when the caller treats a "changed" result as actionable
				// (helmfile apply, or diff --detailed-exitcode): a non-deployed
				// (failed/pending) release must be re-upgraded even when the
				// diff shows no changes. A plain `helmfile diff` never acts on
				// the result, so it skips this extra, unconditional `helm list`
				// probe (the flag-specific isDeployed calls in the branches
				// above remain, as they predate this behavior). The isDeployed
				// cache usually already holds the answer from the branches
				// above.
				var deployed bool
				if detailedExitCode && len(errs) == 0 {
					deployed, err = isDeployed(release)
					if err != nil {
						errs = append(errs, err)
					}
				}

				flags = append(flags, commonDiffFlags...)

				if len(errs) > 0 {
					rsErrs := make([]*ReleaseError, len(errs))
					for i, e := range errs {
						rsErrs[i] = newReleaseFailedError(release, e)
					}
					opt.Summary.recordError(release, rsErrs[0])
					results <- diffPrepareResult{errors: rsErrs, files: files, suppressDiff: suppressDiff}
				} else {
					results <- diffPrepareResult{release: release, flags: flags, errors: []*ReleaseError{}, files: files, suppressDiff: suppressDiff, deployed: deployed}
				}
			}
		},
		func() {
			for range numReleases {
				res := <-results
				if len(res.errors) > 0 {
					for _, e := range res.errors {
						errs = append(errs, e)
					}
				} else if res.release != nil {
					resultsMap[ReleaseToID(res.release)] = res
				}
			}
		},
	)

	for _, r := range releases {
		if p, ok := resultsMap[ReleaseToID(r)]; ok {
			rs = append(rs, p)
		}
	}

	return rs, errs
}

func (st *HelmState) createHelmContext(spec *ReleaseSpec, workerIndex int) helmexec.HelmContext {
	historyMax := 10
	if st.HelmDefaults.HistoryMax != nil {
		historyMax = *st.HelmDefaults.HistoryMax
	}
	if spec.HistoryMax != nil {
		historyMax = *spec.HistoryMax
	}

	return helmexec.HelmContext{
		WorkerIndex: workerIndex,
		HistoryMax:  historyMax,
	}
}

func (st *HelmState) createHelmContextWithWriter(spec *ReleaseSpec, w io.Writer) helmexec.HelmContext {
	ctx := st.createHelmContext(spec, 0)

	ctx.Writer = w

	return ctx
}

type DiffOpts struct {
	Context int
	Output  string
	// Color forces the color output on helm-diff.
	// This takes effect only when NoColor is false.
	Color bool
	// NoColor forces disabling the color output on helm-diff.
	// If this is true, Color has no effect.
	NoColor                     bool
	Set                         []string
	SkipCleanup                 bool
	SkipDiffOnInstall           bool
	SkipDiffValidationOnInstall bool
	DiffArgs                    string
	// TemplateArgs are extra args appended to the helm template/diff rendering
	// (e.g. "--dry-run=server" to enable the helm lookup function during `helmfile
	// apply`/`diff`, which render via helm-diff). See issue #1833.
	TemplateArgs            string
	ReuseValues             bool
	ResetValues             bool
	PostRenderer            string
	PostRendererArgs        []string
	SuppressOutputLineRegex []string
	SkipSchemaValidation    bool
	TakeOwnership           bool
	ServerSide              string
	// DetectedKubeVersion is the Kubernetes version detected from the cluster.
	// This is used when kubeVersion is not specified in helmfile.yaml
	DetectedKubeVersion string
	// ExcludeSecrets makes vals leave `secretref+...` entries in values
	// unresolved while rendering temporary values files for diffing, so that
	// secret values never leak into the diff output. Enabled for
	// `helmfile diff` unless --show-secrets is set.
	// See https://github.com/helmfile/helmfile/issues/2738
	ExcludeSecrets bool
	// Summary, when set, receives what the diff found for each release, and
	// makes the diff go on past releases that fail to prepare. It forces
	// helm-diff's --detailed-exitcode, which tells changed releases apart.
	Summary *DiffSummary
}

func (o *DiffOpts) Apply(opts *DiffOpts) {
	*opts = *o
}

type DiffOpt interface{ Apply(*DiffOpts) }

// DiffReleases wrapper for executing helm diff on the releases
// It returns releases that had any changes, and errors if any.
//
// This function has responsibility to stabilize the order of writes to stdout from multiple concurrent helm-diff runs.
// It's required to use the stdout from helmfile-diff to detect if there was another change(s) between 2 points in time.
// For example, terraform-provider-helmfile runs a helmfile-diff on `terraform plan` and another on `terraform apply`.
// `terraform`, by design, fails when helmfile-diff outputs were not equivalent.
// Stabilized helmfile-diff output rescues that.
func (st *HelmState) DiffReleases(helm helmexec.Interface, additionalValues []string, workerLimit int, detailedExitCode bool, stripTrailingCR bool, includeTests bool, suppress []string, suppressSecrets, showSecrets, noHooks bool, suppressDiff, triggerCleanupEvents bool, opt ...DiffOpt) ([]ReleaseSpec, []error) {
	opts := &DiffOpts{}
	for _, o := range opt {
		o.Apply(opts)
	}

	// A summary must tell changed releases from unchanged ones, which helm-diff
	// only reports through its exit code under --detailed-exitcode.
	if opts.Summary != nil {
		detailedExitCode = true
	}

	preps, prepErrs := st.prepareDiffReleases(helm, additionalValues, workerLimit, detailedExitCode, stripTrailingCR, includeTests, suppress, suppressSecrets, showSecrets, noHooks, opts)

	if !opts.SkipCleanup {
		defer func() {
			for _, p := range preps {
				st.removeFiles(p.files)
			}
		}()
	}

	// A summary reports the failed releases and still diffs the others.
	if len(prepErrs) > 0 && opts.Summary == nil {
		return []ReleaseSpec{}, prepErrs
	}

	jobQueue := make(chan *diffPrepareResult, len(preps))
	results := make(chan diffResult, len(preps))

	rs := []ReleaseSpec{}
	outputs := map[string]*bytes.Buffer{}
	errs := append([]error{}, prepErrs...)

	// The exit code returned by helm-diff when it detected any changes
	HelmDiffExitCodeChanged := 2

	st.scatterGather(
		workerLimit,
		len(preps),
		func() {
			for i := range preps {
				jobQueue <- &preps[i]
			}
			close(jobQueue)
		},
		func(workerIndex int) {
			for prep := range jobQueue {
				flags := prep.flags
				release := prep.release
				buf := &bytes.Buffer{}

				relCtx, relSpan := st.startReleaseSpan("diff", release)
				diffStart := time.Now()

				releaseSuppressDiff := suppressDiff
				if prep.suppressDiff {
					releaseSuppressDiff = true
				}

				// Use ChartPath directly if already set (normalized during chart preparation),
				// otherwise normalize the original chart name.
				chartPath := release.ChartPathOrName()
				if release.ChartPath == "" {
					chartPath = normalizeChart(st.basePath, chartPath)
				}

				var diffSpanErr error
				if prep.upgradeDueToSkippedDiff {
					// Code 2 (changes detected) is an expected outcome, not a
					// span/metric error.
					results <- diffResult{release, &ReleaseError{ReleaseSpec: release, err: nil, Code: HelmDiffExitCodeChanged}, buf}
				} else if err := st.withChartOperationLock(release, chartPath, func() error {
					diffContext := st.createHelmContextWithWriter(release, buf)
					diffContext.Ctx = relCtx
					return helm.DiffRelease(diffContext, release.Name, chartPath, release.Namespace, releaseSuppressDiff, flags...)
				}); err != nil {
					var relErr *ReleaseError
					switch e := err.(type) {
					case helmexec.ExitError:
						// Propagate any non-zero exit status from the external command like `helm` that is failed under the hood
						relErr = &ReleaseError{release, err, e.ExitStatus()}
					default:
						relErr = &ReleaseError{release, err, 0}
					}
					results <- diffResult{release, relErr, buf}
					if relErr.Code != HelmDiffExitCodeChanged {
						diffSpanErr = relErr
					}
				} else if detailedExitCode && !prep.deployed {
					// diff found no changes, but the release is not in the
					// "deployed" state: report it as changed so that apply
					// reruns the upgrade instead of silently skipping a
					// failed release.
					st.logger.Infof("Release %s is not in the deployed state; treating it as changed", release.Name)
					results <- diffResult{release, &ReleaseError{ReleaseSpec: release, err: nil, Code: HelmDiffExitCodeChanged}, buf}
				} else {
					// diff succeeded, found no changes
					results <- diffResult{release, nil, buf}
				}

				if triggerCleanupEvents {
					if _, err := st.TriggerCleanupEvent(prep.release, "diff", relCtx); err != nil {
						st.logger.Warnf("warn: %v\n", err)
					}
				}

				endReleaseSpan(relSpan, "diff", release, diffStart, diffSpanErr)
			}
		},
		func() {
			for range preps {
				res := <-results
				switch {
				case res.err == nil:
					opts.Summary.recordDiff(res.release, false)
				case res.err.Code == HelmDiffExitCodeChanged:
					opts.Summary.recordDiff(res.release, true)
				default:
					opts.Summary.recordError(res.release, res.err)
				}
				if res.err != nil {
					errs = append(errs, res.err)
					if res.err.Code == HelmDiffExitCodeChanged {
						rs = append(rs, *res.err.ReleaseSpec)
					}
				}

				outputs[ReleaseToID(res.release)] = res.buf
			}
		},
	)

	for _, p := range preps {
		id := ReleaseToID(p.release)
		if stdout, ok := outputs[id]; ok {
			fmt.Print(stdout.String())
		} else {
			panic(fmt.Sprintf("missing output for release %s", id))
		}
	}

	return rs, errs
}

func (st *HelmState) ReleaseStatuses(helm helmexec.Interface, workerLimit int) []error {
	return st.scatterGatherReleases(helm, workerLimit, "status", skipUndesired, func(ctx gocontext.Context, release ReleaseSpec, workerIndex int) error {
		if !release.Desired() {
			return nil
		}

		st.ApplyOverrides(&release)

		flags := []string{}
		if release.Namespace != "" {
			flags = append(flags, "--namespace", release.Namespace)
		}
		flags = st.appendConnectionFlags(flags, &release)

		statusContext := st.createHelmContext(&release, workerIndex)
		statusContext.Ctx = ctx
		defer st.cleanupAfterRelease(ctx, &release, "status")
		return helm.ReleaseStatus(statusContext, release.Name, flags...)
	})
}

// DeleteReleases wrapper for executing helm delete on the releases.
// deleteWait and deleteTimeout are the --deleteWait and --deleteTimeout flags.
// deleteWait turns on "helm uninstall --wait" for every release, and a
// deleteTimeout greater than zero overrides the deleteTimeout of the release
// and of helmDefaults. A deleteTimeout of zero keeps the deleteTimeout of the
// helmfile, or the default of helm when the helmfile sets none.
func (st *HelmState) DeleteReleases(affectedReleases *AffectedReleases, helm helmexec.Interface, concurrency int, purge bool, cascade string, deleteWait bool, deleteTimeout int) []error {
	// m guards affectedReleases, which is mutated by concurrent workers.
	m := new(sync.Mutex)

	return st.scatterGatherReleases(helm, concurrency, "delete", nil, func(ctx gocontext.Context, release ReleaseSpec, workerIndex int) error {
		st.ApplyOverrides(&release)

		flags := make([]string, 0)
		flags = st.appendConnectionFlags(flags, &release)
		flags = st.appendCascadeFlags(flags, helm, &release, cascade)
		// The flags override the settings of the release and of helmDefaults.
		if deleteWait {
			deleteWaitFlag := true
			release.DeleteWait = &deleteWaitFlag
		}
		if deleteTimeout > 0 {
			deleteTimeoutFlag := deleteTimeout
			release.DeleteTimeout = &deleteTimeoutFlag
		}
		flags = st.appendDeleteWaitFlags(flags, &release)
		if release.Namespace != "" {
			flags = append(flags, "--namespace", release.Namespace)
		}
		context := st.createHelmContext(&release, workerIndex)
		context.Ctx = ctx

		defer st.cleanupAfterRelease(ctx, &release, "delete")

		start := time.Now()
		if _, err := st.triggerReleaseEvent("preuninstall", nil, &release, "delete", ctx); err != nil {
			release.duration = time.Since(start)

			m.Lock()
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, &release)
			m.Unlock()

			return err
		}

		if err := helm.DeleteRelease(context, release.Name, flags...); err != nil {
			release.duration = time.Since(start)

			m.Lock()
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, &release)
			m.Unlock()
			return err
		}

		if _, err := st.triggerReleaseEvent("postuninstall", nil, &release, "delete", ctx); err != nil {
			release.duration = time.Since(start)

			m.Lock()
			affectedReleases.DeleteFailed = append(affectedReleases.DeleteFailed, &release)
			m.Unlock()
			return err
		}
		release.duration = time.Since(start)

		m.Lock()
		affectedReleases.Deleted = append(affectedReleases.Deleted, &release)
		m.Unlock()
		return nil
	})
}

// cleanupAfterRelease runs the cleanup hooks of a release once the command is done with it.
func (st *HelmState) cleanupAfterRelease(ctx gocontext.Context, release *ReleaseSpec, helmfileCommand string) {
	if len(release.Hooks) == 0 {
		return
	}
	if _, err := st.TriggerCleanupEvent(release, helmfileCommand, ctx); err != nil {
		st.logger.Warnf("warn: %v\n", err)
	}
}

type TestOpts struct {
	Logs bool
}

type TestOption func(*TestOpts)

func Logs(v bool) func(*TestOpts) {
	return func(o *TestOpts) {
		o.Logs = v
	}
}

// TestReleases wrapper for executing helm test on the releases
func (st *HelmState) TestReleases(helm helmexec.Interface, cleanup bool, timeout int, concurrency int, options ...TestOption) []error {
	var opts TestOpts

	for _, o := range options {
		o(&opts)
	}

	return st.scatterGatherReleases(helm, concurrency, "test", skipUndesired, func(ctx gocontext.Context, release ReleaseSpec, workerIndex int) error {
		if !release.Desired() {
			return nil
		}

		flags := []string{}
		if release.Namespace != "" {
			flags = append(flags, "--namespace", release.Namespace)
		}
		if opts.Logs {
			flags = append(flags, "--logs")
		}

		if timeout == EmptyTimeout {
			flags = append(flags, st.timeoutFlags(&release, nil)...)
		} else {
			duration := strconv.Itoa(timeout)
			duration += "s"
			flags = append(flags, "--timeout", duration)
		}

		flags = st.appendConnectionFlags(flags, &release)

		testContext := st.createHelmContext(&release, workerIndex)
		testContext.Ctx = ctx
		defer st.cleanupAfterRelease(ctx, &release, "test")
		return helm.TestRelease(testContext, release.Name, flags...)
	})
}

// Clean will remove any generated secrets
func (st *HelmState) Clean() []error {
	return nil
}

func (st *HelmState) GetReleasesWithOverrides() ([]ReleaseSpec, error) {
	var rs []ReleaseSpec
	for _, r := range st.Releases {
		spec := r
		st.ApplyOverrides(&spec)
		rs = append(rs, spec)
	}
	return rs, nil
}

func (st *HelmState) GetReleasesWithLabels() []ReleaseSpec {
	var rs []ReleaseSpec
	for _, r := range st.Releases {
		spec := r
		labels := map[string]string{}
		// apply common labels
		maps.Copy(labels, st.CommonLabels)
		maps.Copy(labels, spec.Labels)
		// Let the release name, namespace, and chart be used as a tag
		labels["name"] = r.Name
		labels["namespace"] = r.Namespace
		// Strip off just the last portion for the name stable/newrelic would give newrelic
		chartSplit := strings.Split(r.Chart, "/")
		labels["chart"] = chartSplit[len(chartSplit)-1]
		spec.Labels = labels
		rs = append(rs, spec)
	}
	return rs
}

// reservedLabelWarnings reports user-defined "dir" labels, which are shadowed
// by the auto-populated value at match time. Scheduled to become an error.
func (st *HelmState) reservedLabelWarnings() []string {
	var warnings []string
	if _, ok := st.CommonLabels[DirLabel]; ok {
		warnings = append(warnings, fmt.Sprintf("commonLabels uses reserved key %q (auto-populated for dir-based filtering); it is ignored for selectors and will be rejected in a future release, rename it", DirLabel))
	}
	for _, name := range slices.Sorted(maps.Keys(st.Templates)) {
		if _, ok := st.Templates[name].Labels[DirLabel]; ok {
			warnings = append(warnings, fmt.Sprintf("template %q uses reserved label key %q (auto-populated for dir-based filtering); it is ignored for selectors and will be rejected in a future release, rename it", name, DirLabel))
		}
	}
	for _, r := range st.Releases {
		if _, ok := r.Labels[DirLabel]; ok {
			warnings = append(warnings, fmt.Sprintf("release %q uses reserved label key %q (auto-populated for dir-based filtering); it is ignored for selectors and will be rejected in a future release, rename it", r.Name, DirLabel))
		}
	}
	return warnings
}

// dirLabel returns the auto-populated "dir" label value: basePath relative
// to rootDir in normalized slash form, or "" when either is unset or basePath
// escapes rootDir via "..". Releases from such states (remote helmfiles,
// outside-root sub-helmfiles loaded via `helmfiles: ../shared/...`) carry no
// dir label and do not participate in dir-based filtering. basePath may be
// "." in single-file mode; the caller has chdir'd to the state's directory
// by then so filepath.Abs returns the correct absolute path.
func (st *HelmState) dirLabel() string {
	if st.rootDir == "" || st.basePath == "" {
		return ""
	}
	base := st.basePath
	if !filepath.IsAbs(base) {
		abs, err := st.absPath(base)
		if err != nil {
			return ""
		}
		base = abs
	}
	rel, ok := DirRelativeToRoot(st.rootDir, base)
	if !ok {
		return ""
	}
	return rel
}

// absPath resolves p against the state's filesystem abstraction so paths
// like "." land in the active state directory both in production (where
// within() has chdir'd) and in tests (which simulate CWD via a fake FS).
func (st *HelmState) absPath(p string) (string, error) {
	if st.fs != nil && st.fs.Abs != nil {
		return st.fs.Abs(p)
	}
	return filepath.Abs(p)
}

func (st *HelmState) SelectReleases(includeNeeds bool, includeTransitiveNeeds bool) ([]Release, error) {
	values := st.Values()
	rs, err := markExcludedReleases(st.Releases, st.Selectors, values, st.dirLabel(), includeNeeds, includeTransitiveNeeds)
	if err != nil {
		return nil, err
	}
	return rs, nil
}

func markExcludedReleases(releases []ReleaseSpec, selectors []string, values map[string]any, dirLabel string, includeNeeds bool, includeTransitiveNeeds bool) ([]Release, error) {
	var filteredReleases []Release
	filters := []ReleaseFilter{}
	for _, label := range selectors {
		f, err := ParseLabels(label)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
	}
	for _, r := range releases {
		var filterMatch bool
		matchTarget := withDirLabel(r, dirLabel)
		for _, f := range filters {
			if f.Match(matchTarget) {
				filterMatch = true
				break
			}
		}
		var conditionMatch bool
		conditionMatch, err := ConditionEnabled(r, values)
		if err != nil {
			return nil, fmt.Errorf("failed to parse condition in release %s: %w", r.Name, err)
		}
		// reset the labels to the original
		res := Release{
			ReleaseSpec: r,
			Filtered:    (len(filters) > 0 && !filterMatch) || (!conditionMatch),
		}
		filteredReleases = append(filteredReleases, res)
	}
	if includeTransitiveNeeds {
		unmarkNeedsAndTransitives(filteredReleases, releases)
	} else if includeNeeds {
		unmarkNeedsDirectOnly(filteredReleases)
	}
	return filteredReleases, nil
}

// ConditionEnabled checks if a release condition is enabled based on the provided values.
// It takes a ReleaseSpec and a map of values as input.
// If the condition is not specified, it returns true.
// If the condition is a boolean literal (true/false), it returns the corresponding boolean value.
// If the condition is specified but not a boolean literal or in the form 'foo.enabled', it returns an error.
// If the condition is specified and the corresponding value is found in the values map,
// it checks if the 'enabled' field is set to true. If so, it returns true.
// Otherwise, it returns false.
// If the condition is specified but the corresponding value is not found in the values map,
// it returns an error.
func ConditionEnabled(r ReleaseSpec, values map[string]any) (bool, error) {
	if len(r.Condition) == 0 {
		return true, nil
	}

	switch strings.ToLower(r.Condition) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}

	iValues := values
	keys := strings.Split(r.Condition, ".")
	if keys[len(keys)-1] != "enabled" {
		return false, fmt.Errorf("Condition value must be in the form 'foo.enabled' where 'foo' can be modified as necessary")
	}

	for i, key := range keys[:len(keys)-1] {
		currentKey := strings.Join(keys[:i+1], ".")
		value, ok := iValues[key]
		if !ok {
			return false, fmt.Errorf("environment values field '%s' not found", currentKey)
		}

		iValues, ok = value.(map[string]any)
		if !ok {
			return false, fmt.Errorf("environment values field '%s' is not a map", currentKey)
		}
	}

	enabled, ok := iValues["enabled"]

	if !ok {
		return false, nil
	}

	e, ok := enabled.(bool)

	if !ok {
		return false, nil
	}

	return e, nil
}

func unmarkNeedsAndTransitives(filteredReleases []Release, allReleases []ReleaseSpec) {
	needsWithTranstives := collectAllNeedsWithTransitives(filteredReleases, allReleases)
	unmarkReleases(needsWithTranstives, filteredReleases)
}

func unmarkNeedsDirectOnly(filteredReleases []Release) {
	directNeeds := collectDirectNeedsOnly(filteredReleases)
	unmarkReleases(directNeeds, filteredReleases)
}

func collectDirectNeedsOnly(filteredReleases []Release) map[string]struct{} {
	directNeeds := map[string]struct{}{}
	for _, r := range filteredReleases {
		if !r.Filtered {
			for _, need := range r.ReleaseSpec.Needs {
				// After ApplyOverrides/reformat(), need IDs are already fully-qualified
				// (matching ReleaseToID format), so we collect them as-is.
				directNeeds[need] = struct{}{}
			}
		}
	}
	return directNeeds
}

func collectAllNeedsWithTransitives(filteredReleases []Release, allReleases []ReleaseSpec) map[string]struct{} {
	// Build an ID→ReleaseSpec map for efficient lookup by fully-qualified ID,
	// avoiding cross-namespace ambiguity from name-based matching.
	idToRelease := map[string]ReleaseSpec{}
	for _, r := range allReleases {
		idToRelease[ReleaseToID(&r)] = r
	}

	needsWithTranstives := map[string]struct{}{}
	for _, r := range filteredReleases {
		if !r.Filtered {
			collectNeedsWithTransitives(r.ReleaseSpec, idToRelease, needsWithTranstives)
		}
	}
	return needsWithTranstives
}

// unmarkReleases unmarks the releases whose ID is in toUnmark.
//
// When a release with that ID is already selected, the other releases sharing the
// same ID (e.g. the same release defined for several environments) are left filtered:
// the need is already satisfied by the selected one, and unmarking the duplicates on
// top of it would select the same ID more than once.
func unmarkReleases(toUnmark map[string]struct{}, releases []Release) {
	selectedIDs := map[string]struct{}{}
	for _, r := range releases {
		if !r.Filtered {
			selectedIDs[ReleaseToID(&r.ReleaseSpec)] = struct{}{}
		}
	}

	for i, r := range releases {
		id := ReleaseToID(&r.ReleaseSpec)
		_, need := toUnmark[id]
		_, selected := selectedIDs[id]
		if need && !selected {
			releases[i].Filtered = false
		}
	}
}

func collectNeedsWithTransitives(release ReleaseSpec, idToRelease map[string]ReleaseSpec, needsWithTranstives map[string]struct{}) {
	for _, id := range release.Needs {
		if _, exists := needsWithTranstives[id]; !exists {
			needsWithTranstives[id] = struct{}{}
			// After ApplyOverrides/reformat(), need IDs are already fully-qualified
			// (matching ReleaseToID format), so we look up by full ID to avoid
			// cross-namespace ambiguity when multiple releases share the same name.
			if r, ok := idToRelease[id]; ok {
				collectNeedsWithTransitives(r, idToRelease, needsWithTranstives)
			}
		}
	}
}

func (st *HelmState) GetSelectedReleases(includeNeeds bool, includeTransitiveNeeds bool) ([]ReleaseSpec, error) {
	filteredReleases, err := st.SelectReleases(includeNeeds, includeTransitiveNeeds)
	if err != nil {
		return nil, err
	}
	var releases []ReleaseSpec
	for _, r := range filteredReleases {
		if !r.Filtered {
			releases = append(releases, r.ReleaseSpec)
		}
	}

	return releases, nil
}

// FilterReleases allows for the execution of helm commands against a subset of the releases in the helmfile.
func (st *HelmState) FilterReleases(includeNeeds bool, includeTransitiveNeeds bool) error {
	releases, err := st.GetSelectedReleases(includeNeeds, includeTransitiveNeeds)
	if err != nil {
		return err
	}
	st.Releases = releases
	return nil
}

func (st *HelmState) TriggerGlobalPrepareEvent(helmfileCommand string) (bool, error) {
	return st.triggerGlobalReleaseEvent("prepare", nil, helmfileCommand)
}

func (st *HelmState) TriggerGlobalCleanupEvent(helmfileCommand string, evtErr error) (bool, error) {
	return st.triggerGlobalReleaseEvent("cleanup", evtErr, helmfileCommand)
}

func (st *HelmState) triggerGlobalReleaseEvent(evt string, evtErr error, helmfileCmd string, parent ...gocontext.Context) (bool, error) {
	bus := &event.Bus{
		Hooks:         st.Hooks,
		StateFilePath: st.FilePath,
		BasePath:      st.basePath,
		Namespace:     st.OverrideNamespace,
		Chart:         st.OverrideChart,
		Env:           st.Env,
		Logger:        st.logger,
		Fs:            st.fs,
		Ctx:           traceOnlyContext(parent...),
	}
	data := map[string]any{
		"HelmfileCommand": helmfileCmd,
	}
	return bus.Trigger(evt, evtErr, data)
}

func (st *HelmState) triggerPrepareEvent(r *ReleaseSpec, helmfileCommand string) (bool, error) {
	return st.triggerReleaseEvent("prepare", nil, r, helmfileCommand)
}

func (st *HelmState) TriggerCleanupEvent(r *ReleaseSpec, helmfileCommand string, parent ...gocontext.Context) (bool, error) {
	return st.triggerReleaseEvent("cleanup", nil, r, helmfileCommand, parent...)
}

func (st *HelmState) triggerPresyncEvent(r *ReleaseSpec, helmfileCommand string, parent ...gocontext.Context) (bool, error) {
	return st.triggerReleaseEvent("presync", nil, r, helmfileCommand, parent...)
}

func (st *HelmState) triggerPostsyncEvent(r *ReleaseSpec, evtErr error, helmfileCommand string, parent ...gocontext.Context) (bool, error) {
	return st.triggerReleaseEvent("postsync", evtErr, r, helmfileCommand, parent...)
}

func (st *HelmState) TriggerPreapplyEvent(r *ReleaseSpec, helmfileCommand string) (bool, error) {
	return st.triggerReleaseEvent("preapply", nil, r, helmfileCommand)
}

func (st *HelmState) triggerReleaseEvent(evt string, evtErr error, r *ReleaseSpec, helmfileCmd string, parent ...gocontext.Context) (bool, error) {
	bus := &event.Bus{
		Hooks:         r.Hooks,
		StateFilePath: st.FilePath,
		BasePath:      st.basePath,
		Namespace:     st.OverrideNamespace,
		Chart:         st.OverrideChart,
		Env:           st.Env,
		Logger:        st.logger,
		Fs:            st.fs,
		Ctx:           traceOnlyContext(parent...),
	}
	vals := st.Values()
	data := map[string]any{
		"Values":          vals,
		"Release":         r,
		"HelmfileCommand": helmfileCmd,
	}

	return bus.Trigger(evt, evtErr, data)
}

// ResolveDeps returns a copy of this helmfile state with the concrete chart version numbers filled in for remote chart dependencies
func (st *HelmState) ResolveDeps() (*HelmState, error) {
	return st.mergeLockedDependencies()
}

// UpdateDeps wrapper for updating dependencies on the releases
func (st *HelmState) UpdateDeps(helm helmexec.Interface, includeNeeds bool, includeTransitiveNeeds bool) []error {
	var selected []ReleaseSpec

	if len(st.Selectors) > 0 {
		var err error

		// This and releasesNeedCharts ensures that we run operations like helm-dep-build and prepare-hook calls only on
		// releases that are (1) selected by the selectors and (2) to be installed.
		selected, err = st.GetSelectedReleases(includeNeeds, includeTransitiveNeeds)
		if err != nil {
			return []error{err}
		}
	} else {
		selected = st.Releases
	}

	releases := releasesNeedCharts(selected)

	var errs []error

	for _, release := range releases {
		// A release without a chart is built by chartify from its dependencies.
		// Resolving "" would point at the helmfile's own directory.
		if release.ChartPathOrName() == "" {
			st.logger.Debugf("skipped updating dependencies for %s as it has no chart", release.Name)
			continue
		}

		// A local chart is relative to the helmfile, which is not the working
		// directory when helmfile.d holds several files.
		chart := st.resolveLocalChart(release.ChartPathOrName())
		if !st.fs.DirectoryExistsAt(chart) {
			st.logger.Debugf("skipped updating dependencies for remote chart %s", release.Chart)
			continue
		}

		if !st.fs.FileExistsAt(filepath.Join(chart, "Chart.yaml")) {
			st.logger.Debugf("skipped updating dependencies for %s as it does not have a Chart.yaml", release.Chart)
			continue
		}

		if err := helm.UpdateDeps(chart); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) == 0 {
		tempDir := st.tempDir
		if tempDir == nil {
			tempDir = os.MkdirTemp
		}
		_, err := st.updateDependenciesInTempDir(helm, tempDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to update deps: %v", err))
		}
	}

	if len(errs) != 0 {
		return errs
	}
	return nil
}

// DependencyError holds information about a release and its dependency that is not installed.
type DependencyError struct {
	Release    ReleaseSpec
	Dependency ReleaseSpec
}

// HasTransitiveDependencyWithInstalledFalse walks the transitive needs of the release and returns a
// DependencyError for the first release found with installed: false, or nil if there is none.
// The visited map is keyed by release ID so that releases sharing a name are not conflated.
func (st *HelmState) HasTransitiveDependencyWithInstalledFalse(release ReleaseSpec, visited map[string]bool) *DependencyError {
	id := ReleaseToID(&release)
	if visited[id] {
		return nil
	}
	visited[id] = true

	for _, dep := range release.Needs {
		for _, r := range st.Releases {
			// Needs are rewritten into release IDs by ApplyOverrides, so compare them as such.
			if ReleaseToID(&r) == dep {
				if r.Installed != nil && !*r.Installed {
					return &DependencyError{Release: release, Dependency: r}
				}
				if depErr := st.HasTransitiveDependencyWithInstalledFalse(r, visited); depErr != nil {
					return depErr
				}
			}
		}
	}
	return nil
}

// find "Chart.yaml"
func findChartDirectory(topLevelDir string) (string, error) {
	var files []string
	err := filepath.Walk(topLevelDir, func(path string, f os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("error walking through %s: %v", path, err)
		}
		if !f.IsDir() {
			r, err := regexp.MatchString("Chart.yaml", f.Name())
			if err == nil && r {
				files = append(files, path)
			}
		}
		return nil
	})
	if err != nil {
		return topLevelDir, err
	}
	// Sort to get the shortest path
	sort.Strings(files)
	if len(files) > 0 {
		first := files[0]
		return first, nil
	}

	return topLevelDir, errors.New("no Chart.yaml found")
}

// commandRequiresCluster reports whether the helmfile subcommand interacts with
// the cluster. Offline commands (template, lint, build, etc.) return false.
// Unknown commands default to true (safer).
func commandRequiresCluster(helmfileCommand string) bool {
	switch helmfileCommand {
	case "diff", "apply", "sync", "destroy", "delete", "test", "status":
		// Commands that interact with the cluster
		return true
	case "template", "lint", "build", "pull", "fetch", "write-values", "list", "show-dag", "deps", "repos", "cache", "init", "completion", "help", "version":
		// Commands that work locally without cluster access
		return false
	default:
		// For unknown commands, assume cluster access (safer default)
		return true
	}
}

// effectiveTemplateArgs resolves the extra template args to pass to helm rendering as
// a list of args strings, so that each one is split on its own: the --template-args
// flag as its only entry, else the helmDefaults.templateArgs entries. Returns nil
// when neither is set. Mirrors the precedence of DiffArgs (CLI wins over helmDefaults).
func (st *HelmState) effectiveTemplateArgs(cliArgs string) []string {
	switch {
	case cliArgs != "":
		return []string{cliArgs}
	case st.HelmDefaults.TemplateArgs != nil:
		return st.HelmDefaults.TemplateArgs
	}
	return nil
}

// buildChartifyTemplateArgs builds the TemplateArgs string passed to chartify's
// internal helm template invocation. It:
//  1. Merges user-provided args (from --template-args or helmDefaults.templateArgs)
//     into any args already present in chartifyOpts, before the connectivity
//     injection so duplicates (e.g. --dry-run) are deduplicated by Contains checks.
//  2. Injects --kubeconfig / --kube-context when the rendering needs cluster access.
//  3. Auto-adds --dry-run=server for cluster-requiring commands (apply/sync/diff/...)
//     unless --validate is set (Helm 4 mutual exclusion, issue #2355) or --dry-run is
//     already present.
//
// Cluster access is needed when the command inherently requires it OR when the user
// has explicitly opted into server-side templating by passing --dry-run in the
// template args (issue #1833: enables lookup() for `helmfile template`).
//
// This is a pure function (no receiver state read except via params) so it can be
// unit-tested directly. Keep it in sync with processChartification's only caller.
func (st *HelmState) buildChartifyTemplateArgs(helmfileCommand, kubeContext string, validate bool, userTemplateArgs, existingTemplateArgs string) string {
	templateArgs := existingTemplateArgs

	// Step 1: merge user-provided args first so dedup checks below see them.
	if userTemplateArgs != "" {
		if templateArgs == "" {
			templateArgs = strings.TrimSpace(userTemplateArgs)
		} else {
			templateArgs = strings.TrimSpace(templateArgs + " " + userTemplateArgs)
		}
	}

	requiresCluster := commandRequiresCluster(helmfileCommand)

	// Step 2 + 3: inject kube-connection flags and (for cluster commands) --dry-run=server.
	needsKubeConnection := requiresCluster || strings.Contains(templateArgs, "--dry-run")
	if !needsKubeConnection {
		return templateArgs
	}

	var additionalArgs []string

	// Add --kubeconfig if configured (Issue #2444)
	if st.kubeconfig != "" && !strings.Contains(templateArgs, "--kubeconfig") {
		additionalArgs = append(additionalArgs, "--kubeconfig", st.kubeconfig)
	}

	// Add --kube-context if configured (Issue #2309)
	// Note: kube-context is independent of the validate/dry-run mutual exclusion
	if kubeContext != "" && !strings.Contains(templateArgs, "--kube-context") {
		additionalArgs = append(additionalArgs, "--kube-context", kubeContext)
	}

	// Add --dry-run=server for cluster-requiring commands when not already present.
	// It is NOT auto-added for `helmfile template` (the user opts in explicitly via
	// --template-args), to avoid surprising server-side connections.
	// Issue #2355: In Helm 4, --validate and --dry-run are mutually exclusive flags.
	if requiresCluster && !validate && !strings.Contains(templateArgs, "--dry-run") {
		additionalArgs = append(additionalArgs, "--dry-run=server")
	}

	if len(additionalArgs) == 0 {
		return templateArgs
	}
	if templateArgs == "" {
		return strings.Join(additionalArgs, " ")
	}
	return templateArgs + " " + strings.Join(additionalArgs, " ")
}

// appendConnectionFlags append all the helm command-line flags related to K8s API including the kubecontext
func (st *HelmState) appendConnectionFlags(flags []string, release *ReleaseSpec) []string {
	kubeFlagAdds := st.kubeConnectionFlags(release)
	flags = append(flags, kubeFlagAdds...)
	return flags
}

// appendExtraDiffFlags appends extra diff flags to the given flags slice based on the provided options.
// If opt is not nil and opt.DiffArgs is not empty, it collects the arguments from opt.DiffArgs and appends them to flags.
// If st.HelmDefaults.DiffArgs is not nil, it collects the arguments from each of its entries and appends them to flags.
// The updated flags slice is returned.
func (st *HelmState) appendExtraDiffFlags(flags []string, opt *DiffOpts) []string {
	switch {
	case opt != nil && opt.DiffArgs != "":
		flags = append(flags, argparser.CollectArgs(opt.DiffArgs)...)
	case st.HelmDefaults.DiffArgs != nil:
		flags = append(flags, argparser.CollectArgsList(st.HelmDefaults.DiffArgs)...)
	}
	// Append user-provided template args (e.g. --dry-run=server from --template-args
	// or helmDefaults.templateArgs) so that helm lookup() also resolves during the
	// helm-diff rendering phase of `helmfile apply`/`diff`. Issue #1833.
	var cliTemplateArgs string
	if opt != nil {
		cliTemplateArgs = opt.TemplateArgs
	}
	return append(flags, argparser.CollectArgsList(st.effectiveTemplateArgs(cliTemplateArgs))...)
}

// appendExtraSyncFlags appends extra diff flags to the given flags slice based on the provided options.
// If opt is not nil and opt.SyncArgs is not empty, it collects the arguments from opt.SyncArgs and appends them to flags.
// If st.HelmDefaults.SyncArgs is not nil, it collects the arguments from each of its entries and appends them to flags.
// The updated flags slice is returned.
func (st *HelmState) appendExtraSyncFlags(flags []string, opt *SyncOpts) []string {
	switch {
	case opt != nil && opt.SyncArgs != "":
		flags = append(flags, argparser.CollectArgs(opt.SyncArgs)...)
	case st.HelmDefaults.SyncArgs != nil:
		flags = append(flags, argparser.CollectArgsList(st.HelmDefaults.SyncArgs)...)
	}
	return flags
}

// appendVerifyFlags append the --verify flags related to verify
func (st *HelmState) appendVerifyFlags(flags []string, release *ReleaseSpec) []string {
	repo, _ := st.GetRepositoryAndNameFromChartName(release.Chart)
	switch {
	case release.Verify != nil:
		// If the release has a verify flag, use it
		v := *release.Verify
		if v {
			flags = append(flags, "--verify")
		}
		return flags
	case repo != nil && repo.Verify:
		flags = append(flags, "--verify")
	case st.HelmDefaults.Verify:
		flags = append(flags, "--verify")
	}
	return flags
}

// appendKeyringFlags append all the helm command-line flags related to keyring
func (st *HelmState) appendKeyringFlags(flags []string, release *ReleaseSpec) []string {
	repo, _ := st.GetRepositoryAndNameFromChartName(release.Chart)
	switch {
	case release.Keyring != "":
		flags = append(flags, "--keyring", release.Keyring)
	case repo != nil && repo.Keyring != "":
		flags = append(flags, "--keyring", repo.Keyring)
	case st.HelmDefaults.Keyring != "":
		flags = append(flags, "--keyring", st.HelmDefaults.Keyring)
	}

	return flags
}

// appendEnableDNSFlags append the helm command-line flag for DNS resolution
func (st *HelmState) appendEnableDNSFlags(flags []string, release *ReleaseSpec) []string {
	if release.EnableDNS != nil && *release.EnableDNS || release.EnableDNS == nil && st.HelmDefaults.EnableDNS {
		flags = append(flags, "--enable-dns")
	}
	return flags
}

// getKubeContext returns the effective kube-context for a release.
// It follows the priority: --kube-context (or the top-level kubeContext) > release.KubeContext >
// environment.KubeContext > helmDefaults.KubeContext. The override comes first, as in ApplyOverrides.
// Issue #2309: This is the single source of truth for kube-context resolution
func (st *HelmState) getKubeContext(release *ReleaseSpec) string {
	if st.OverrideKubeContext != "" {
		return st.OverrideKubeContext
	}
	if release.KubeContext != "" {
		return release.KubeContext
	}
	// st.Env.KubeContext is the resolved environment kubeContext: the environment's own, or the one
	// inherited from a parent helmfile (inherits: [environments]), which st.Environments does not hold.
	if st.Env.KubeContext != "" {
		return st.Env.KubeContext
	}
	// Fallback for a state built without loadEnvValues (e.g. unit tests), where only the declaration is set.
	if st.Environments[st.Env.Name].KubeContext != "" {
		return st.Environments[st.Env.Name].KubeContext
	}
	if st.HelmDefaults.KubeContext != "" {
		return st.HelmDefaults.KubeContext
	}
	return ""
}

// DefaultKubeContext returns the kube-context used by releases that do not set their own
// kubeContext: --kube-context (or the top-level kubeContext), then the environment's kubeContext,
// then helmDefaults.kubeContext. It returns an empty string when none is set.
func (st *HelmState) DefaultKubeContext() string {
	return st.getKubeContext(&ReleaseSpec{})
}

func (st *HelmState) kubeConnectionFlags(release *ReleaseSpec) []string {
	flags := []string{}
	if kubeContext := st.getKubeContext(release); kubeContext != "" {
		flags = append(flags, "--kube-context", kubeContext)
	}
	return flags
}

func (st *HelmState) appendChartDownloadFlags(flags []string, release *ReleaseSpec) []string {
	repo, _ := st.GetRepositoryAndNameFromChartName(release.Chart)
	if st.needsPlainHttp(release, repo) {
		flags = append(flags, "--plain-http")
		// --insecure-skip-tls-verify nullifies --plain-http in helm, omit it if PlainHttp is specified
		return flags
	}

	if st.needsInsecureSkipTLSVerify(release, repo) {
		flags = append(flags, "--insecure-skip-tls-verify")
	}

	return flags
}

// appendDescriptionFlags appends the helm command-line flag for release description
// Command line takes precedence over config file
func (st *HelmState) appendDescriptionFlags(flags []string, release *ReleaseSpec, opt *SyncOpts, helm helmexec.Interface) ([]string, error) {
	description := release.Description
	if opt != nil && opt.Description != "" {
		description = opt.Description
	}

	if description != "" {
		if !helm.IsVersionAtLeast("3.3.0") {
			// Determine error message based on source
			if opt != nil && opt.Description != "" {
				return nil, fmt.Errorf("--description flag requires Helm 3.3.0 or greater")
			}
			return nil, fmt.Errorf("releases[].description requires Helm 3.3.0 or greater")
		}
		flags = append(flags, "--description", description)
	}

	return flags, nil
}

func (st *HelmState) needsPlainHttp(release *ReleaseSpec, repo *RepositorySpec) bool {
	var repoPlainHttp, relPlainHttp bool
	if repo != nil {
		repoPlainHttp = repo.PlainHttp
	}

	if release != nil {
		relPlainHttp = release.PlainHttp
	}

	return relPlainHttp || st.HelmDefaults.PlainHttp || repoPlainHttp
}

func (st *HelmState) needsInsecureSkipTLSVerify(release *ReleaseSpec, repo *RepositorySpec) bool {
	var repoSkipTLSVerify, relSkipTLSVerify bool
	if repo != nil {
		repoSkipTLSVerify = repo.SkipTLSVerify
	}

	if release != nil {
		relSkipTLSVerify = release.InsecureSkipTLSVerify
	}

	return relSkipTLSVerify || st.HelmDefaults.InsecureSkipTLSVerify || repoSkipTLSVerify
}

func (st *HelmState) timeoutFlags(release *ReleaseSpec, ops *SyncOpts) []string {
	var flags []string

	timeout := st.HelmDefaults.Timeout
	if release.Timeout != nil {
		timeout = *release.Timeout
	}
	if ops != nil && ops.Timeout > 0 {
		timeout = ops.Timeout
	}
	if timeout != 0 {
		duration := strconv.Itoa(timeout)
		duration += "s"
		flags = append(flags, "--timeout", duration)
	}

	return flags
}

func (st *HelmState) flagsForUpgrade(helm helmexec.Interface, release *ReleaseSpec, workerIndex int, opt *SyncOpts) ([]string, []string, error) {
	flags := st.chartVersionFlags(release)
	flags = st.appendEnableDNSFlags(flags, release)

	flags = st.appendWaitFlags(flags, helm, release, opt)
	flags = st.appendWaitForJobsFlags(flags, release, opt)

	// non-OCI chart should be verified here
	if !st.IsOCIChart(release.Chart) {
		flags = st.appendVerifyFlags(flags, release)
		flags = st.appendKeyringFlags(flags, release)
	}

	flags = append(flags, st.timeoutFlags(release, opt)...)

	forceEnabled := (release.Force != nil && *release.Force) || (release.Force == nil && st.HelmDefaults.Force)
	forceConflictsEnabled := (release.ForceConflicts != nil && *release.ForceConflicts) || (release.ForceConflicts == nil && st.HelmDefaults.ForceConflicts)

	if forceConflictsEnabled && !helm.IsHelm4() {
		return nil, nil, fmt.Errorf("forceConflicts requires Helm 4 or greater (set via releases[].forceConflicts or helmDefaults.forceConflicts)")
	}

	if forceEnabled && forceConflictsEnabled {
		return nil, nil, fmt.Errorf("force and forceConflicts are mutually exclusive (check both releases[].force/forceConflicts and helmDefaults.force/forceConflicts)")
	}

	if forceEnabled {
		if helm.IsHelm4() {
			flags = append(flags, "--force-replace")
		} else {
			flags = append(flags, "--force")
		}
	}

	if forceConflictsEnabled {
		flags = append(flags, "--force-conflicts")
	}

	recreatePodsEnabled := (release.RecreatePods != nil && *release.RecreatePods) || (release.RecreatePods == nil && st.HelmDefaults.RecreatePods)

	// Helm 4 removed --recreate-pods (helm/helm#31023) and fails with "unknown flag".
	// It has no replacement flag; Helm recommends a checksum annotation on the pod template.
	switch {
	case recreatePodsEnabled && helm.IsHelm4():
		st.logger.Warnf("recreatePods is not supported by Helm 4, ignoring it for release %s", release.Name)
	case recreatePodsEnabled:
		flags = append(flags, "--recreate-pods")
	}

	atomicEnabled := (release.Atomic != nil && *release.Atomic) || (release.Atomic == nil && st.HelmDefaults.Atomic)
	rollbackOnFailureEnabled := (release.RollbackOnFailure != nil && *release.RollbackOnFailure) || (release.RollbackOnFailure == nil && st.HelmDefaults.RollbackOnFailure)

	if atomicEnabled && rollbackOnFailureEnabled {
		return nil, nil, fmt.Errorf("atomic and rollbackOnFailure are mutually exclusive (check both releases[].atomic/rollbackOnFailure and helmDefaults.atomic/rollbackOnFailure)")
	}

	// rollbackOnFailure maps to the Helm 4 --rollback-on-failure flag and is unsupported on older Helm.
	if rollbackOnFailureEnabled && !helm.IsHelm4() {
		return nil, nil, fmt.Errorf("rollbackOnFailure requires Helm 4 or greater (set via releases[].rollbackOnFailure or helmDefaults.rollbackOnFailure)")
	}

	// Helm 4 renamed --atomic to --rollback-on-failure; the former is deprecated (prints a warning)
	// and slated for removal in Helm 5. Emit the new flag on Helm 4+ for both `atomic: true` and
	// `rollbackOnFailure: true` so users migrate off it automatically; on older Helm, `atomic: true`
	// still emits --atomic. See issue #2712.
	if atomicEnabled && !helm.IsHelm4() {
		flags = append(flags, "--atomic")
	} else if atomicEnabled || rollbackOnFailureEnabled {
		flags = append(flags, "--rollback-on-failure")
	}

	if release.CleanupOnFail != nil && *release.CleanupOnFail || release.CleanupOnFail == nil && st.HelmDefaults.CleanupOnFail {
		flags = append(flags, "--cleanup-on-fail")
	}

	if release.CreateNamespace != nil && *release.CreateNamespace ||
		release.CreateNamespace == nil && (st.HelmDefaults.CreateNamespace == nil || *st.HelmDefaults.CreateNamespace) {
		if helm.IsVersionAtLeast("3.2.0") {
			flags = append(flags, "--create-namespace")
		} else if release.CreateNamespace != nil || st.HelmDefaults.CreateNamespace != nil {
			// createNamespace was set explicitly, but not running supported version of helm - error
			return nil, nil, fmt.Errorf("releases[].createNamespace requires Helm 3.2.0 or greater")
		}
	}

	if release.DisableOpenAPIValidation != nil && *release.DisableOpenAPIValidation ||
		release.DisableOpenAPIValidation == nil && st.HelmDefaults.DisableOpenAPIValidation != nil && *st.HelmDefaults.DisableOpenAPIValidation {
		flags = append(flags, "--disable-openapi-validation")
	}

	postRenderer := ""
	syncReleaseLabels := false
	takeOwnership := false
	serverSide := ""
	if opt != nil {
		postRenderer = opt.PostRenderer
		syncReleaseLabels = opt.SyncReleaseLabels
		takeOwnership = opt.TakeOwnership
		serverSide = opt.ServerSide
	}

	flags = st.appendConnectionFlags(flags, release)
	flags = st.appendChartDownloadFlags(flags, release)

	flags = st.appendHelmXFlags(flags, release)

	flags = st.appendLabelsFlags(flags, helm, release, syncReleaseLabels)

	flags = st.appendPostRenderFlags(flags, release, postRenderer, helm)

	flags, err := st.appendDescriptionFlags(flags, release, opt, helm)
	if err != nil {
		return nil, nil, err
	}

	var postRendererArgs []string
	if opt != nil {
		postRendererArgs = opt.PostRendererArgs
	}
	flags, err = st.appendPostRenderArgsFlags(flags, release, postRendererArgs)
	if err != nil {
		return nil, nil, err
	}

	skipSchemaValidation := false
	if opt != nil {
		skipSchemaValidation = opt.SkipSchemaValidation
	}

	flags = st.appendSkipSchemaValidationFlags(flags, release, skipSchemaValidation)

	// append hide-notes flag
	flags = st.appendHideNotesFlags(flags, helm, opt)

	// append take-ownership flag
	flags = st.appendTakeOwnershipFlagsForUpgrade(flags, helm, release, takeOwnership)

	// append server-side flag
	var ssErr error
	flags, ssErr = st.appendServerSideFlagsForUpgrade(flags, helm, release, serverSide)
	if ssErr != nil {
		return nil, nil, ssErr
	}

	flags = st.appendExtraSyncFlags(flags, opt)

	common, clean, err := st.namespaceAndValuesFlags(helm, release, workerIndex, false)
	if err != nil {
		return nil, clean, err
	}
	return append(flags, common...), clean, nil
}

func (st *HelmState) flagsForTemplate(helm helmexec.Interface, release *ReleaseSpec, workerIndex int, opt *TemplateOpts) ([]string, []string, error) {
	flags := st.chartVersionFlags(release)
	flags = st.appendHelmXFlags(flags, release)
	flags = st.appendEnableDNSFlags(flags, release)

	var postRendererArgs []string
	var showOnly []string
	postRenderer := ""
	kubeVersion := ""
	skipSchemaValidation := false
	if opt != nil {
		postRenderer = opt.PostRenderer
		postRendererArgs = opt.PostRendererArgs
		kubeVersion = opt.KubeVersion
		showOnly = opt.ShowOnly
		skipSchemaValidation = opt.SkipSchemaValidation
	}
	flags = st.appendPostRenderFlags(flags, release, postRenderer, helm)
	flags, err := st.appendPostRenderArgsFlags(flags, release, postRendererArgs)
	if err != nil {
		return nil, nil, err
	}
	flags = st.appendApiVersionsFlags(flags, release, kubeVersion)
	flags = st.appendChartDownloadFlags(flags, release)
	flags = st.appendShowOnlyFlags(flags, showOnly)
	flags = st.appendSkipSchemaValidationFlags(flags, release, skipSchemaValidation)
	// Issue #2309: Add kube-context flags for helm template when using jsonPatches with --dry-run=server
	flags = st.appendConnectionFlags(flags, release)
	// Append user-provided template args (e.g. --dry-run=server from --template-args
	// or helmDefaults.templateArgs)
	if opt != nil {
		flags = append(flags, argparser.CollectArgsList(st.effectiveTemplateArgs(opt.TemplateArgs))...)
	}

	common, files, err := st.namespaceAndValuesFlags(helm, release, workerIndex, false)
	if err != nil {
		return nil, files, err
	}
	return append(flags, common...), files, nil
}

func (st *HelmState) flagsForDiff(helm helmexec.Interface, release *ReleaseSpec, disableValidation bool, workerIndex int, opt *DiffOpts) ([]string, []string, error) {
	// Use version-specific cli based on detected Helm version
	var pluginsDir string
	if helm.IsHelm3() {
		pluginsDir = cliv3.New().PluginsDirectory
	} else {
		pluginsDir = cliv4.New().PluginsDirectory
	}
	flags := st.chartVersionFlags(release)
	flags = st.appendEnableDNSFlags(flags, release)

	disableOpenAPIValidation := false
	if release.DisableOpenAPIValidation != nil {
		disableOpenAPIValidation = *release.DisableOpenAPIValidation
	} else if st.HelmDefaults.DisableOpenAPIValidation != nil {
		disableOpenAPIValidation = *st.HelmDefaults.DisableOpenAPIValidation
	}

	if disableOpenAPIValidation {
		flags = append(flags, "--disable-openapi-validation")
	}

	if release.DisableValidation != nil {
		disableValidation = *release.DisableValidation
	} else if st.HelmDefaults.DisableValidation != nil {
		disableValidation = *st.HelmDefaults.DisableValidation
	}

	if disableValidation {
		flags = append(flags, "--disable-validation")
	}

	// Determine which kubeVersion to pass to helm diff based on configuration.
	// By default (disableAutoDetectedKubeVersionForDiff=false), pass auto-detected kubeVersion
	// to helm-diff. This fixes issue #2275 where charts requiring newer Kubernetes versions
	// would fail because helm-diff defaults to v1.20.0.
	//
	// If disableAutoDetectedKubeVersionForDiff=true, only pass explicit kubeVersion from
	// helmfile.yaml. This prevents helm-diff from normalizing server-side defaults which
	// could hide real changes (e.g., ipFamilyPolicy, ipFamilies). Use this when server-side
	// normalization causes issues with diff output.
	disableAutoDetected := false
	if release.DisableAutoDetectedKubeVersionForDiff != nil {
		disableAutoDetected = *release.DisableAutoDetectedKubeVersionForDiff
	} else if st.HelmDefaults.DisableAutoDetectedKubeVersionForDiff != nil {
		disableAutoDetected = *st.HelmDefaults.DisableAutoDetectedKubeVersionForDiff
	}

	kubeVersionForDiff := ""
	if disableAutoDetected {
		// Only pass explicit kubeVersion from helmfile.yaml
		if release.KubeVersion != "" {
			kubeVersionForDiff = release.KubeVersion
		} else if st.KubeVersion != "" {
			kubeVersionForDiff = st.KubeVersion
		}
	} else {
		// Pass auto-detected version (default behavior) unless the release sets its own kubeVersion
		kubeVersionForDiff = ""
		if release.KubeVersion == "" && opt != nil && opt.DetectedKubeVersion != "" {
			kubeVersionForDiff = opt.DetectedKubeVersion
		}
	}
	flags = st.appendApiVersionsFlags(flags, release, kubeVersionForDiff)
	flags = st.appendConnectionFlags(flags, release)
	flags = st.appendChartDownloadFlags(flags, release)

	// `helm diff` does not support the `--plain-http` flag, this needs to be removed
	repo, _ := st.GetRepositoryAndNameFromChartName(release.Chart)
	if st.needsPlainHttp(release, repo) {
		var cleanFlags []string
		for _, flag := range flags {
			if flag != "--plain-http" {
				cleanFlags = append(cleanFlags, flag)
			}
		}
		flags = cleanFlags
	}

	for _, flag := range flags {
		if flag == "--insecure-skip-tls-verify" {
			diffVersion, err := helmexec.GetPluginVersion("diff", pluginsDir)
			if err != nil {
				return nil, nil, err
			}
			dv, _ := semver.NewVersion("v3.8.1")

			if diffVersion.LessThan(dv) {
				return nil, nil, fmt.Errorf("insecureSkipTLSVerify is not supported by helm-diff plugin version %s, please use at least v3.8.1", diffVersion)
			}

			break
		}
	}

	flags = st.appendHelmXFlags(flags, release)

	postRenderer := ""
	if opt != nil {
		postRenderer = opt.PostRenderer
	}
	flags = st.appendPostRenderFlags(flags, release, postRenderer, helm)

	postRendererArgs := []string{}
	if opt != nil {
		postRendererArgs = opt.PostRendererArgs
	}
	var err error
	flags, err = st.appendPostRenderArgsFlags(flags, release, postRendererArgs)
	if err != nil {
		return nil, nil, err
	}

	skipSchemaValidation := false
	if opt != nil {
		skipSchemaValidation = opt.SkipSchemaValidation
	}
	flags = st.appendSkipSchemaValidationFlags(flags, release, skipSchemaValidation)

	suppressOutputLineRegex := []string{}
	if opt != nil {
		suppressOutputLineRegex = opt.SuppressOutputLineRegex
	}
	if len(suppressOutputLineRegex) > 0 || len(st.HelmDefaults.SuppressOutputLineRegex) > 0 || len(release.SuppressOutputLineRegex) > 0 {
		diffVersion, err := helmexec.GetPluginVersion("diff", pluginsDir)
		if err != nil {
			return nil, nil, err
		}
		dv, _ := semver.NewVersion("v3.9.0")

		if diffVersion.LessThan(dv) {
			return nil, nil, fmt.Errorf("suppressOutputLineRegex is not supported by helm-diff plugin version %s, please use at least v3.9.0", diffVersion)
		}
		flags = st.appendSuppressOutputLineRegexFlags(flags, release, suppressOutputLineRegex)
	}

	takeOwnership := false
	serverSide := ""
	if opt != nil {
		takeOwnership = opt.TakeOwnership
		serverSide = opt.ServerSide
	}

	flags, err = st.appendTakeOwnershipFlagsForDiff(flags, release, takeOwnership, pluginsDir)
	if err != nil {
		return nil, nil, err
	}

	// append server-side flag
	flags, err = st.appendServerSideFlagsForDiff(flags, helm, release, serverSide, pluginsDir)
	if err != nil {
		return nil, nil, err
	}

	common, files, err := st.namespaceAndValuesFlags(helm, release, workerIndex, opt != nil && opt.ExcludeSecrets)
	if err != nil {
		return nil, files, err
	}

	return append(flags, common...), files, nil
}

func (st *HelmState) appendTakeOwnershipFlagsForDiff(flags []string, release *ReleaseSpec, takeOwnership bool, pluginsDir string) ([]string, error) {
	isAppendTakeOwnership := false

	switch {
	case release.TakeOwnership != nil && *release.TakeOwnership:
		isAppendTakeOwnership = true
	case takeOwnership:
		isAppendTakeOwnership = true
	case release.TakeOwnership == nil && st.HelmDefaults.TakeOwnership != nil && *st.HelmDefaults.TakeOwnership:
		isAppendTakeOwnership = true
	}
	if isAppendTakeOwnership {
		diffVersion, err := helmexec.GetPluginVersion("diff", pluginsDir)
		if err != nil {
			return flags, err
		}
		dv, _ := semver.NewVersion("v3.11.0")

		if diffVersion.LessThan(dv) {
			return flags, fmt.Errorf("take-ownership is not supported by helm-diff plugin version %s, please use at least v3.11.0", diffVersion)
		}
		flags = append(flags, "--take-ownership")
	}
	return flags, nil
}

// appendServerSideFlagsForDiff appends the helm 4 --server-side flag for helm-diff.
// It requires helm-diff plugin version v3.15.10 or later.
func (st *HelmState) appendServerSideFlagsForDiff(flags []string, helm helmexec.Interface, release *ReleaseSpec, serverSide string, pluginsDir string) ([]string, error) {
	if helm.IsHelm4() {
		value := st.resolveServerSideValue(release, serverSide)
		if value != "" {
			diffVersion, err := helmexec.GetPluginVersion("diff", pluginsDir)
			if err != nil {
				return flags, err
			}
			minVersion, _ := semver.NewVersion("v3.15.10")

			if diffVersion.LessThan(minVersion) {
				return flags, fmt.Errorf("server-side is not supported by helm-diff plugin version %s, please use at least v3.15.10", diffVersion)
			}
		}
	}

	return st.appendServerSideFlagsForUpgrade(flags, helm, release, serverSide)
}

func (st *HelmState) chartVersionFlags(release *ReleaseSpec) []string {
	var flags []string
	version := release.Version
	// Strip OCI digest from version (digest is handled in chart URL, not --version flag)
	if idx := strings.Index(version, "@"); idx >= 0 {
		version = version[:idx]
	}
	if version != "" {
		flags = append(flags, "--version", version)
	}

	if st.isDevelopment(release) {
		flags = append(flags, "--devel")
	}

	return flags
}

// chartOCIFlags returns the registry transport flags for an OCI release's
// repository: --plain-http, the TLS options, and --registry-config. It
// deliberately omits --verify and --keyring. Both callers, getOCIChart and the
// OCI constraint resolver, append them through appendVerifyFlags and
// appendKeyringFlags so the release's own verify/keyring take precedence over
// the repository's, as flagsForUpgrade does for non-OCI charts.
func (st *HelmState) chartOCIFlags(r *ReleaseSpec) []string {
	flags := []string{}
	repo, _ := st.GetRepositoryAndNameFromChartName(r.Chart)
	if repo != nil {
		if repo.PlainHttp {
			flags = append(flags, "--plain-http")
		} else {
			// TLS options will nullify --plain-http in helm if passed, omit it them PlainHttp is specified
			if repo.SkipTLSVerify {
				flags = append(flags, "--insecure-skip-tls-verify")
			}
			if repo.CaFile != "" {
				flags = append(flags, "--ca-file", repo.CaFile)
			}
			if repo.CertFile != "" && repo.KeyFile != "" {
				flags = append(flags, "--cert-file", repo.CertFile, "--key-file", repo.KeyFile)
			}
		}
		if repo.RegistryConfig != "" {
			flags = append(flags, "--registry-config", repo.RegistryConfig)
		}
	}

	return flags
}

func (st *HelmState) appendValuesControlModeFlag(flags []string, reuseValues bool, resetValues bool, release *ReleaseSpec) []string {
	if !resetValues && ((release.ReuseValues != nil && *release.ReuseValues || release.ReuseValues == nil && st.HelmDefaults.ReuseValues) || reuseValues) {
		flags = append(flags, "--reuse-values")
	} else {
		flags = append(flags, "--reset-values")
	}

	return flags
}

func (st *HelmState) getApiVersions(r *ReleaseSpec) []string {
	if len(r.ApiVersions) != 0 {
		return r.ApiVersions
	}
	return st.ApiVersions
}

func (st *HelmState) getKubeVersion(r *ReleaseSpec, kubeVersion string) string {
	switch {
	case kubeVersion != "":
		return kubeVersion
	case r.KubeVersion != "":
		return r.KubeVersion
	case st.KubeVersion != "":
		return st.KubeVersion
	}
	return ""
}

func (st *HelmState) appendApiVersionsFlags(flags []string, r *ReleaseSpec, kubeVersion string) []string {
	for _, a := range st.getApiVersions(r) {
		flags = append(flags, "--api-versions", a)
	}

	if version := st.getKubeVersion(r, kubeVersion); version != "" {
		flags = append(flags, "--kube-version", version)
	}

	return flags
}

func (st *HelmState) isDevelopment(release *ReleaseSpec) bool {
	result := st.HelmDefaults.Devel
	if release.Devel != nil {
		result = *release.Devel
	}

	return result
}

func (st *HelmState) flagsForLint(helm helmexec.Interface, release *ReleaseSpec, workerIndex int) ([]string, []string, error) {
	flags, files, err := st.namespaceAndValuesFlags(helm, release, workerIndex, false)
	if err != nil {
		return nil, files, err
	}

	flags = st.appendHelmXFlags(flags, release)
	flags = st.appendSkipSchemaValidationFlags(flags, release, false)

	return flags, files, nil
}

func (st *HelmState) newReleaseTemplateData(release *ReleaseSpec) releaseTemplateData {
	vals := st.Values()
	templateData := st.createReleaseTemplateData(release, vals)

	return templateData
}

func (st *HelmState) mergedReleaseTemplateData(release *ReleaseSpec) (releaseTemplateData, error) {
	releaseValues, err := st.resolveReleaseValues(release)
	if err != nil {
		return releaseTemplateData{}, err
	}
	mergedVals := maputil.MergeMaps(st.Values(), releaseValues)
	return st.createReleaseTemplateData(release, mergedVals), nil
}

// valsEvaluator returns the vals evaluator to use when rendering values.
// When excludeSecrets is true, `secretref+...` entries are left unresolved so
// that secret values never reach temporary values files or diff command lines
// while diffing without --show-secrets. It falls back to the regular evaluator
// when no ExcludeSecret runtime is wired (e.g. in tests that don't exercise
// secret exclusion). See https://github.com/helmfile/helmfile/issues/2738
func (st *HelmState) valsEvaluator(excludeSecrets bool) vals.Evaluator {
	if excludeSecrets && st.valsExcludeSecretRuntime != nil {
		return st.valsExcludeSecretRuntime
	}
	return st.valsRuntime
}

// prepareReleaseValuesEntries normalizes release.Values path entries (applying ValuesPathPrefix)
// and evaluates any vals ref+ secrets, returning the fully-rendered values slice ready for processing.
// When excludeSecrets is true, `secretref+...` entries are left unresolved so
// that secret values don't leak into temporary values files.
// See https://github.com/helmfile/helmfile/issues/2738
func (st *HelmState) prepareReleaseValuesEntries(release *ReleaseSpec, excludeSecrets bool) ([]any, error) {
	values := []any{}
	for _, v := range release.Values {
		switch typedValue := v.(type) {
		case string:
			path := st.storage().normalizePath(release.ValuesPathPrefix + typedValue)
			values = append(values, path)
		default:
			values = append(values, typedValue)
		}
	}

	valuesMapSecretsRendered, err := st.valsEvaluator(excludeSecrets).Eval(map[string]any{"values": values})
	if err != nil {
		return nil, err
	}

	valuesSecretsRendered, ok := valuesMapSecretsRendered["values"].([]any)
	if !ok {
		return nil, fmt.Errorf("failed to render values in %s for release %s: type %T isn't supported", st.FilePath, release.Name, valuesMapSecretsRendered["values"])
	}

	return valuesSecretsRendered, nil
}

func (st *HelmState) resolveReleaseValues(release *ReleaseSpec) (map[string]any, error) {
	merged := map[string]any{}

	valuesSecretsRendered, err := st.prepareReleaseValuesEntries(release, false)
	if err != nil {
		return nil, err
	}

	for _, v := range valuesSecretsRendered {
		switch typedValue := v.(type) {
		case string:
			paths, skip, err := st.storage().resolveFile(st.getReleaseMissingFileHandler(release), "values", typedValue, st.getReleaseMissingFileHandlerConfig(release).resolveFileOptions()...)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
			if len(paths) > 1 {
				return nil, fmt.Errorf("glob patterns in release values are not supported for template data resolution: value=%q, resolvedPaths=%v", typedValue, paths)
			}
			path := paths[0]

			yamlBytes, err := st.RenderReleaseValuesFileToBytes(release, path)
			if err != nil {
				return nil, fmt.Errorf("failed to render values file \"%s\": %w", typedValue, err)
			}

			var rawVals map[string]any
			if err := yaml.Unmarshal(yamlBytes, &rawVals); err != nil {
				return nil, fmt.Errorf("failed to parse values file \"%s\": %w", typedValue, err)
			}

			// Normalize nested keys: yaml v2 may produce map[any]any for nested maps.
			// CastKeysToStrings recurses through both map[any]any and map[string]any so it is
			// safe to call even when yaml v3 is in use and keys are already strings.
			normalizedVals, err := maputil.CastKeysToStrings(rawVals)
			if err != nil {
				return nil, fmt.Errorf("failed to normalize keys in values file \"%s\": %w", typedValue, err)
			}

			merged = maputil.MergeMaps(merged, normalizedVals)
		case map[any]any:
			strMap, err := maputil.CastKeysToStrings(typedValue)
			if err != nil {
				return nil, err
			}
			merged = maputil.MergeMaps(merged, strMap)
		case map[string]any:
			merged = maputil.MergeMaps(merged, typedValue)
		default:
			return nil, fmt.Errorf("unexpected type of value in release values: value=%v, type=%T", typedValue, typedValue)
		}
	}

	return merged, nil
}

func (st *HelmState) renderValuesFileToBytesWithData(path string, templateData releaseTemplateData, excludeSecrets bool) ([]byte, error) {
	r := tmpl.NewFileRenderer(st.fs, filepath.Dir(path), templateData)
	rawBytes, err := r.RenderToBytes(path)
	if err != nil {
		return nil, err
	}

	// If 'ref+.*' exists in file, run vals against the file
	match, err := regexp.Match("ref\\+.*", rawBytes)
	if err != nil {
		return nil, err
	}

	if match {
		var rawYaml map[string]any

		if err := yaml.Unmarshal(rawBytes, &rawYaml); err != nil {
			return nil, err
		}

		parsedYaml, err := st.valsEvaluator(excludeSecrets).Eval(rawYaml)
		if err != nil {
			return nil, err
		}

		return yaml.Marshal(parsedYaml)
	}

	return rawBytes, nil
}

func (st *HelmState) generateTemporaryReleaseValuesFilesWithData(release *ReleaseSpec, values []any, getTemplateData func() (releaseTemplateData, error)) ([]string, error) {
	return st.generateTemporaryReleaseValuesFilesCore(release, values, func(path string) ([]byte, error) {
		templateData, err := getTemplateData()
		if err != nil {
			return nil, err
		}
		return st.renderValuesFileToBytesWithData(path, templateData, false)
	})
}

func (st *HelmState) newReleaseTemplateFuncMap(dir string) template.FuncMap {
	r := tmpl.NewFileRenderer(st.fs, dir, nil)

	return r.Context.CreateFuncMap()
}

func (st *HelmState) RenderReleaseValuesFileToBytes(release *ReleaseSpec, path string) ([]byte, error) {
	templateData := st.newReleaseTemplateData(release)
	return st.renderValuesFileToBytesWithData(path, templateData, false)
}

func (st *HelmState) storage() *Storage {
	return &Storage{
		FilePath: st.FilePath,
		basePath: st.basePath,
		logger:   st.logger,
		fs:       st.fs,
	}
}

func (st *HelmState) ExpandedHelmfiles() ([]SubHelmfileSpec, error) {
	helmfiles := []SubHelmfileSpec{}
	for _, hf := range st.Helmfiles {
		if remote.IsRemote(hf.Path) {
			helmfiles = append(helmfiles, hf)
			continue
		}

		matches, err := st.storage().ExpandPaths(hf.Path)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			err := fmt.Errorf("no matches for path: %s", hf.Path)
			if *st.getMissingFileHandler() == "Error" {
				return nil, err
			}
			st.logger.Warnf("no matches for path: %s", hf.Path)
			continue
		}
		for _, match := range matches {
			newHelmfile := hf
			newHelmfile.Path = match
			helmfiles = append(helmfiles, newHelmfile)
		}
	}

	return helmfiles, nil
}

func (st *HelmState) removeFiles(files []string) {
	dirsToClean := map[string]int{}
	for _, f := range files {
		dirsToClean[filepath.Dir(f)] = 1
		if err := st.fs.DeleteFile(f); err != nil {
			st.logger.Warnf("Removing %s: %v", f, err)
		} else {
			st.logger.Debugf("Removed %s", f)
		}
	}
	for d := range dirsToClean {
		// check if the directory is empty
		des, err := st.fs.ReadDir(d)
		if err != nil {
			st.logger.Warnf("Reading dir %s: %v", d, err)
			continue
		}

		if len(des) > 0 {
			st.logger.Debugf("Not removing %s because it's not empty", d)
			continue
		}

		if err := st.fs.DeleteFile(d); err != nil {
			st.logger.Warnf("Removing %s: %v", d, err)
		} else {
			st.logger.Debugf("Removed %s", d)
		}
	}
}

// addChartifyTempDir records a chartify output directory for deferred cleanup.
// The directory is removed by CleanupChartifyTempDirs after all helm operations
// have completed, since the chartified chart may still be in use. See issue #1799.
func (st *HelmState) addChartifyTempDir(dir string) {
	if st.chartifyTempDirs == nil {
		st.chartifyTempDirs = &chartifyTempDirTracker{}
	}
	st.chartifyTempDirs.mu.Lock()
	defer st.chartifyTempDirs.mu.Unlock()
	st.chartifyTempDirs.dirs = append(st.chartifyTempDirs.dirs, dir)
}

// CleanupChartifyTempDirs removes all chartify output directories tracked via
// addChartifyTempDir. It should be called after all helm operations complete.
// See issue #1799.
func (st *HelmState) CleanupChartifyTempDirs() {
	if st.chartifyTempDirs == nil {
		return
	}

	st.chartifyTempDirs.mu.Lock()
	dirs := st.chartifyTempDirs.dirs
	st.chartifyTempDirs.dirs = nil
	st.chartifyTempDirs.mu.Unlock()

	seen := make(map[string]bool, len(dirs))
	parents := make([]string, 0, len(dirs))

	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true

		if err := st.fs.RemoveAll(dir); err != nil {
			st.logger.Warnf("Removing chartify temp dir %s: %v", dir, err)
		} else {
			st.logger.Debugf("Removed chartify temp dir %s", dir)
		}

		// Collect the parent temp directory (e.g. /tmp/chartify<random>) for
		// later removal. os.Remove only succeeds on empty directories, so we
		// attempt it after all child directories have been removed.
		parent := filepath.Dir(dir)
		if parent != "" && parent != "/" && !seen[parent] {
			seen[parent] = true
			parents = append(parents, parent)
		}
	}

	for _, parent := range parents {
		if err := os.Remove(parent); err != nil {
			st.logger.Debugf("Not removing parent temp dir %s: %v", parent, err)
		} else {
			st.logger.Debugf("Removed parent temp dir %s", parent)
		}
	}
}

func (c *MissingFileHandlerConfig) resolveFileOptions() []resolveFileOption {
	if c == nil {
		return []resolveFileOption{
			ignoreMissingGitBranch(false),
		}
	}
	return []resolveFileOption{
		ignoreMissingGitBranch(c.IgnoreMissingGitBranch),
	}
}

// getReleaseMissingFileHandlerConfig returns the first non-nil MissingFileHandlerConfig in the following order:
// - release.MissingFileHandlerConfig
// - st.MissingFileHandlerConfig
func (st *HelmState) getReleaseMissingFileHandlerConfig(release *ReleaseSpec) *MissingFileHandlerConfig {
	switch {
	case release.MissingFileHandlerConfig != nil:
		return release.MissingFileHandlerConfig
	case st.MissingFileHandlerConfig != nil:
		return st.MissingFileHandlerConfig
	default:
		return nil
	}
}

// getReleaseMissingFileHandler returns the first non-nil MissingFileHandler in the following order:
// - release.MissingFileHandler
// - st.MissingFileHandler
// - "Error"
func (st *HelmState) getReleaseMissingFileHandler(release *ReleaseSpec) *string {
	defaultMissingFileHandler := "Error"
	switch {
	case release.MissingFileHandler != nil:
		return release.MissingFileHandler
	case st.MissingFileHandler != nil:
		return st.MissingFileHandler
	default:
		return &defaultMissingFileHandler
	}
}

// getMissingFileHandler returns the first non-nil MissingFileHandler in the following order:
// - st.MissingFileHandler
// - "Error"
func (st *HelmState) getMissingFileHandler() *string {
	defaultMissingFileHandler := "Error"
	switch {
	case st.MissingFileHandler != nil:
		return st.MissingFileHandler
	default:
		return &defaultMissingFileHandler
	}
}

func (st *HelmState) generateTemporaryReleaseValuesFiles(release *ReleaseSpec, values []any) ([]string, error) {
	return st.generateTemporaryReleaseValuesFilesCore(release, values, func(path string) ([]byte, error) {
		return st.RenderReleaseValuesFileToBytes(release, path)
	})
}

// generateTemporaryReleaseValuesFilesCore is the shared implementation for generating temporary values files.
// renderStringValue is called for each string value entry after the file path has been resolved.
func (st *HelmState) generateTemporaryReleaseValuesFilesCore(release *ReleaseSpec, values []any, renderStringValue func(path string) ([]byte, error)) ([]string, error) {
	generatedFiles := []string{}

	for _, value := range values {
		switch typedValue := value.(type) {
		case string:
			paths, skip, err := st.storage().resolveFile(st.getReleaseMissingFileHandler(release), "values", typedValue, st.getReleaseMissingFileHandlerConfig(release).resolveFileOptions()...)
			if err != nil {
				return generatedFiles, err
			}
			if skip {
				continue
			}

			if len(paths) > 1 {
				return generatedFiles, fmt.Errorf("glob patterns in release values and secrets is not supported yet. please submit a feature request if necessary")
			}
			path := paths[0]

			yamlBytes, err := renderStringValue(path)
			if err != nil {
				return generatedFiles, fmt.Errorf("failed to render values files \"%s\": %v", typedValue, err)
			}

			if err := func() error {
				valfile, err := createTempValuesFile(release, yamlBytes)
				if err != nil {
					return err
				}
				defer func() {
					_ = valfile.Close()
				}()

				if _, err := valfile.Write(yamlBytes); err != nil {
					return fmt.Errorf("failed to write %s: %v", valfile.Name(), err)
				}

				st.logger.Debugf("Successfully generated the value file from %s to %s", path, valfile.Name())

				generatedFiles = append(generatedFiles, valfile.Name())

				return nil
			}(); err != nil {
				return generatedFiles, err
			}
		case map[any]any:
			strMap, err := maputil.CastKeysToStrings(typedValue)
			if err != nil {
				return generatedFiles, err
			}
			if err := func() error {
				valfile, err := createTempValuesFile(release, strMap)
				if err != nil {
					return err
				}
				defer func() {
					_ = valfile.Close()
				}()

				encoder := yaml.NewEncoder(valfile)
				defer func() {
					_ = encoder.Close()
				}()

				if err := encoder.Encode(strMap); err != nil {
					return err
				}

				generatedFiles = append(generatedFiles, valfile.Name())

				return nil
			}(); err != nil {
				return generatedFiles, err
			}
		case map[string]any:
			if err := func() error {
				valfile, err := createTempValuesFile(release, typedValue)
				if err != nil {
					return err
				}
				defer func() {
					_ = valfile.Close()
				}()

				encoder := yaml.NewEncoder(valfile)
				defer func() {
					_ = encoder.Close()
				}()

				if err := encoder.Encode(typedValue); err != nil {
					return err
				}

				generatedFiles = append(generatedFiles, valfile.Name())

				return nil
			}(); err != nil {
				return generatedFiles, err
			}
		default:
			return generatedFiles, fmt.Errorf("unexpected type of value: value=%v, type=%T", typedValue, typedValue)
		}
	}
	return generatedFiles, nil
}

func (st *HelmState) generateVanillaValuesFiles(release *ReleaseSpec, excludeSecrets bool) ([]string, error) {
	valuesSecretsRendered, err := st.prepareReleaseValuesEntries(release, excludeSecrets)
	if err != nil {
		return nil, err
	}

	// Same as generateTemporaryReleaseValuesFiles, but with the option to keep
	// `secretref+...` entries unresolved (see issue #2738) so that secret
	// values don't leak into temporary values files while diffing.
	generatedFiles, err := st.generateTemporaryReleaseValuesFilesCore(release, valuesSecretsRendered, func(path string) ([]byte, error) {
		templateData := st.newReleaseTemplateData(release)
		return st.renderValuesFileToBytesWithData(path, templateData, excludeSecrets)
	})
	if err != nil {
		return nil, err
	}

	return generatedFiles, nil
}

func (st *HelmState) generateSecretValuesFiles(helm helmexec.Interface, release *ReleaseSpec, workerIndex int) ([]string, error) {
	var generatedDecryptedFiles []any

	for _, v := range release.Secrets {
		var (
			paths []string
			skip  bool
			err   error
		)

		switch value := v.(type) {
		case string:
			paths, skip, err = st.storage().resolveFile(st.getReleaseMissingFileHandler(release), "secrets", release.ValuesPathPrefix+value, st.getReleaseMissingFileHandlerConfig(release).resolveFileOptions()...)
			if err != nil {
				return nil, err
			}
		default:
			bs, err := yaml.Marshal(value)
			if err != nil {
				return nil, err
			}

			path, err := os.CreateTemp(os.TempDir(), "helmfile-embdedded-secrets-*.yaml.enc")
			if err != nil {
				return nil, err
			}
			_ = path.Close()
			defer func() {
				_ = os.Remove(path.Name())
			}()

			if err := os.WriteFile(path.Name(), bs, 0644); err != nil {
				return nil, err
			}

			paths = []string{path.Name()}
		}

		if skip {
			continue
		}

		if len(paths) > 1 {
			return nil, fmt.Errorf("glob patterns in release secret file is not supported yet. please submit a feature request if necessary")
		}
		path := paths[0]

		valfile, err := helm.DecryptSecret(st.createHelmContext(release, workerIndex), path)
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = os.Remove(valfile)
		}()

		generatedDecryptedFiles = append(generatedDecryptedFiles, valfile)
	}

	generatedFiles, err := st.generateTemporaryReleaseValuesFiles(release, generatedDecryptedFiles)
	if err != nil {
		return nil, err
	}

	return generatedFiles, nil
}

func (st *HelmState) generateValuesFiles(helm helmexec.Interface, release *ReleaseSpec, workerIndex int, excludeSecrets bool) ([]string, error) {
	valuesFiles, err := st.generateVanillaValuesFiles(release, excludeSecrets)
	if err != nil {
		return nil, err
	}

	secretValuesFiles, err := st.generateSecretValuesFiles(helm, release, workerIndex)
	if err != nil {
		return nil, err
	}

	files := append(valuesFiles, secretValuesFiles...)

	return files, nil
}

func (st *HelmState) namespaceAndValuesFlags(helm helmexec.Interface, release *ReleaseSpec, workerIndex int, excludeSecrets bool) ([]string, []string, error) {
	flags := []string{}
	if release.Namespace != "" {
		flags = append(flags, "--namespace", release.Namespace)
	}

	var files []string

	generatedFiles, err := st.generateValuesFiles(helm, release, workerIndex, excludeSecrets)
	if err != nil {
		return nil, files, err
	}

	files = generatedFiles

	for _, f := range generatedFiles {
		flags = append(flags, "--values", f)
	}

	if len(release.SetValues) > 0 {
		setFlags, err := st.setFlags(release.SetValues, excludeSecrets)
		if err != nil {
			return nil, files, fmt.Errorf("Failed to render set value entry in %s for release %s: %v", st.FilePath, release.Name, err)
		}

		flags = append(flags, setFlags...)
	}

	if len(release.SetStringValues) > 0 {
		setStringFlags, err := st.setStringFlags(release.SetStringValues, excludeSecrets)
		if err != nil {
			return nil, files, fmt.Errorf("Failed to render set string value entry in %s for release %s: %v", st.FilePath, release.Name, err)
		}

		flags = append(flags, setStringFlags...)
	}

	/***********
	 * START 'env' section for backwards compatibility
	 ***********/
	// The 'env' section is not really necessary any longer, as 'set' would now provide the same functionality
	if len(release.EnvValues) > 0 {
		val := []string{}
		envValErrs := []string{}
		for _, set := range release.EnvValues {
			var envName string
			if set.Value != nil {
				envName = *set.Value
			}
			value, isSet := os.LookupEnv(envName)
			if isSet {
				val = append(val, fmt.Sprintf("%s=%s", escape(set.Name), escapeValue(value)))
			} else {
				errMsg := fmt.Sprintf("\t%s", envName)
				envValErrs = append(envValErrs, errMsg)
			}
		}
		if len(envValErrs) != 0 {
			joinedEnvVals := strings.Join(envValErrs, "\n")
			errMsg := fmt.Sprintf("Environment Variables not found. Please make sure they are set and try again:\n%s", joinedEnvVals)
			return nil, files, errors.New(errMsg)
		}
		flags = append(flags, "--set", strings.Join(val, ","))
	}
	/**************
	 * END 'env' section for backwards compatibility
	 **************/

	return flags, files, nil
}

// setFlags generates the --set flags for helm. When excludeSecrets is true,
// `secretref+...` entries are left unresolved (see issue #2738).
func (st *HelmState) setFlags(setValues []SetValue, excludeSecrets bool) ([]string, error) {
	var flags []string

	for _, set := range setValues {
		if set.Value != nil && *set.Value != "" {
			renderedValue, err := renderValsSecrets(st.valsEvaluator(excludeSecrets), *set.Value)
			if err != nil {
				return nil, err
			}
			flags = append(flags, "--set", fmt.Sprintf("%s=%s", escape(set.Name), escapeValue(renderedValue[0])))
		} else if set.File != "" {
			flags = append(flags, "--set-file", fmt.Sprintf("%s=%s", escape(set.Name), st.storage().normalizeSetFilePath(set.File, runtime.GOOS)))
		} else if len(set.Values) > 0 {
			renderedValues, err := renderValsSecretsAny(st.valsEvaluator(excludeSecrets), set.Values)
			if err != nil {
				return nil, err
			}
			items := make([]string, len(renderedValues))
			for i, raw := range renderedValues {
				items[i] = escapeValue(raw)
			}
			v := strings.Join(items, ",")
			flags = append(flags, "--set", fmt.Sprintf("%s={%s}", escape(set.Name), v))
		} else if set.Value != nil {
			flags = append(flags, "--set", escape(set.Name)+"=")
		}
	}

	return flags, nil
}

// setStringFlags is to generate the set-string flags for helm. When
// excludeSecrets is true, `secretref+...` entries are left unresolved (see
// issue #2738).
func (st *HelmState) setStringFlags(setValues []SetValue, excludeSecrets bool) ([]string, error) {
	var flags []string

	for _, set := range setValues {
		if set.Value != nil && *set.Value != "" {
			renderedValue, err := renderValsSecrets(st.valsEvaluator(excludeSecrets), *set.Value)
			if err != nil {
				return nil, err
			}
			flags = append(flags, "--set-string", fmt.Sprintf("%s=%s", escape(set.Name), escapeValue(renderedValue[0])))
		} else if len(set.Values) > 0 {
			renderedValues, err := renderValsSecretsAny(st.valsEvaluator(excludeSecrets), set.Values)
			if err != nil {
				return nil, err
			}
			items := make([]string, len(renderedValues))
			for i, raw := range renderedValues {
				items[i] = escapeValue(raw)
			}
			v := strings.Join(items, ",")
			flags = append(flags, "--set-string", fmt.Sprintf("%s={%s}", escape(set.Name), v))
		} else if set.Value != nil {
			flags = append(flags, "--set-string", escape(set.Name)+"=")
		}
	}

	return flags, nil
}

// renderValsSecrets helper function which renders 'ref+.*' secrets
func renderValsSecrets(e vals.Evaluator, input ...string) ([]string, error) {
	output := make([]string, len(input))
	if len(input) > 0 {
		mapRendered, err := e.Eval(map[string]any{"values": input})
		if err != nil {
			return nil, err
		}

		rendered, ok := mapRendered["values"].([]any)
		if !ok {
			return nil, fmt.Errorf("type %T isn't supported", mapRendered["values"])
		}

		for i := range rendered {
			output[i] = fmt.Sprintf("%v", rendered[i])
		}
	}
	return output, nil
}

// renderValsSecretsAny renders 'ref+.*' secrets in a slice of any-typed values.
// Map values are serialized to JSON; string values are rendered via vals.
func renderValsSecretsAny(e vals.Evaluator, input []any) ([]string, error) {
	output := make([]string, len(input))
	if len(input) == 0 {
		return output, nil
	}

	strInputs := make([]string, 0, len(input))
	strIndexMap := make([]int, 0, len(input))
	for i, v := range input {
		switch tv := v.(type) {
		case string:
			strInputs = append(strInputs, tv)
			strIndexMap = append(strIndexMap, i)
		default:
			jsonBytes, err := json.Marshal(tv)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal set value at index %d: %w", i, err)
			}
			output[i] = string(jsonBytes)
		}
	}

	if len(strInputs) > 0 {
		rendered, err := renderValsSecrets(e, strInputs...)
		if err != nil {
			return nil, err
		}
		for idx, renderedIdx := range strIndexMap {
			output[renderedIdx] = rendered[idx]
		}
	}

	return output, nil
}

func hideChartCredentials(chartCredentials string) (string, error) {
	u, err := url.Parse(chartCredentials)
	if err != nil {
		return "", err
	}
	if u.User != nil {
		u.User = url.UserPassword("---", "---")
	}
	modifiedURL := u.String()
	return modifiedURL, nil
}

// DisplayAffectedReleases logs the upgraded, deleted and in error releases.
// Each section header is centered within a line of '=' characters whose width
// matches the table below it. useColor controls whether the headers carry
// the bold+blue style used for visual section breaks.
func (ar *AffectedReleases) DisplayAffectedReleases(logger *zap.SugaredLogger, useColor bool) {
	if len(ar.Upgraded) > 0 {
		tbl, _ := prettytable.NewTable(prettytable.Column{Header: "NAME"},
			prettytable.Column{Header: "NAMESPACE", MinWidth: 6},
			prettytable.Column{Header: "CHART", MinWidth: 6},
			prettytable.Column{Header: "VERSION", MinWidth: 6},
			prettytable.Column{Header: "DURATION", AlignRight: true},
		)
		tbl.Separator = "   "
		for _, release := range ar.Upgraded {
			modifiedChart, modErr := hideChartCredentials(release.Chart)
			if modErr != nil {
				logger.Warn("Could not modify chart credentials, %v", modErr)
				continue
			}
			err := tbl.AddRow(release.Name, release.Namespace, modifiedChart, release.installedVersion, release.duration.Round(time.Second))
			if err != nil {
				logger.Warn("Could not add row, %v", err)
			}
		}
		tableStr := tbl.String()
		logger.Infof("\n%s", kubedog.HeaderDividerCenteredStyled("Updated Releases", kubedog.TableVisualWidth(tableStr), useColor))
		logger.Info(tableStr)
	}
	if len(ar.Reinstalled) > 0 {
		tbl, _ := prettytable.NewTable(prettytable.Column{Header: "NAME"},
			prettytable.Column{Header: "NAMESPACE", MinWidth: 6},
			prettytable.Column{Header: "CHART", MinWidth: 6},
			prettytable.Column{Header: "VERSION", MinWidth: 6},
			prettytable.Column{Header: "DURATION", AlignRight: true},
		)
		tbl.Separator = "   "
		for _, release := range ar.Reinstalled {
			modifiedChart, modErr := hideChartCredentials(release.Chart)
			if modErr != nil {
				logger.Warn("Could not modify chart credentials, %v", modErr)
				continue
			}
			err := tbl.AddRow(release.Name, release.Namespace, modifiedChart, release.installedVersion, release.duration.Round(time.Second))
			if err != nil {
				logger.Warn("Could not add row, %v", err)
			}
		}
		tableStr := tbl.String()
		logger.Infof("\n%s", kubedog.HeaderDividerCenteredStyled("Reinstalled Releases", kubedog.TableVisualWidth(tableStr), useColor))
		logger.Info(tableStr)
	}
	if len(ar.Deleted) > 0 {
		tbl, _ := prettytable.NewTable(prettytable.Column{Header: "NAME"},
			prettytable.Column{Header: "NAMESPACE", MinWidth: 6},
			prettytable.Column{Header: "DURATION", AlignRight: true},
		)
		tbl.Separator = "   "
		for _, release := range ar.Deleted {
			err := tbl.AddRow(release.Name, release.Namespace, release.duration.Round(time.Second))
			if err != nil {
				logger.Warn("Could not add row, %v", err)
			}
		}
		tableStr := tbl.String()
		logger.Infof("\n%s", kubedog.HeaderDividerCenteredStyled("Deleted Releases", kubedog.TableVisualWidth(tableStr), useColor))
		logger.Info(tableStr)
	}
	if len(ar.Failed) > 0 {
		tbl, _ := prettytable.NewTable(prettytable.Column{Header: "NAME"},
			prettytable.Column{Header: "NAMESPACE", MinWidth: 6},
			prettytable.Column{Header: "CHART", MinWidth: 6},
			prettytable.Column{Header: "VERSION", MinWidth: 6},
			prettytable.Column{Header: "DURATION", AlignRight: true},
		)
		tbl.Separator = "   "
		for _, release := range ar.Failed {
			err := tbl.AddRow(release.Name, release.Namespace, release.Chart, release.installedVersion, release.duration.Round(time.Second))
			if err != nil {
				logger.Warn("Could not add row, %v", err)
			}
		}
		tableStr := tbl.String()
		logger.Infof("\n%s", kubedog.HeaderDividerCenteredStyled("Failed Releases", kubedog.TableVisualWidth(tableStr), useColor))
		logger.Info(tableStr)
	}
	if len(ar.DeleteFailed) > 0 {
		tbl, _ := prettytable.NewTable(prettytable.Column{Header: "NAME"},
			prettytable.Column{Header: "NAMESPACE", MinWidth: 6},
			prettytable.Column{Header: "DURATION", AlignRight: true},
		)
		tbl.Separator = "   "
		for _, release := range ar.DeleteFailed {
			err := tbl.AddRow(release.Name, release.Namespace, release.duration.Round(time.Second))
			if err != nil {
				logger.Warn("Could not add row, %v", err)
			}
		}
		tableStr := tbl.String()
		logger.Infof("\n%s", kubedog.HeaderDividerCenteredStyled("Failed to Delete Releases", kubedog.TableVisualWidth(tableStr), useColor))
		logger.Info(tableStr)
	}
}

func escape(value string) string {
	intermediate := strings.ReplaceAll(value, "{", "\\{")
	intermediate = strings.ReplaceAll(intermediate, "}", "\\}")
	return strings.ReplaceAll(intermediate, ",", "\\,")
}

// escapeValue escapes a --set value. Helm's parser also treats a backslash as an
// escape, so it is doubled first and escape then adds its own.
func escapeValue(value string) string {
	return escape(strings.ReplaceAll(value, "\\", "\\\\"))
}

// MarshalYAML will ensure we correctly marshal SubHelmfileSpec structure correctly so it can be unmarshalled at some
// future time
func (p SubHelmfileSpec) MarshalYAML() (any, error) {
	type SubHelmfileSpecTmp struct {
		Path               string   `yaml:"path,omitempty"`
		Selectors          []string `yaml:"selectors,omitempty"`
		SelectorsInherited bool     `yaml:"selectorsInherited,omitempty"`
		Inherits           []string `yaml:"inherits,omitempty"`
		OverrideValues     []any    `yaml:"values,omitempty"`
	}
	return &SubHelmfileSpecTmp{
		Path:               p.Path,
		Selectors:          p.Selectors,
		SelectorsInherited: p.SelectorsInherited,
		Inherits:           p.Inherits,
		OverrideValues:     p.Environment.OverrideValues,
	}, nil
}

// UnmarshalYAML will unmarshal the helmfile yaml section and fill the SubHelmfileSpec structure
// this is required go-yto keep allowing string scalar for defining helmfile
func (hf *SubHelmfileSpec) UnmarshalYAML(unmarshal func(any) error) error {
	var tmp any
	if err := unmarshal(&tmp); err != nil {
		return err
	}

	switch i := tmp.(type) {
	case string: // single path definition without sub items, legacy sub helmfile definition
		hf.Path = i
	case map[any]any, map[string]any: // helmfile path with sub section
		var subHelmfileSpecTmp struct {
			Path               string   `yaml:"path"`
			Selectors          []string `yaml:"selectors"`
			SelectorsInherited bool     `yaml:"selectorsInherited"`
			Inherits           []string `yaml:"inherits"`

			Environment SubhelmfileEnvironmentSpec `yaml:",inline"`
		}
		if err := unmarshal(&subHelmfileSpecTmp); err != nil {
			return err
		}
		hf.Path = subHelmfileSpecTmp.Path
		hf.Selectors = subHelmfileSpecTmp.Selectors
		hf.SelectorsInherited = subHelmfileSpecTmp.SelectorsInherited
		hf.Inherits = subHelmfileSpecTmp.Inherits
		hf.Environment = subHelmfileSpecTmp.Environment
	}
	// since we cannot make sur the "console" string can be red after the "path" we must check we don't have
	// a SubHelmfileSpec with only selector and no path
	if hf.Selectors != nil && hf.Path == "" {
		return fmt.Errorf("found 'selectors' definition without path: %v", hf.Selectors)
	}
	// also exclude SelectorsInherited to true and explicit selectors
	if hf.SelectorsInherited && len(hf.Selectors) > 0 {
		return fmt.Errorf("you cannot use 'SelectorsInherited: true' along with and explicit selector for path: %v", hf.Path)
	}
	// inherits: only makes sense on a concrete sub-helmfile entry with a path;
	// reject a map-form entry that sets inherits without a path, mirroring the
	// selectors-without-path guard above.
	if len(hf.Inherits) > 0 && hf.Path == "" {
		return fmt.Errorf("found 'inherits' definition without path: %v", hf.Inherits)
	}
	// validate inherits: entries against the allowed set, failing fast on typos
	// (an unknown key would otherwise silently do nothing)
	for _, key := range hf.Inherits {
		if !IsValidInherit(key) {
			return fmt.Errorf("invalid inherits entry %q for path %q: allowed values are %v", key, hf.Path, AllowedInherits())
		}
	}
	return nil
}

func (st *HelmState) GenerateOutputDir(outputDir string, release *ReleaseSpec, outputDirTemplate string) (string, error) {
	// get absolute path of state file to generate a hash
	// use this hash to write helm output in a specific directory by state file and release name
	// ie. in a directory named stateFileName-stateFileHash-releaseName
	stateAbsPath, err := filepath.Abs(st.FilePath)
	if err != nil {
		return stateAbsPath, err
	}

	hasher := sha1.New()
	_, err = io.WriteString(hasher, stateAbsPath)
	if err != nil {
		return "", err
	}

	var stateFileExtension = filepath.Ext(st.FilePath)
	var stateFileName = st.FilePath[0 : len(st.FilePath)-len(stateFileExtension)]

	sha1sum := hex.EncodeToString(hasher.Sum(nil))[:8]

	var sb strings.Builder
	sb.WriteString(stateFileName)
	sb.WriteString("-")
	sb.WriteString(sha1sum)
	sb.WriteString("-")
	sb.WriteString(release.Name)

	if outputDirTemplate == "" {
		outputDirTemplate = filepath.Join("{{ .OutputDir }}", "{{ .State.BaseName }}-{{ .State.AbsPathSHA1 }}-{{ .Release.Name}}")
	}

	t, err := template.New("output-dir").Parse(outputDirTemplate)
	if err != nil {
		return "", fmt.Errorf("parsing output-dir template")
	}

	buf := &bytes.Buffer{}

	type state struct {
		BaseName    string
		Path        string
		AbsPath     string
		AbsPathSHA1 string
	}

	// Template data for output-dir-template. Environment provides .Name, .KubeContext, and .Values fields.
	data := struct {
		OutputDir   string
		State       state
		Release     *ReleaseSpec
		Environment environment.Environment
	}{
		OutputDir: outputDir,
		State: state{
			BaseName:    stateFileName,
			Path:        st.FilePath,
			AbsPath:     stateAbsPath,
			AbsPathSHA1: sha1sum,
		},
		Release:     release,
		Environment: st.Env,
	}

	if err := t.Execute(buf, data); err != nil {
		return "", fmt.Errorf("executing output-dir template: %w", err)
	}

	return buf.String(), nil
}

// generateChartPath generates the path of the output directory for chart downloads (e.g., fetch, pull, OCI chart downloads).
// It uses a go template with data from the chart name, output directory, release spec, and environment.
// If no template was provided (via the `--output-dir-template` flag) it uses the DefaultFetchOutputDirTemplate.
func (st *HelmState) generateChartPath(chartName string, outputDir string, release *ReleaseSpec, outputDirTemplate string) (string, error) {
	if outputDirTemplate == "" {
		outputDirTemplate = DefaultFetchOutputDirTemplate
	}

	t, err := template.New("output-dir-template").Parse(outputDirTemplate)
	if err != nil {
		return "", fmt.Errorf("parsing output-dir-template template %q: %w", outputDirTemplate, err)
	}

	buf := &bytes.Buffer{}
	// Template data for output-dir-template. Environment provides .Name, .KubeContext, and .Values fields.
	data := struct {
		ChartName   string
		OutputDir   string
		Release     ReleaseSpec
		Environment environment.Environment
	}{
		ChartName:   chartName,
		OutputDir:   outputDir,
		Release:     *release,
		Environment: st.Env,
	}
	if err := t.Execute(buf, data); err != nil {
		return "", fmt.Errorf("executing output-dir-template template: %w", err)
	}

	return buf.String(), nil
}

func (st *HelmState) GenerateOutputFilePath(release *ReleaseSpec, outputFileTemplate string) (string, error) {
	// get absolute path of state file to generate a hash
	// use this hash to write helm output in a specific directory by state file and release name
	// ie. in a directory named stateFileName-stateFileHash-releaseName
	stateAbsPath, err := filepath.Abs(st.FilePath)
	if err != nil {
		return stateAbsPath, err
	}

	hasher := sha1.New()
	_, err = io.WriteString(hasher, stateAbsPath)
	if err != nil {
		return "", err
	}

	var stateFileExtension = filepath.Ext(st.FilePath)
	var stateFileName = st.FilePath[0 : len(st.FilePath)-len(stateFileExtension)]

	sha1sum := hex.EncodeToString(hasher.Sum(nil))[:8]

	var sb strings.Builder
	sb.WriteString(stateFileName)
	sb.WriteString("-")
	sb.WriteString(sha1sum)
	sb.WriteString("-")
	sb.WriteString(release.Name)

	if outputFileTemplate == "" {
		outputFileTemplate = filepath.Join("{{ .State.BaseName }}-{{ .State.AbsPathSHA1 }}", "{{ .Release.Name }}.yaml")
	}

	t, err := template.New("output-file").Parse(outputFileTemplate)
	if err != nil {
		return "", fmt.Errorf("parsing output-file template %q: %w", outputFileTemplate, err)
	}

	buf := &bytes.Buffer{}

	type state struct {
		BaseName    string
		Path        string
		AbsPath     string
		AbsPathSHA1 string
	}

	data := struct {
		State       state
		Release     *ReleaseSpec
		Environment *environment.Environment
	}{
		State: state{
			BaseName:    stateFileName,
			Path:        st.FilePath,
			AbsPath:     stateAbsPath,
			AbsPathSHA1: sha1sum,
		},
		Release:     release,
		Environment: &st.Env,
	}

	if err := t.Execute(buf, data); err != nil {
		return "", fmt.Errorf("executing output-file template: %w", err)
	}

	return buf.String(), nil
}

func (st *HelmState) ToYaml() (string, error) {
	if result, err := yaml.Marshal(st); err != nil {
		return "", err
	} else {
		return string(result), nil
	}
}

// LoadYAMLForEmbedding loads the given values or secrets entries of a release so that `helmfile build --embed-values`
// can embed them into its output. tpe is "values" or "secrets" and is only used in error and log messages.
func (st *HelmState) LoadYAMLForEmbedding(release *ReleaseSpec, entries []any, missingFileHandler *string, tpe, pathPrefix string) ([]any, error) {
	var result []any

	if missingFileHandler == nil {
		missingFileHandler = st.getReleaseMissingFileHandler(release)
	}

	for _, v := range entries {
		switch t := v.(type) {
		case string:
			var values map[string]any

			paths, skip, err := st.storage().resolveFile(missingFileHandler, tpe, pathPrefix+t, st.getReleaseMissingFileHandlerConfig(release).resolveFileOptions()...)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}

			if len(paths) > 1 {
				return nil, fmt.Errorf("glob patterns in release values and secrets is not supported yet. please submit a feature request if necessary")
			}
			yamlOrTemplatePath := paths[0]

			yamlBytes, err := st.RenderReleaseValuesFileToBytes(release, yamlOrTemplatePath)
			if err != nil {
				return nil, fmt.Errorf("failed to render %s files %q: %w", tpe, t, err)
			}

			if err := yaml.Unmarshal(yamlBytes, &values); err != nil {
				return nil, err
			}

			result = append(result, values)
		default:
			result = append(result, v)
		}
	}

	return result, nil
}

func (st *HelmState) Reverse() {
	for i, j := 0, len(st.Releases)-1; i < j; i, j = i+1, j-1 {
		st.Releases[i], st.Releases[j] = st.Releases[j], st.Releases[i]
	}

	for i, j := 0, len(st.Helmfiles)-1; i < j; i, j = i+1, j-1 {
		st.Helmfiles[i], st.Helmfiles[j] = st.Helmfiles[j], st.Helmfiles[i]
	}
}

// Chart cache for both OCI and non-OCI charts to avoid duplicate downloads
type ChartCacheKey struct {
	Chart   string
	Version string
	// RepoURL is the URL of the repository that Chart refers to by name, if any.
	// Sub-helmfiles can use the same repository name for different repositories.
	RepoURL string
}

var downloadedCharts = make(map[ChartCacheKey]string) // key -> chart path
var downloadedChartsMutex sync.RWMutex

// getChartCacheKey creates a cache key for a chart and version
func (st *HelmState) getChartCacheKey(release *ReleaseSpec) ChartCacheKey {
	version := release.Version
	if version == "" {
		// Use empty string for latest version
		version = ""
	}
	var repoURL string
	if repo, _ := st.GetRepositoryAndNameFromChartName(release.Chart); repo != nil {
		repoURL = repo.URL
	}
	return ChartCacheKey{
		Chart:   release.Chart,
		Version: version,
		RepoURL: repoURL,
	}
}

// checkChartCache checks if a chart is already downloaded and returns its path
func (st *HelmState) checkChartCache(key ChartCacheKey) (string, bool) {
	downloadedChartsMutex.RLock()
	defer downloadedChartsMutex.RUnlock()
	path, exists := downloadedCharts[key]
	return path, exists
}

// addToChartCache adds a chart to the cache
func (st *HelmState) addToChartCache(key ChartCacheKey, path string) {
	downloadedChartsMutex.Lock()
	defer downloadedChartsMutex.Unlock()
	downloadedCharts[key] = path
}

// resetChartCacheForTest clears the global chart cache. For testing only.
func resetChartCacheForTest() {
	downloadedChartsMutex.Lock()
	defer downloadedChartsMutex.Unlock()
	downloadedCharts = make(map[ChartCacheKey]string)
}

// ociConstraintKey identifies one OCI constraint-resolution lookup: the
// registry-qualified chart reference (without oci:// prefix, version tag, or
// digest) plus the constraint string.
type ociConstraintKey struct {
	chartRef   string
	constraint string
}

// resolvedOCIConstraints memoizes constraint -> concrete-version resolutions
// for the lifetime of the process so that releases sharing the same OCI
// chart+constraint trigger at most one `helm show chart` registry round-trip
// per run, and consistently use one resolved version per chart+constraint
// even if the registry would answer two concurrent workers differently. Only
// successful resolutions are memoized — failures may be transient. Mirrors the
// downloadedCharts pattern above.
var resolvedOCIConstraints = make(map[ociConstraintKey]string)
var resolvedOCIConstraintsMutex sync.RWMutex

// resetResolvedOCIConstraintsForTest clears the resolution memo. For testing only.
func resetResolvedOCIConstraintsForTest() {
	resolvedOCIConstraintsMutex.Lock()
	defer resolvedOCIConstraintsMutex.Unlock()
	resolvedOCIConstraints = make(map[ociConstraintKey]string)
}

// isSharedCachePath returns true if the chartPath is within the shared cache directory.
// Charts in the shared cache should not be deleted during refresh to prevent race conditions
// when multiple processes are using the same cached chart.
func (st *HelmState) isSharedCachePath(chartPath string) bool {
	sharedCacheDir := remote.CacheDir()
	absChartPath, err := filepath.Abs(chartPath)
	if err != nil {
		st.logger.Debugf("failed to get absolute path for chartPath %q: %v", chartPath, err)
		return false
	}
	absSharedCache, err := filepath.Abs(sharedCacheDir)
	if err != nil {
		st.logger.Debugf("failed to get absolute path for shared cache dir %q: %v", sharedCacheDir, err)
		return false
	}
	resolvedChartPath, err := filepath.EvalSymlinks(absChartPath)
	if err != nil {
		resolvedChartPath = absChartPath
	}
	resolvedSharedCache, err := filepath.EvalSymlinks(absSharedCache)
	if err != nil {
		resolvedSharedCache = absSharedCache
	}
	return resolvedChartPath == resolvedSharedCache ||
		strings.HasPrefix(resolvedChartPath, resolvedSharedCache+string(filepath.Separator))
}

// chartDownloadAction represents what action should be taken after acquiring locks
type chartDownloadAction int

const (
	chartActionUseCached chartDownloadAction = iota // Use the cached chart
	chartActionDownload                             // Download the chart
	chartActionRefresh                              // Delete and re-download (refresh)
)

// chartLockResult contains the result of acquiring locks and checking cache.
// It supports both shared (read) and exclusive (write) locks using reader-writer semantics.
// Multiple processes can hold shared locks simultaneously, but exclusive locks block all others.
type chartLockResult struct {
	action         chartDownloadAction
	cachedPath     string        // Path to use if action is chartActionUseCached
	fileLock       *flock.Flock  // File lock for cross-process synchronization
	inProcessMutex *sync.RWMutex // In-process RWMutex for goroutine coordination
	isExclusive    bool          // True if holding exclusive lock, false if shared
	chartPath      string        // The chart path this lock is for (used for logging)
}

// Release releases all acquired locks (both file and in-process).
// This method is safe to call even if locks were not acquired.
func (r *chartLockResult) Release(logger *zap.SugaredLogger) {
	if r == nil {
		return
	}
	if r.inProcessMutex != nil {
		if r.isExclusive {
			r.inProcessMutex.Unlock()
		} else {
			r.inProcessMutex.RUnlock()
		}
	}
	if r.fileLock != nil {
		if err := r.fileLock.Unlock(); err != nil && logger != nil {
			logger.Warnf("Failed to release file lock for %s: %v", r.chartPath, err)
		}
	}
}

// acquireChartLock acquires file and in-process locks for chart download coordination.
// - Shared (read) lock: Used when chart already exists in cache
// - Exclusive (write) lock: Used when downloading or refreshing a chart
//
// The optional skipRefreshCheck callback, if provided, is called before deleting an existing
// chart for refresh. If it returns true, the existing chart is used instead of being deleted.
// This allows callers to check in-memory caches to prevent redundant re-downloads within a process.
// NOTE: The callback is executed while holding an exclusive lock, so it should be fast and non-blocking.
//
// IMPORTANT: Locks are released immediately after download completes.
// For process-specific temp directories, cleanup is deferred until after helm operations.
// For the shared cache directory, refresh is skipped entirely to prevent race conditions
// between processes (use `helmfile cache cleanup` to force refresh).
func (st *HelmState) acquireChartLock(chartPath string, opts ChartPrepareOptions, skipRefreshCheck func() bool) (*chartLockResult, error) {
	result := &chartLockResult{
		chartPath: chartPath,
	}

	// Ensure lock directory exists
	lockFilePath := chartPath + ".lock"
	lockFileDir := filepath.Dir(lockFilePath)
	if err := os.MkdirAll(lockFileDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create lock directory %s: %w", lockFileDir, err)
	}
	result.fileLock = flock.New(lockFilePath)

	needsRefresh := !opts.SkipDeps && !opts.SkipRefresh

	// Optimistic path: Try shared lock first if cache likely exists and no refresh needed
	if st.fs.DirectoryExistsAt(chartPath) && !needsRefresh {
		if err := st.acquireSharedLock(result, chartPath); err != nil {
			// Failed to acquire shared lock, will try exclusive below
			st.logger.Debugf("Failed to acquire shared lock for %s: %v, trying exclusive", chartPath, err)
		} else {
			// Got shared lock, validate cache
			if fullChartPath, err := findChartDirectory(chartPath); err == nil {
				result.action = chartActionUseCached
				result.cachedPath = filepath.Dir(fullChartPath)
				st.logger.Debugf("Using cached chart at %s (shared lock)", result.cachedPath)
				return result, nil
			}
			// Invalid cache - release shared lock and acquire exclusive
			st.logger.Debugf("Chart cache at %s is invalid, upgrading to exclusive lock", chartPath)
			result.Release(st.logger)
			// Reinitialize fileLock after releasing shared lock for exclusive lock acquisition
			result.fileLock = flock.New(lockFilePath)
		}
	}

	// Need exclusive lock for: download, refresh, or cache validation failure
	if err := st.acquireExclusiveLock(result, chartPath); err != nil {
		return nil, err
	}

	// Double-check after acquiring exclusive lock (another process may have populated cache)
	if st.fs.DirectoryExistsAt(chartPath) {
		fullChartPath, err := findChartDirectory(chartPath)
		if err == nil {
			// Valid cache exists now
			if !needsRefresh {
				// Another process populated the cache while we waited for lock
				result.action = chartActionUseCached
				result.cachedPath = filepath.Dir(fullChartPath)
				st.logger.Debugf("Using cached chart at %s (populated by another process)", result.cachedPath)
				return result, nil
			}
			// Refresh mode requested - check if we should skip (e.g., in-memory cache populated by another worker)
			if skipRefreshCheck != nil && skipRefreshCheck() {
				result.action = chartActionUseCached
				result.cachedPath = filepath.Dir(fullChartPath)
				st.logger.Debugf("Skipping refresh for chart at %s (another worker already cached)", result.cachedPath)
				return result, nil
			}
			// Skip refresh for shared cache paths to prevent race conditions when multiple
			// processes are using the same cached chart. Use `helmfile cache cleanup` to force refresh.
			if st.isSharedCachePath(chartPath) {
				st.logger.Infof("Skipping refresh for chart at %s (shared cache, another process may be using it; run 'helmfile cache cleanup' to force refresh)", chartPath)
				result.action = chartActionUseCached
				result.cachedPath = filepath.Dir(fullChartPath)
				return result, nil
			}
			// Proceed with refresh: delete and re-download
			st.logger.Debugf("Refreshing chart at %s (exclusive lock)", chartPath)
			if err := os.RemoveAll(chartPath); err != nil {
				result.Release(st.logger)
				return nil, fmt.Errorf("failed to remove chart directory for refresh: %w", err)
			}
			result.action = chartActionRefresh
		} else {
			// Directory exists but invalid (no Chart.yaml) - corrupted cache
			// Skip deletion for shared cache paths to prevent race conditions
			if st.isSharedCachePath(chartPath) {
				result.Release(st.logger)
				return nil, fmt.Errorf("chart directory at %s is corrupted (%w); cannot safely remove from shared cache while other processes may be running. Please run 'helmfile cache cleanup' to clear the cache", chartPath, err)
			} else {
				st.logger.Debugf("Chart directory at %s is corrupted: %v, will re-download", chartPath, err)
				if err := os.RemoveAll(chartPath); err != nil {
					result.Release(st.logger)
					return nil, fmt.Errorf("failed to remove corrupted chart directory: %w", err)
				}
				result.action = chartActionDownload
			}
		}
	} else {
		result.action = chartActionDownload
	}

	return result, nil
}

// acquireSharedLock acquires a shared (read) lock for concurrent read access.
// Multiple processes can hold shared locks simultaneously, but shared locks
// block exclusive lock acquisition.
// Lock order: in-process mutex first, then file lock (to prevent deadlock).
func (st *HelmState) acquireSharedLock(result *chartLockResult, chartPath string) error {
	const lockTimeout = 30 * time.Second

	// Acquire in-process RLock FIRST (consistent ordering prevents deadlock)
	result.inProcessMutex = st.getNamedRWMutex(chartPath)
	result.inProcessMutex.RLock()

	ctx, cancel := gocontext.WithTimeout(gocontext.Background(), lockTimeout)
	defer cancel()

	locked, err := result.fileLock.TryRLockContext(ctx, 500*time.Millisecond)
	if err != nil {
		result.inProcessMutex.RUnlock()
		return fmt.Errorf("failed to acquire shared file lock for chart %s: %w", chartPath, err)
	}
	if !locked {
		result.inProcessMutex.RUnlock()
		return fmt.Errorf("timeout waiting for shared file lock on chart %s", chartPath)
	}

	result.isExclusive = false
	return nil
}

// acquireExclusiveLock acquires an exclusive (write) lock with retry logic.
// Exclusive locks block all other locks (both shared and exclusive).
// Lock order: in-process mutex first, then file lock (to prevent deadlock).
func (st *HelmState) acquireExclusiveLock(result *chartLockResult, chartPath string) error {
	const (
		lockTimeout  = 30 * time.Second
		maxRetries   = 3
		retryBackoff = 1 * time.Second
	)

	// Acquire in-process Lock FIRST (consistent ordering prevents deadlock)
	result.inProcessMutex = st.getNamedRWMutex(chartPath)
	result.inProcessMutex.Lock()

	var locked bool
	var lockErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		ctx, cancel := gocontext.WithTimeout(gocontext.Background(), lockTimeout)
		locked, lockErr = result.fileLock.TryLockContext(ctx, 500*time.Millisecond)
		cancel()

		if locked {
			break
		}
		if lockErr != nil {
			// Actual file system error (not timeout) - worth retrying
			st.logger.Warnf("Failed to acquire exclusive file lock (attempt %d/%d): %v", attempt, maxRetries, lockErr)
			if attempt < maxRetries {
				// Release in-process mutex during backoff to avoid blocking other goroutines
				result.inProcessMutex.Unlock()
				time.Sleep(retryBackoff)
				result.inProcessMutex.Lock()
			}
		} else {
			// Timeout (flock returns false, nil when context deadline exceeded)
			// Don't retry on timeout - 30s is already a long wait, another process likely holds the lock
			result.inProcessMutex.Unlock()
			return fmt.Errorf("timeout waiting for exclusive file lock on chart %s after %v", chartPath, lockTimeout)
		}
	}

	if !locked {
		result.inProcessMutex.Unlock()
		return fmt.Errorf("failed to acquire exclusive file lock for chart %s after %d attempts: %w", chartPath, maxRetries, lockErr)
	}

	result.isExclusive = true
	return nil
}

// getOCIChart downloads or retrieves an OCI chart from cache.
// Locks are acquired during download and released immediately after.
// A per-chart+version mutex serializes downloads within the process so that
// concurrent releases using the same OCI chart don't race (issue #768).
func (st *HelmState) getOCIChart(release *ReleaseSpec, tempDir string, helm helmexec.Interface, opts ChartPrepareOptions) (*string, error) {
	qualifiedChartName, chartName, chartVersion, err := st.getOCIQualifiedChartName(release)
	if err != nil {
		return nil, err
	}

	if qualifiedChartName == "" {
		return nil, nil
	}

	// Resolve a semver constraint (e.g. "~1", "^2.0.0") to a concrete registry
	// tag BEFORE deriving the on-disk cache key. Without this step the cache
	// path is a function of the raw constraint string (safeVersionPath("~1")
	// => "_1"), so a stale first-resolution is served indefinitely even after
	// the registry publishes a newer matching tag. See issue #2766.
	release, qualifiedChartName, chartVersion = st.applyOCIConstraintResolution(release, qualifiedChartName, chartVersion, helm, opts)

	cacheKey := st.getChartCacheKey(release)

	// Fast path: check in-process cache without acquiring any lock.
	if cachedPath, exists := st.checkChartCache(cacheKey); exists && st.fs.DirectoryExistsAt(cachedPath) {
		st.logger.Debugf("OCI chart %s:%s already downloaded, using cached version at %s", chartName, chartVersion, cachedPath)
		return &cachedPath, nil
	}

	// Serialize downloads per chart+version within this process (issue #768).
	downloadMu := st.getNamedRWMutex("chart-download:" + cacheKey.Chart + ":" + cacheKey.Version)
	downloadMu.Lock()
	defer downloadMu.Unlock()

	// Double-check: another worker may have completed the download while we waited.
	if cachedPath, exists := st.checkChartCache(cacheKey); exists && st.fs.DirectoryExistsAt(cachedPath) {
		st.logger.Debugf("OCI chart %s:%s downloaded by another worker, using cached version at %s", chartName, chartVersion, cachedPath)
		return &cachedPath, nil
	}

	if opts.OutputDirTemplate == "" {
		tempDir = remote.CacheDir()
	}

	chartPath, _ := st.getOCIChartPath(tempDir, release, chartName, chartVersion, opts.OutputDirTemplate)

	// Acquire locks and determine action
	// Pass a callback that checks if another worker in this process has already cached the chart.
	// This prevents deleting and re-downloading a chart that was just downloaded by another worker.
	lockResult, err := st.acquireChartLock(chartPath, opts, func() bool {
		_, exists := st.checkChartCache(cacheKey)
		return exists
	})
	if err != nil {
		return nil, err
	}

	// If cached on filesystem, release lock and return
	if lockResult.action == chartActionUseCached {
		st.addToChartCache(cacheKey, lockResult.cachedPath)
		lockResult.Release(st.logger)
		return &lockResult.cachedPath, nil
	}

	// Ensure temp directory exists
	if _, err := os.Stat(tempDir); err != nil {
		if err := os.MkdirAll(tempDir, 0755); err != nil {
			lockResult.Release(st.logger)
			return nil, err
		}
	}

	// Download the chart. chartOCIFlags carries only the transport flags; the
	// release's verify/keyring take precedence over the repository's here.
	flags := st.chartOCIFlags(release)
	flags = st.appendVerifyFlags(flags, release)
	flags = st.appendKeyringFlags(flags, release)
	flags = st.appendChartDownloadFlags(flags, release)
	// Use the clean chartVersion (without digest) from getOCIQualifiedChartName
	// rather than chartVersionFlags which uses release.Version verbatim.
	// The digest is already embedded in qualifiedChartName.
	// When a digest is present, omit --version: the digest is the authoritative
	// content identifier, and passing both causes errors in some Helm versions.
	if chartVersion != "" && !strings.Contains(qualifiedChartName, "@") {
		flags = append(flags, "--version", chartVersion)
	}
	if st.isDevelopment(release) {
		flags = append(flags, "--devel")
	}

	if err := helm.ChartPull(qualifiedChartName, chartPath, flags...); err != nil {
		// As in forcedDownloadChart, `helm pull --untar` extracts in place, so a failed pull
		// can leave a partially extracted chart behind. A leftover with a Chart.yaml is
		// accepted by findChartDirectory, and the shared cache dir is never refreshed, so
		// every later run would reuse it instead of pulling the chart again. Remove it
		// while the exclusive lock is still held.
		if rmErr := os.RemoveAll(chartPath); rmErr != nil {
			st.logger.Warnf("failed to remove partial chart download at %s: %v", chartPath, rmErr)
		}
		lockResult.Release(st.logger)
		return nil, err
	}

	if err := helm.ChartExport(qualifiedChartName, chartPath); err != nil {
		lockResult.Release(st.logger)
		return nil, err
	}

	fullChartPath, err := findChartDirectory(chartPath)
	if err != nil {
		lockResult.Release(st.logger)
		return nil, err
	}

	chartPath = filepath.Dir(fullChartPath)

	// Add to global chart cache
	st.addToChartCache(cacheKey, chartPath)

	// Release lock immediately after download - the tempDir cleanup is deferred
	// until after helm operations complete, so the chart won't be deleted mid-use.
	lockResult.Release(st.logger)

	return &chartPath, nil
}

// IsOCIChart returns true if the chart is an OCI chart
func (st *HelmState) IsOCIChart(chart string) bool {
	if strings.HasPrefix(chart, "oci://") {
		return true
	}

	repo, _ := st.GetRepositoryAndNameFromChartName(chart)
	if repo == nil {
		return false
	}
	return repo.OCI
}

// isPrefetchEligibleChart returns true if chart unambiguously refers to a
// remote source: an OCI reference, or a "repo/chart" string whose repo prefix
// matches a configured `repositories:` entry. Used by PrepareCharts to decide
// which shared chart keys are safe to force-download (see issue #2741) -
// local chart paths conventionally shaped like "dir/chart" (e.g.
// "charts/frontend") must not be mistaken for registry references.
func (st *HelmState) isPrefetchEligibleChart(chart string) bool {
	if strings.HasPrefix(chart, "oci://") {
		return true
	}
	repo, _ := st.GetRepositoryAndNameFromChartName(chart)
	return repo != nil
}

// NeedsRepoUpdate returns true if there are any repositories that require `helm repo update`.
// OCI repositories don't need `helm repo update` as they use `helm registry login` instead.
func (st *HelmState) NeedsRepoUpdate() bool {
	for _, repo := range st.Repositories {
		if !repo.OCI {
			return true
		}
	}
	return false
}

// parseOCIChartRef parses an OCI chart URL into base URL, version tag, and digest.
// Examples:
//
//	oci://registry/chart            → (oci://registry/chart, "", "")
//	oci://registry/chart:2.0.0     → (oci://registry/chart, "2.0.0", "")
//	oci://registry/chart@sha256:a  → (oci://registry/chart, "", "sha256:a")
//	oci://registry/chart:2.0@sha256:a → (oci://registry/chart, "2.0", "sha256:a")
//	oci://reg:5000/chart:1.0@sha256:a → (oci://reg:5000/chart, "1.0", "sha256:a")
func parseOCIChartRef(chartURL string) (baseURL, version, digest string) {
	// Split off digest first (everything after @)
	if atIdx := strings.Index(chartURL, "@"); atIdx >= 0 {
		digest = chartURL[atIdx+1:]
		chartURL = chartURL[:atIdx]
	}

	// Find version tag: last ":" that comes after the last "/"
	lastSlash := strings.LastIndex(chartURL, "/")
	lastColon := strings.LastIndex(chartURL, ":")
	if lastColon > lastSlash {
		version = chartURL[lastColon+1:]
		baseURL = chartURL[:lastColon]
	} else {
		baseURL = chartURL
	}

	return baseURL, version, digest
}

// parseVersionDigest splits a version string that may contain an OCI digest.
// Examples:
//
//	"2.0.0"              → ("2.0.0", "")
//	"2.0.0@sha256:abc"   → ("2.0.0", "sha256:abc")
//	"@sha256:abc"        → ("", "sha256:abc")
//	""                   → ("", "")
func parseVersionDigest(version string) (ver, digest string) {
	if before, after, ok := strings.Cut(version, "@"); ok {
		return before, after
	}
	return version, ""
}

func (st *HelmState) getOCIQualifiedChartName(release *ReleaseSpec) (string, string, string, error) {
	// For issue #2247: Don't default to "latest" - use empty string to let Helm pull the latest version
	// Only use the version explicitly provided by the user
	chartVersion := release.Version

	// In development mode with no version, omit version flag so --devel works correctly
	if st.isDevelopment(release) && release.Version == "" {
		chartVersion = ""
	}

	if !st.IsOCIChart(release.Chart) {
		return "", "", chartVersion, nil
	}

	// Reject explicit "latest" for OCI charts (issue #1047, #2247)
	// This only applies if user explicitly specified "latest", not when version is omitted
	// We reject for all Helm versions to ensure consistent behavior
	// Strip any digest suffix before checking (e.g. "latest@sha256:..." is still invalid)
	versionForCheck, _ := parseVersionDigest(release.Version)
	if versionForCheck == "latest" {
		return "", "", "", fmt.Errorf("the version for OCI charts should be semver compliant, the latest tag is not supported")
	}

	var qualifiedChartName, chartName string
	if strings.HasPrefix(release.Chart, "oci://") {
		// Parse version and digest from the chart URL
		baseURL, versionInURL, digestInURL := parseOCIChartRef(release.Chart)

		// Parse version and digest from the version field
		versionInField, digestInField := parseVersionDigest(chartVersion)

		// Merge: version field takes precedence; fall back to URL-embedded version
		finalVersion := versionInField
		if finalVersion == "" && versionInURL != "" {
			finalVersion = versionInURL
		}

		// Merge: URL-embedded digest takes precedence; fall back to version field digest
		finalDigest := digestInURL
		if finalDigest == "" {
			finalDigest = digestInField
		}

		// Extract chart name from base URL (last path segment)
		parts := strings.Split(baseURL, "/")
		chartName = parts[len(parts)-1]

		// Build qualifiedChartName: base (without oci:// prefix) + digest or version
		base := strings.TrimPrefix(baseURL, "oci://")
		if finalDigest != "" {
			// Digest present — put it in the URL; version goes through --version flag only
			qualifiedChartName = fmt.Sprintf("%s@%s", base, finalDigest)
		} else if versionInURL == "" && finalVersion != "" {
			// Version from field only (backward compatible format)
			qualifiedChartName = fmt.Sprintf("%s:%s", base, finalVersion)
		} else {
			// Version came from URL (handled via --version flag) or no version at all
			qualifiedChartName = base
		}

		chartVersion = finalVersion
	} else {
		var repo *RepositorySpec
		repo, chartName = st.GetRepositoryAndNameFromChartName(release.Chart)

		// Handle digest in version field for repo-aliased OCI charts too
		base := fmt.Sprintf("%s/%s", repo.URL, chartName)
		finalVersion, digest := parseVersionDigest(chartVersion)

		switch {
		case digest != "":
			qualifiedChartName = fmt.Sprintf("%s@%s", base, digest)
		case finalVersion != "":
			qualifiedChartName = fmt.Sprintf("%s:%s", base, finalVersion)
		default:
			qualifiedChartName = base
		}

		chartVersion = finalVersion
	}

	return qualifiedChartName, chartName, chartVersion, nil
}

func (st *HelmState) FullFilePath() (string, error) {
	var wd string
	var err error
	if st.fs != nil {
		wd, err = st.fs.Getwd()
	}
	// When FilePath already contains basePath as a prefix (e.g. when loaded
	// with a baseDir), avoid double-counting basePath in the result.
	if st.basePath != "" && strings.HasPrefix(st.FilePath, st.basePath+string(filepath.Separator)) {
		return filepath.Join(wd, st.FilePath), err
	}
	return filepath.Join(wd, st.basePath, st.FilePath), err
}

// getOCIChartPath returns the directory an OCI chart is downloaded to. Without an
// outputDirTemplate it is below the cache directory that all helmfile runs share,
// so the path has to identify the chart on its own: it holds the registry rather
// than the repository name, which only has a meaning within one helmfile, and the
// digest when the version is pinned to one.
func (st *HelmState) getOCIChartPath(tempDir string, release *ReleaseSpec, chartName, chartVersion, outputDirTemplate string) (string, error) {
	if outputDirTemplate != "" {
		return st.generateChartPath(chartName, tempDir, release, outputDirTemplate)
	}

	pathElems := []string{tempDir}

	replacer := strings.NewReplacer(
		":", "_",
		"//", "_",
		".", "_",
		"&", "_",
	)
	chart := release.Chart
	if repo, name := st.GetRepositoryAndNameFromChartName(chart); repo != nil {
		// The same path as for a release that uses the full oci:// URL.
		chart = fmt.Sprintf("oci://%s/%s", repo.URL, name)
	}
	qName := strings.Split(replacer.Replace(chart), "/")

	versionElem := safeVersionPath(chartVersion)
	// chartVersion comes without the digest.
	if _, digest := parseVersionDigest(release.Version); digest != "" {
		versionElem += "@" + strings.ReplaceAll(digest, ":", "_")
	}

	pathElems = append(pathElems, qName...)
	pathElems = append(pathElems, versionElem)
	return filepath.Join(pathElems...), nil
}

// applyOCIConstraintResolution resolves a semver constraint version (e.g.
// "~1", "^2.0.0") for an OCI release to a concrete registry tag and returns
// the (possibly updated) release, qualified chart name, and chart version for
// the downstream cache-key, cache-path, and `--version` derivation in
// getOCIChart.
//
// It is a no-op — returning its inputs unchanged — when resolution is skipped
// (see skipOCIConstraintResolution), opted out, when the version is not a
// constraint, or when resolution fails. Every failure mode therefore degrades
// to the pre-fix constraint-keyed caching behavior instead of failing the
// render. See issue #2766.
func (st *HelmState) applyOCIConstraintResolution(release *ReleaseSpec, qualifiedChartName, chartVersion string, helm helmexec.Interface, opts ChartPrepareOptions) (*ReleaseSpec, string, string) {
	if st.skipOCIConstraintResolution(release, opts) {
		return release, qualifiedChartName, chartVersion
	}
	resolved, changed, err := st.resolveOCIConstraintVersion(release, helm, qualifiedChartName, chartVersion)
	if err != nil {
		st.logger.Warnf("resolving OCI version constraint %q for release %q failed: %v; falling back to unresolved constraint for cache key (a stale cache may be served)", chartVersion, release.Name, err)
		return release, qualifiedChartName, chartVersion
	}
	if !changed {
		return release, qualifiedChartName, chartVersion
	}
	st.logger.Debugf("resolved OCI version constraint %q for release %q to %q", chartVersion, release.Name, resolved)

	// Rewrite the release copy so the downstream cache key, path template,
	// and --version flag all agree on the resolved value.
	releaseCopy := *release
	releaseCopy.Version = resolved
	resolvedRelease := &releaseCopy

	// Recompute the qualified chart ref so its embedded `:<version>` tag
	// (added by getOCIQualifiedChartName when version came from the
	// `version:` field) also carries the resolved value; otherwise
	// `helm chart pull` would receive `<repo>/<chart>:<constraint>` alongside
	// a `--version <resolved>` flag, which is at best redundant and at worst
	// rejected by future Helm versions.
	requalified, _, requalifiedVersion, requalifyErr := st.getOCIQualifiedChartName(resolvedRelease)
	if requalifyErr != nil {
		// Should not happen: the release already parsed once above with the
		// raw constraint. Fall back to the pre-fix behavior entirely (raw
		// constraint in the cache key, ref, and --version flag) rather than
		// a half-resolved mix of the two.
		st.logger.Warnf("re-qualifying OCI chart name for release %q after version resolution failed: %v; using pre-resolution values", release.Name, requalifyErr)
		return release, qualifiedChartName, chartVersion
	}
	return resolvedRelease, requalified, requalifiedVersion
}

// resolveOCIConstraintVersion resolves a semver constraint version (e.g. "~1",
// "^2.0", "*") for an OCI release to the concrete registry tag that helm would
// download. It runs `helm show chart <ref> --version <constraint> [flags]`
// which returns the resolved chart's Chart.yaml; the returned Version is the
// concrete tag helm picked. The returned bool indicates whether the effective
// version actually changed (false when the input was already a pinned semver,
// resolution is opted out, the release is not OCI-backed, or the helm
// implementation does not expose the ShowChartWithFlags capability).
// Successful resolutions are memoized per chart+constraint for the lifetime
// of the process, so repeated lookups cost no additional registry round-trips.
//
// This is a helper for getOCIChart. Callers should tolerate errors: a failed
// resolution shouldn't break rendering; it just falls back to the pre-fix
// caching behavior (cache path derived from the raw constraint).
func (st *HelmState) resolveOCIConstraintVersion(release *ReleaseSpec, helm helmexec.Interface, qualifiedChartName, chartVersion string) (string, bool, error) {
	if !st.resolveOCIVersionsEnabled(release) {
		return chartVersion, false, nil
	}
	// Nothing to resolve for empty version (helm treats it as "latest") or
	// pinned semver — safeVersionPath is a no-op on those and the cache key is
	// already unambiguous.
	if chartVersion == "" || !isVersionConstraint(chartVersion) {
		return chartVersion, false, nil
	}
	// Only OCI releases hit this code path via getOCIChart, but double-check
	// so this helper is safe to call from other contexts too.
	if !st.IsOCIChart(release.Chart) {
		return chartVersion, false, nil
	}
	// Digest-pinned references bypass version resolution: the digest is the
	// authoritative content identifier and helm ignores --version in that case.
	if strings.Contains(qualifiedChartName, "@") {
		return chartVersion, false, nil
	}
	// Type-assert to the optional ChartInspector capability so third-party
	// implementations of helmexec.Interface that predate this feature keep
	// compiling and simply fall back to the pre-fix caching behavior.
	inspector, ok := helm.(helmexec.ChartInspector)
	if !ok {
		return chartVersion, false, nil
	}

	// Strip any :<version> tag that getOCIQualifiedChartName may have embedded
	// in the ref, so `helm show chart` uses --version alone to resolve the
	// constraint. `helm show chart oci://...:X --version Y` resolves Y against
	// the registry regardless of X, but the ref without a tag matches the shape
	// of a normal `helm pull` invocation and is what helm's own docs recommend
	// for constraint resolution. parseOCIChartRef splits off any digest first,
	// then the last tag colon after the last slash, preserving registry ports.
	base, _, _ := parseOCIChartRef(qualifiedChartName)
	ref := "oci://" + base

	// One registry round-trip per chart+constraint per process. The flags
	// above do not influence WHICH tag a constraint matches (they only govern
	// TLS/verification/registry credentials), so the memo key can ignore them.
	// Concurrent misses may still race and both hit the registry; last write
	// wins, which is harmless.
	memoKey := ociConstraintKey{chartRef: base, constraint: chartVersion}
	resolvedOCIConstraintsMutex.RLock()
	memoized, hit := resolvedOCIConstraints[memoKey]
	resolvedOCIConstraintsMutex.RUnlock()
	if hit {
		return memoized, memoized != chartVersion, nil
	}

	flags := st.chartOCIFlags(release)
	flags = st.appendVerifyFlags(flags, release)
	flags = st.appendKeyringFlags(flags, release)
	flags = st.appendChartDownloadFlags(flags, release)
	// --devel is deliberately omitted: helm ignores it whenever --version is
	// set, and --version is always passed here.
	flags = append(flags, "--version", chartVersion)

	metadata, err := inspector.ShowChartWithFlags(ref, flags...)
	if err != nil {
		return chartVersion, false, err
	}
	if metadata.Version == "" {
		return chartVersion, false, fmt.Errorf("helm show chart %s --version %s returned an empty Chart.yaml version", ref, chartVersion)
	}
	resolvedOCIConstraintsMutex.Lock()
	resolvedOCIConstraints[memoKey] = metadata.Version
	resolvedOCIConstraintsMutex.Unlock()
	if metadata.Version == chartVersion {
		return chartVersion, false, nil
	}
	return metadata.Version, true, nil
}

// skipOCIConstraintResolution reports whether OCI constraint resolution
// should be skipped for this release, falling back to the constraint-keyed
// cache path (the pre-fix behavior, which reuses whatever the previous
// resolution cached). Resolution costs one `helm show chart` registry
// round-trip per constraint-versioned OCI release; honoring --skip-refresh
// (CLI flag, per-release skipRefresh, or helmDefaults.skipRefresh) keeps
// offline and cache-only workflows free of network attempts. Precedence
// mirrors the other skipRefresh consumers in prepareChartForRelease: the CLI
// flag forces skipping, then an explicit per-release value, then
// helmDefaults.
func (st *HelmState) skipOCIConstraintResolution(release *ReleaseSpec, opts ChartPrepareOptions) bool {
	if opts.SkipRefresh {
		return true
	}
	if release.SkipRefresh != nil {
		return *release.SkipRefresh
	}
	return st.HelmDefaults.SkipRefresh
}

// resolveOCIVersionsEnabled reports whether OCI constraint resolution is
// enabled for this release. Per-release setting wins over helmDefaults; both
// default to true (the fix is on unless explicitly opted out).
func (st *HelmState) resolveOCIVersionsEnabled(release *ReleaseSpec) bool {
	if release.ResolveOCIVersions != nil {
		return *release.ResolveOCIVersions
	}
	if st.HelmDefaults.ResolveOCIVersions != nil {
		return *st.HelmDefaults.ResolveOCIVersions
	}
	return true
}
