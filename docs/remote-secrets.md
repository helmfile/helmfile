# Secrets

helmfile can handle secrets using [helm-secrets](https://github.com/jkroepke/helm-secrets) plugin or using remote secrets storage
(everything that package [vals](https://github.com/helmfile/vals) can handle vault, AWS SSM etc)
This section will describe the second use case.

# Remote secrets

This paragraph will describe how to use remote secrets storage (vault, SSM etc) in helmfile

## Fetching single key

To fetch single key from remote secret storage you can use `fetchSecretValue` template function example below

```yaml
# helmfile.yaml

repositories:
  - name: stable
    url: https://charts.helm.sh/stable
---
environments:
  default:
    values:
      - service:
          password: ref+vault://svc/#pass
          login: ref+vault://svc/#login
releases:
  - name: service
    namespace: default
    labels:
      cluster: services
      secrets: vault
    chart: stable/svc
    version: 0.1.0
    values:
      - service:
          login: {{ .Values.service.login | fetchSecretValue }} # this will resolve ref+vault://svc/#pass and fetch secret from vault
          password: {{ .Values.service.password | fetchSecretValue | quote }}
      # - values/service.yaml.gotmpl   # alternatively
```
## Fetching multiple keys
Alternatively you can use `expandSecretRefs` to fetch a map of secrets
```yaml
# values/service.yaml.gotmpl
service:
{{ .Values.service | expandSecretRefs | toYaml | nindent 2 }}
```

This will produce
```yaml
# values/service.yaml
service:
  login: svc-login # fetched from vault
  password: pass

```


## Authentication

helmfile does not authenticate against the remote secret storage itself: this is left to vals, where each backend reads its own credentials, mostly from environment variables. See the [supported backends](https://github.com/helmfile/vals#supported-backends) of vals for the details of each of them.

With Vault, for instance, the address of the server is read from `VAULT_ADDR`, and the token of the default `token` auth method is looked up in this order:

1. the `VAULT_TOKEN` environment variable
2. the file named by the `VAULT_TOKEN_FILE` environment variable
3. the [token helper](https://developer.hashicorp.com/vault/docs/commands/token-helper) declared in the Vault CLI config file (`~/.vault`, or the file named by `VAULT_CONFIG_PATH`), if any
4. the `~/.vault-token` file

So after a `vault login`, `ref+vault://` references are resolved without exporting anything else, including when a token helper stores the token somewhere else than `~/.vault-token`.

## Secrets in diff output

`secretref+` references in release values (values files, inline values, and
`set`/`set-string` entries) are resolved by helmfile itself before the values
are handed to `helm`. While running `helmfile diff` (and the confirmation diff
printed by `helmfile apply`), `secretref+...` entries are kept unresolved by
default, so secret values never leak into the diff output: helm-diff compares
the literal `secretref+...` string against the value already stored in the
cluster. Plain `ref+...` entries are still resolved.

Note that this may make the diff report changes for releases whose charts
render the referenced secret into non-Secret manifests, even when the release
is otherwise up to date.

Pass `--show-secrets` to `helmfile diff` to restore the previous behavior and
resolve `secretref+...` entries to their secret values in the diff output. This
flag should be used for debug purposes only. See issue #2738.

## Disabling vals

You can disable the built-in vals processing using environment variables:

### Pass-through mode

Set `HELMFILE_DISABLE_VALS=true` to disable internal vals processing. Any `ref+` values will pass through unchanged, allowing you to validate them with a policy tool such as [conftest](https://www.conftest.dev/) before they are resolved:

```bash
HELMFILE_DISABLE_VALS=true helmfile template | conftest test -
```

### Strict mode

Set `HELMFILE_DISABLE_VALS_STRICT=true` to disable vals and error if any `ref+` values are detected. This is useful when you want to prevent users from using vals references:

```bash
HELMFILE_DISABLE_VALS_STRICT=true helmfile sync
# Error: vals is disabled via HELMFILE_DISABLE_VALS_STRICT environment variable
```

Note: If both are set, strict mode takes precedence.

Strict mode detects any `ref+<provider>://` or `secretref+<provider>://` expression, including nested ones in maps and arrays. Plain strings that merely contain the text `ref+` (without a provider scheme) are not vals references and do not trigger the error.

### Validating ref+ expressions with conftest

You can use `HELMFILE_DISABLE_VALS=true` with [conftest](https://www.conftest.dev/) to validate that all `ref+` expressions conform to your security policy before processing them.

Example rego policy (`policy/vals_refs.rego`):

```rego
package main

allowed_refs := {
    "ref+tfstates3://my-terraform-state/networking/eu-west-2/vpc/vpc_id",
    "ref+tfstates3://my-terraform-state/networking/eu-west-2/vpc/private_subnet_ids",
    "ref+tfstates3://my-terraform-state/platform/eu-west-2/eks/cluster_endpoint",
}

deny[msg] {
    value := input[_]
    startswith(value, "ref+tfstates3://")
    not allowed_refs[value]
    msg := sprintf("ref+ expression references an unapproved tfstates3 URI: %s", [value])
}

deny[msg] {
    value := input[_]
    startswith(value, "ref+")
    not startswith(value, "ref+tfstates3://")
    msg := sprintf("only tfstates3 ref+ expressions are permitted, got: %s", [value])
}
```

Run against your rendered values:

```bash
HELMFILE_DISABLE_VALS=true helmfile template | conftest test -
```
