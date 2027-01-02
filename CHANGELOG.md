## [Unreleased]

### Changed

- `helmfile apply` now always reruns `helm upgrade` for releases that exist in the cluster but are not in the `deployed` state (e.g. `failed` or `pending`), even when helm-diff reports no changes. Previously an unchanged failed release was silently skipped, giving the false impression of a successful deployment. `helmfile diff --detailed-exitcode` likewise reports such releases as changed (exit code 2); a plain `helmfile diff` is unaffected. Releases checked through the `HELMFILE_USE_HELM_STATUS_TO_CHECK_RELEASE_EXISTENCE` environment variable keep the previous behavior, because `helm status` cannot distinguish release states (#1043)
- `helm list` is now invoked with `-o yaml` and its output is parsed into a structured release description instead of tab-separated text (#1043)
- `helmfile sync` and `helmfile apply` now read the deployed chart version for the end-of-run summary via `helm history <release> --max 1` instead of a namespace-wide `helm list --filter ^<release>$` scan, which listed every release in the namespace after each installed release and slowed runs with many or history-heavy releases (#2915)
- `--include-needs` now includes only the direct `needs` of the selected releases in every command. Previously `apply`, `sync`, `diff`, `template`, `lint` and `unittest` also included transitive needs (needs of needs), although the flag was documented as direct-only. Use `--include-transitive-needs` to keep including the whole dependency chain (#1003)
- **Breaking for Go importers only:** `App.ForEachState`, `App.Wrap` (and the function it returns), `HelmState.SelectReleases`, `HelmState.GetSelectedReleases`, `HelmState.FilterReleases` and `HelmState.UpdateDeps` now take an `includeNeeds` flag before `includeTransitiveNeeds`, so that direct and transitive needs can be told apart. Code importing `github.com/helmfile/helmfile/pkg/app` or `pkg/state` must pass `includeNeeds` explicitly; pass `false` to keep the previous behavior. The CLI is unaffected beyond the `--include-needs` change above (#1003)
- **Breaking for Go importers only:** `state.SetValue.Value` is now a `*string`, so that an explicit empty string can be told apart from an omitted or null `value:`. Code constructing `state.SetValue` literals with `Value: "x"` must use `Value: &x` or `new("x")`. The CLI is unaffected beyond the empty `value:` fix below (#3009)

### Added

- Add `condition` to release `dependencies:` entries, written to the generated `Chart.yaml`; it defaults to `<alias or chart name>.enabled` when empty (#1258)
- Add opt-in OpenTelemetry tracing and metrics (`--otel-tracing` / `HELMFILE_OTEL_TRACING`, experimental): command/state-load/release/hook spans with one span per helm subprocess, plus `helmfile.helm.exec.duration`, `helmfile.release.duration`, and `helmfile.release.count` metrics (per-release dimensions opt-in via `HELMFILE_OTEL_METRICS_PER_RELEASE`), exported via standard `OTEL_*` environment variables. See [docs/otel.md](docs/otel.md) and the [design proposal](docs/proposals/otel-tracing.md) (#2767)
- Add support for `conditionTemplate` and allow `condition` to be set directly to `true` or `false`.
- Add `--allow-failed-releases` global flag to continue preparing charts for the remaining releases when chart preparation fails for a release; failed releases are skipped and all failures are reported at the end (#2616)
- Add the `dir=` selector for path-based release filtering and sub-helmfile traversal skip (#2609)

### Deprecated

- The label key `dir` is now reserved for the `dir=` selector. User-defined `dir` labels in `commonLabels` or release `labels` log a warning and are ignored for selector matching; they will be rejected with an error in a future release (#2609)
- Resolving a relative path declared in a base helmfile from the directory of the helmfile that includes it is deprecated. Paths now resolve from the base's own directory; a path that only exists next to the including helmfile still works but logs a deprecation warning (#2921)

### Fixed

- `.Environment.KubeContext` in the templated values files of an environment (`environments.<name>.values`) and of the top-level `values` now renders the `kubeContext` set on that environment, as it already did in release values files. It used to be empty or, in a multi-document helmfile, the one of an earlier document (#1213)
- `needs` entries written with a namespace or a kube context now follow `--namespace`, `--kube-context` and the top-level `namespace` and `kubeContext`, like the releases themselves. Such a helmfile used to fail with `depend(s) on an undefined release` when one of them was set. A release that lists the same need twice no longer panics (#3016)
- Whole numbers from `.hcl` values files now reach templates as integers, as those from YAML files do, instead of as floats: `1000000` was rendered as `1e+06` and `123456789012` as `1.23456789012e+11`. A template that compares such a value with a float literal, e.g. `eq .Values.x 3.0`, needs `3` now, and `printf "%.0f"` on it needs `%d`
- An unquoted date in YAML, such as `tag: 2024-01-15`, is kept as written, as helm and Helmfile before v1.1.0 do. In environment values and inline release values it used to become `2024-01-15T00:00:00Z`, or `2024-01-15 00:00:00 +0000 UTC` when printed by a template. Such values are strings in templates now. Write `{{ .Values.day | toDate "2006-01-02" | date "2006" }}` instead of `{{ .Values.day | date "2006" }}`, which prints the current time for a string without an error; `.Values.day.Format` fails
- helmfile no longer panics when the `.hcl` values files of an environment define no value, for example because the whole `values` block is commented out (#3008)
- `helmfile deps` no longer skips local charts when `helmfile.d` holds several files. It looked for them in the working directory instead of the helmfile's directory, took them for remote charts and exited successfully without running `helm dependency update` (#3004)
- `helmfile apply` with nothing to change now runs the `cleanup` hooks of the releases. It ran their `prepare` hooks and then returned without running `cleanup` (#3021)
- A local chart written without `./`, such as `chart: charts/foo` or a `dependencies` entry, is now found from the helmfile's directory when `helmfile.d` holds several files. It used to be taken for a repository chart and fail with `repo charts not found`. The directory needs a `Chart.yaml` or `kustomization.yaml`; it then wins over one of the same name in the working directory or in a repository the file does not list. A chart whose repository is listed in `repositories:` is resolved as before (#2998)
- An HTTP remote file whose download fails partway is no longer left in the cache; the next run used to take the truncated file as complete
- A non-2xx response to the `GET` of an HTTP remote file (e.g. `429 Too Many Requests` after a successful `HEAD`) now fails the command instead of being cached and used as the file's content on this and later runs
- The `missingFileHandler` set at the top of a helmfile now also applies to the `secrets` files of releases, and to their `values` and `secrets` in `helmfile build --embed-values`. With `missingFileHandler: Warn`, a missing values file was skipped but a missing secrets file failed the command (#3020)
- Fix `--state-values-set` dropping values set by `--state-values-set-string` in the same list (#3012)
- Fix the shared OCI chart cache serving the wrong chart. Two helmfiles or environments that use the same repository name for different registries, or a version pinned to a new digest, got the chart that was cached first. Charts cached under the old path are downloaded once more; `helmfile cache cleanup` removes them (#3019)
- `helmfile sync` and `helmfile apply` now honor `--enforce-needs-are-installed`: they fail, before installing, upgrading or deleting any release of the file, when a selected release to install needs one marked `installed: false`. They used to accept the option and ignore it (#3006)
- `helmfile destroy` now deletes a release only once when it is defined several times and a selector picks one of the definitions (#3014)
- `helmfile destroy`, `test` and `status` now run the `cleanup` hooks of the releases they processed. `test` and `status` never ran them, and `destroy` only for releases that are not installed (#3022)
- Fix relative paths declared in a base helmfile (`environments` `values` and `secrets`; releases `values`, `secrets`, `chart`, `jsonPatches`, `strategicMergePatches` and `transformers`; `set` and `setString` `file`; `dependencies` `chart`; `templates`; the top-level `values`; the `helmfiles` path) being resolved from the directory of the helmfile that includes the base. They now resolve from the base's own directory, so a base pulled into a subdirectory or a remote base finds its files. Releases that set `valuesPathPrefix` keep the previous behavior (#2921, fixes #1784)
- Fix go-getter remote sources without an `@` selector, e.g. `git::https://git.company.org/helmfiles/global/azure.yaml?ref=master`, failing to download because the host and the path were joined without a `/` (#2973)
- Fix `set:` and `setString:` entries with an explicit empty `value: ""`, and `setTemplate` values that render to an empty string, being silently skipped: they are passed to helm as `--set key=` / `--set-string key=`, so the key is set to an empty string instead of keeping the chart default. `write-values --output-values` and `build` likewise emit them. An omitted or null `value:` is still ignored (#3009)
- Fix the `exec` and `envExec` template functions failing with `broken pipe` when the command exits without reading all of its piped input (more than 64 KiB), even when the command succeeded, and hiding the command's own error when it failed or was not found (#2997)
- Fix two `s3::` values or state files without an `@` selector that share a directory not being usable together: only the first object was downloaded and the others were reported as missing, or silently skipped under a `missingFileHandler`, because the shared cache directory was mistaken for a cache hit. Every referenced object is now downloaded and cached on its own. An object that does not exist in the bucket now fails with the S3 error, as the first one always did; it could previously be skipped by accident (#3007)
- Fix a release without an exact version getting the version of another repository's chart of the same name from `helmfile.lock`, e.g. `oci/a/app` and `oci/b/app`, which are both recorded as `app`. The entry of the chart's own repository is now used; when the lock file has none, e.g. because the repository URL changed, entries that belong to another release's chart are skipped unless they are locked at exactly the version the release asks for, and the usual `no resolved dependency found …` error is reported (#3003)
- Fix `helmfile sync` and `helmfile apply` hanging until interrupted when a release with `updateStrategy: reinstallIfForbidden` failed to uninstall, or its `preuninstall`/`postuninstall` hook failed: the run's result mutex was never released, so every later release blocked forever. The remaining releases are now processed and the failure is reported (#3002)
- Fix `directory … not found` for a local chart that has an aliased `file://` dependency and a `Chart.lock` when its release uses `jsonPatches`, `forceNamespace` or anything else handled by chartify. Helm does not write the alias to `Chart.lock`, so the relative path of the locked dependency was left as is and looked up from a temporary directory (#3013)

### Dependencies

- Update helm-diff to v3.15.16
- Bump github.com/helmfile/vals from 0.51.1 to 0.52.0

### Fixed

- A sub-helmfile with `inherits: [environments]` now applies the parent environment's `kubeContext` to its releases; they used to ignore it. The sub-helmfile's own `kubeContext` for that environment still wins, as its values do. For the same reason, in a multi-document helmfile `.Environment.KubeContext` now renders the later document's `kubeContext`, the one helm already received, instead of the first document's (#2928)
- Fix the value of a space-separated flag passed with `--args` or `helmDefaults.args`, such as `--repository-config /path/repositories.yaml` or `-n default`, being dropped from the `helm dependency build` and `helm dependency update` calls made for local charts while the flag itself was kept. That ran e.g. `helm dependency build <chart> --repository-config`, which fails with `flag needs an argument`, or let the flag silently take the next flag as its value (`--kube-context --debug`). A value now stays with its flag: kept when the flag is kept, dropped with it otherwise (#2980)
- Fix `--plain-http`, `--insecure-skip-tls-verify` and `--qps` being silently dropped from the `helm dependency build` / `helm dependency update` calls made for local charts, which made building a chart whose dependencies live in a plain-HTTP or self-signed OCI registry fail. The supported-flag list is derived from helm's Go struct field names, and fields with an acronym such as `PlainHTTP` were mangled into `--plain-h-t-t-p`; the global `--kube-tls-server-name` and `--kube-insecure-skip-tls-verify` flags were affected as well (#2981)
- Fix an absolute local chart path in a release's `dependencies` (`chart: /abs/path/to/chart`) being joined onto the helmfile's directory, which made chartify fail with `no helm list entry found for repository ""`. An absolute path is now kept as written, as documented in Paths Overview; a relative one still resolves from the helmfile's directory (#2994)
- Fix `helmfile test` failing with `unknown flag: --plain-http` or `unknown flag: --insecure-skip-tls-verify` when a release, its chart repository or `helmDefaults` sets `plainHttp` or `insecureSkipTLSVerify`: those chart download flags were passed to `helm test`, which takes a release name and downloads no chart (#2996)

## [1.4.1] - 2026-03-03

### Fixed

- Fix `--kubeconfig` not being passed to chartify's helm template call (#2449)
- Fix kubedog rate limiter configuration to prevent context cancellation (#2446)

## [1.4.0] - 2026-03-02

### Added

- Add kubedog integration with unified resource handling for deployment monitoring (#2383)
- Add IP Network to supported HCL functions (#2426)

### Fixed

- Fix local chart with external dependencies error when repos are configured (#2433)
- Fix values path resolution by using absolute baseDir in sequential helmfiles (#2425)

### Dependencies

- Update helm-diff to v3.15.1
- Bump k8s.io/client-go from 0.35.1 to 0.35.2
- Bump k8s.io/apimachinery from 0.35.1 to 0.35.2
- Bump go.opentelemetry.io/otel/sdk from 1.39.0 to 1.40.0
- Bump github.com/aws/aws-sdk-go-v2/service/s3 from 1.96.1 to 1.96.2
- Bump github.com/helmfile/vals from 0.43.5 to 0.43.6
- Bump github.com/cloudflare/circl from 1.6.1 to 1.6.3 (security)

## [1.3.2] - 2026-02-25

### Added

- Add HCL values override support (#2402)

### Fixed

- Fix `--skip-refresh` only passed to `helm dep build` when `helm repo update` was run (#2419)
- Fix `helm repo update` being skipped when only OCI repos are configured (#2420)
- Fix `helmDefaults.skipRefresh` being ignored in `runHelmDepBuilds` (#2415)

### Dependencies

- Bump github.com/aws/aws-sdk-go-v2/config from 1.32.9 to 1.32.10
- Bump github.com/aws/aws-sdk-go-v2/service/s3 from 1.96.0 to 1.96.1
- Bump github.com/zclconf/go-cty from 1.17.0 to 1.18.0

## [1.3.1] - 2026-02-22

### Fixed

- Fix relative path resolution in sequential helmfiles by eliminating `os.Chdir` (#2410)
- Fix `helmBinary` setting being ignored in multi-document YAML files (#2414)
- Fix support for XDG-style multiple paths in `HELM_PLUGINS` (#2412)

_Generated by [Changesmith](https://changesmith.dev)_
