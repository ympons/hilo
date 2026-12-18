# Architecture

## What hilo is

hilo turns hierarchical configuration data and chart sources into Helm releases. It does five things:

1. Looks up the keys a chart references in a hierarchy of YAML files, selected by facts such as environment, namespace and application.
2. Decrypts inline secrets.
3. Substitutes the values into the chart sources, renders them with the Helm 4 Go SDK, and packages the result as a chart.
4. Installs or upgrades that chart as a standard Helm release, on one target or on many in parallel.
5. Provides the commands that go with deploying: targets and credentials, secrets, lint, env files, and day-2 operations.

hilo is one static Go binary. It never calls the Helm CLI, kubectl, a cloud CLI or a scripting runtime. All organization-specific behavior comes from configuration and plugins.

Non-goals:

- hilo is not a Helm plugin. It does read Helm's standard environment variables and writes standard releases (see [D3](DECISIONS.md#d3-not-a-helm-plugin)).
- It is not a new template language. Chart sources stay Helm templates.
- It is not a secrets store or a continuous-delivery controller. It runs when you invoke it.

## Pipeline

```
facts ──► hierarchy ──► lookup (first | deep) ◄── decrypt + interpolate per level
                              │
chart sources + shared ──► scan placeholders ──► substitute %{…}
templates                                              │
                                                       ▼
                         render with Helm SDK (values = {valuesKey: looked-up values})
                                                       │
                         drop empty documents ──► post-render hooks
                                                       │
                         chart = Chart.yaml + pre-rendered manifests
                                                       │
                         ┌─────────────────────────────┴─────────────┐
                         ▼                                           ▼
                   package (.tgz)                      install or upgrade release(s)
```

`render`, `package` and `deploy` share this pipeline. Each command stops at a different point.

## Concepts

| Term | Meaning |
|---|---|
| Config repo | Directory with `hilo.yaml`, the data tree, chart sources, shared templates and, optionally, a targets file. |
| Fact | A named string known before any lookup. Facts select hierarchy levels and fill `%{name}` in data. Some facts are built in, others are derived in configuration. |
| Hierarchy | Ordered list of data file paths, most specific first, with `%{fact}` placeholders. |
| Key | A top-level key in data files, such as `db::host`. Keys are looked up across the hierarchy. |
| Lookup strategy | How the hierarchy answers a key: `first` returns the most specific value; `deep` merges maps across levels. |
| Placeholder | A reference to a key in chart sources, written `%{key}` or `.Values.<valuesKey>.key`. |
| Override | A `-x key=value` pair. It shadows facts and data for this run. |
| Target | A named deployment destination: environment, namespace, cluster, role and free-form variables. Targets are read from a targets file. |
| Unit | One app deployed to one namespace of one target. A fan-out is a set of units. |
| Plugin | An external executable that adds a command, a secrets scheme or a hook. |

## Configuration

### Discovery and precedence

hilo uses the first project configuration it finds:

1. `--config FILE`.
2. `HILO_CONFIG`.
3. The nearest `hilo.yaml`, searching from the working directory up.
4. The `root` directory named in the user configuration, `$XDG_CONFIG_HOME/hilo/config.yaml` (default `~/.config/hilo/config.yaml`).

`version` and `completion` need no project configuration.

Values are taken in this order, highest first: flags, environment variables, `hilo.yaml`, built-in defaults. hilo reads these environment variables:

- its own: `HILO_CONFIG`, `HILO_LOG_LEVEL`, `HILO_LOG_FORMAT`, `NO_COLOR`;
- Helm's: `KUBECONFIG`, `HELM_KUBECONTEXT`, `HELM_NAMESPACE`, `HELM_DRIVER`;
- the AWS SDK's standard variables.

Paths in `hilo.yaml` are relative to the file. Decoding is strict, so an unknown field is an error. `apiVersion: hilo/v1` is required. The JSON Schema in `schema/hilo.schema.json` is generated from the Go types, so the two always agree.

### Example

```yaml
apiVersion: hilo/v1

paths:
  data: data/config
  charts: data/charts
  templates: data/templates

facts:
  - name: region
    value: "%{namespace}"
    match: '^([^-]+(?:-[^-]+){0,2})'

hierarchy:
  - "env/%{environment}/%{namespace}/%{app}"
  - "env/%{environment}/%{namespace}/_default"
  - "env/%{environment}/_default"
  - "app/%{app}"
  - "_default/_global"

lookup:
  default: first
  rules:
    - match: '^template::'
      strategy: deep
      mergeHashArrays: true

secrets:
  default: KMS
  kms:
    key: alias/acme-config
    region: "%{region}"

chart:
  name: "%{chart}-%{environment}"
  version: "%{time:2006.0102.150405}"

render:
  valuesKey: config
  releaseName: "%{namespace}-%{chart}"

release:
  createNamespace: true
  apply: client

deploy:
  image:
    key: image
    deployment: "%{app}"
    fallback: "%{env:REGISTRY}/%{app}:latest"

targets:
  file: data/targets.yaml
  key: targets
  fields: {cluster: cluster_name, role: role_arn}
  protect: {environment: [production]}
  groups:
    staging: ["stg-*"]
  branches:
    - match: '^main$'
      group: staging
    - match: '^sandbox/([a-z]+)'
      targets: ["sbx-%{match:1}"]
  export:
    AWS_REGION: "%{region}"
    CLUSTER_NAME: "%{cluster}"

plugins:
  - name: pkcs7
    source: https://example.com/hilo-pkcs7_1.0.0_%{os}_%{arch}.tar.gz
    sha256:
      linux/amd64: "…"
      darwin/arm64: "…"
```

### Config templates

Some configuration strings are templates. Each one is evaluated against a context:

| Form | Value |
|---|---|
| `%{name}` | A fact. In target-scoped settings, a target field instead: `targets.export`, `targets.sessionName`, `secrets.kms.region`, `secrets.kms.role` and `ops.health.url`. |
| `%{env:NAME}` | An environment variable. It is an error if the variable is unset. |
| `%{time:LAYOUT}` | Build time in UTC, formatted with a Go time layout. `SOURCE_DATE_EPOCH` fixes the build time. |
| `%{match:N}` | Capture group N of a branch rule's `match`. |
| `%{os}`, `%{arch}` | Platform, in plugin sources only. |

The `hierarchy` entries take `%{fact}` only.

## Facts

Built-in facts come from flags or from the selected target:

| Fact | Flag | Source when not given |
|---|---|---|
| `app` | `-a` | required by `render`, `package`, `deploy`, `env`, `lookup` |
| `chart` | `-c` | `app` |
| `environment` | `-e` | the target's `environment` |
| `namespace` | `-n` | the target's `namespace`, then `HELM_NAMESPACE` |
| `version` | `--app-version` | empty |

Derived facts are listed under `facts:` and evaluated in order. An entry can reference built-in facts and earlier entries. If `match` is set, the fact is the regex's first capture group of `value`; if it doesn't match, the fact is `value` unchanged. `--fact name=value` sets a derived fact directly.

Fact values must match `^[A-Za-z0-9._-]*$` and must not be `.` or `..`. Every interpolated hierarchy path is also checked to stay inside `paths.data`.

## Data lookup

The data format is compatible with Hiera 3 YAML data and hiera-eyaml encrypted values, so existing data trees work unchanged. The rules below are normative. Expected results in the compatibility tests were recorded from Hiera 3.12, hiera-eyaml 3.4 and deep_merge 1.2.2.

### Files

- Each hierarchy entry is interpolated with facts and suffixed with `.yaml` under `paths.data`.
- An entry that references an empty or unknown fact is skipped. So is a missing file.
- Each file is read once per run.
- Files are YAML 1.2 (see [D7](DECISIONS.md#d7-yaml-12-for-data)). A file must be empty or a mapping. Duplicate keys are an error. Non-string keys become strings.

### Strategy

The first rule in `lookup.rules` whose `match` regex matches the key decides the strategy; with no match, `lookup.default` applies (default `first`). Unknown strategies are a configuration error. Lookups made from interpolation functions always use `first`. `lookup --strategy` overrides the strategy for one run.

**first.** Levels are searched from most to least specific. The first file whose top-level mapping contains the key supplies the value. An explicit `null` counts as found, so it shadows less specific levels. A key that no level contains is *not found*, which is different from `null`.

**deep.** The value is collected from every level that has the key. Each one must be a map, otherwise it is an error that names the file. The result starts as the most specific map. Then each less specific map `dst` is folded in with `merge(src = result, dst)`:

1. `src` is null → `dst`.
2. `src` is a map and `dst` is a map → for each key `k` of `src`:
   - if `dst[k]` is absent, null or false, `dst[k] = merge(src[k], copy(src[k]))`;
   - otherwise `dst[k] = merge(src[k], dst[k])`.

   Keys only in `dst` are kept.
3. `src` is a list and `dst` is a list:
   - with `mergeHashArrays`, when both lists hold only maps, merge element `i` as `merge(src[i] or {}, dst[i])`, then append the elements of `src` beyond the length of `dst`;
   - otherwise take the union: `dst` elements, then `src` elements, keeping only the first occurrence of each value (deep equality).
4. Any other combination → `src`.

The self-merge in rule 2 removes duplicate list elements under keys that only the more specific side has. Lists that only the less specific side has keep their duplicates.

**shallowOverlay.** A `deep` rule can set `shallowOverlay: true`. The levels are then also merged shallowly: for each top-level key of the value, the most specific level that has it wins. The deep result is folded into that shallow result with `merge(src = shallow, dst = deep)`. This is the result Hiera 3 returns when an encrypted backend and a plain backend read the same files (see [D4](DECISIONS.md#d4-hiera-3-data-model-implemented-natively)), except that hilo decrypts every value.

### Decryption and interpolation

As in Hiera, each level's value is decrypted, then interpolated, then merged.

**Decryption.** In every string, each `ENC[SCHEME,payload]` token (regex `ENC\[(\w+,)?([a-zA-Z0-9+/ =\n]+?)\]`) is replaced by its plaintext:
- Whitespace inside the payload is removed, which allows YAML folded blocks.
- A token without a scheme uses `secrets.default`.
- A string can hold several tokens and surrounding text. After every token in it is replaced, one trailing line break is removed from the whole string.
- Each token is decrypted only when a lookup reaches it, and at most once per run.

**Interpolation.** It applies to strings and map keys. The pattern is `%\{([^}]*)\}`, with these forms:

| Form | Result |
|---|---|
| `%{name}`, `%{scope('name')}` | The override or fact named `name`; `""` if neither exists. Names are matched literally, with no dotted traversal. |
| `%{hiera('key')}` | The value of `key` (strategy `first`) as a string; `""` if not found. A map or list is an error. |
| `%{alias('key')}` | The value of `key` with its type kept. The string must contain nothing but this. |
| `%{literal('text')}` | `text`, not interpolated further. `%{literal('%')}` writes a `%`. |
| `%{}`, `%{::}`, `%{''}`, `%{""}` | `""` |

- Arguments are quoted with `'` or `"`.
- Values returned by `hiera`, `scope` and `alias` are themselves interpolated.
- A key that reappears while it is being resolved is an error that names the cycle.
- Decrypted text is interpolated like any other string.

In interpolation and substitution, scalars become strings like this:
- integers in decimal;
- floats always with a decimal point (`1.0`, `0.25`);
- booleans as `true` or `false`;
- null as `""`.

## Chart build

### Sources

- **Chart sources.** Every regular file under `paths.charts/<chart>/`, recursively, sorted by path. Hidden files and directories are skipped, as are paths matching `chart.ignore` globs.
- **Chart metadata.** A root `Chart.yaml`, if present, is the metadata source. Archives (`.tgz`) are an error, because dependencies and libraries are not supported.
- **Shared templates.** Every `*.yaml`, `*.yml` and `*.tpl` file under `paths.templates`, sorted. They are added to every chart.
- **`--file PATTERN`.** Keeps only chart files whose path ends in `/PATTERN` followed by any characters except `/`. Shared templates are always kept.

### Placeholders and values

Chart files and shared templates are scanned for names:

| Reference | Regex (with `K` = `render.valuesKey`) |
|---|---|
| `%{name}` | `%\{([^}]+)\}` |
| `.Values.K.name` | `(?:\.Values)?\.K\.([^}^\s)]+)` |
| `index .Values.K "name"` | `(?:\.Values)?\.K +["']([^"']+)['"]` |

Each distinct name resolves to the first that exists:
1. an override;
2. a fact;
3. a data lookup, with the strategy from the rules.

A name that resolves to nothing becomes `""` with a warning. `--missing=error` turns that warning into an error.

**Substitution.** Each `%{name}` in chart files and shared templates is replaced by the string form of its value, in one pass. Inserted text is not scanned again and is used verbatim. If the value is a map or a list, that is an error.

**Values.** The render values are `{valuesKey: facts ∪ overrides ∪ resolved names}`, with `render.valuesKey` defaulting to `values`. Each `--values FILE` is merged over them as Helm 3 merged user values: user values win, maps merge, a user `null` removes the key, and `null`s in the computed values are kept.

### Render and chart

The chart is built in memory:

- **`Chart.yaml`.** Starts from the defaults below. The source `Chart.yaml` (after substitution) is merged over them, then `version` and `appVersion` are set and `dependencies` is removed.

  | Field | Default |
  |---|---|
  | `apiVersion` | `chart.apiVersion`, default `v2` |
  | `name` | `chart.name`, default `%{chart}` |
  | `description` | `chart.description`, if set |
  | `version` | `chart.version`, default the source `version` (required if neither is set) |
  | `appVersion` | the `version` fact; if that is empty, the chart version |

  `version` must be accepted by the Helm SDK.
- **Templates.** Two files: `chart.sharedFile` (default `hilo-shared.yaml`) concatenates the substituted shared templates, and `chart.outputFile` (default `hilo-output.yaml`) concatenates the substituted chart files. Each piece is prefixed with `---\n` unless its first line already starts with `---`, and followed by a newline.
- **Render.** The Helm SDK renders the chart with release name `render.releaseName` (default: the release name) and the target namespace. Trailing whitespace is trimmed from each manifest. Documents that contain only comments and whitespace are dropped. Then `post-render` hooks run.
- **Result.** The rendered manifests replace both template files, in `chart.outputFile`. The chart passes the SDK's lint. Lint failure is an error.

hilo keeps three Helm 3 rendering behaviors that chart sources depend on: the value merge and the whitespace trimming above, and nested `.Chart` fields reaching templates as plain dictionaries, which Sprig's dict functions accept.

The packaged chart holds pre-rendered manifests, which Helm renders again at install (see [D9](DECISIONS.md#d9-the-packaged-chart-holds-pre-rendered-manifests)). Any `{{` left in the rendered output is therefore evaluated again at install.

`render --stage substituted` prints the substituted chart files, before Helm. `render` (stage `rendered`) prints the final manifests. `package --output-dir DIR` writes `<name>-<version>.tgz`.

## Deploy

```
hilo deploy (-a APP[,APP…] | --all-releases)
            (--target T | --targets T1,T2 | --group G | -n NS[,NS…])
            [--image REF] [--app-version V] [-x k=v] [--values F]
            [--concurrency N] [--skip-unchanged]
            [--dry-run[=client|server]] [--yes] [-o text|json|yaml]
```

### Release options

Every Helm option is set explicitly, so behavior doesn't depend on SDK zero values (see [D10](DECISIONS.md#d10-explicit-release-options)).

| `release.*` | Default | Meaning |
|---|---|---|
| `name` | `%{app}` | Release name. |
| `wait` | `watcher` | `watcher`, `legacy` or `hookOnly`, as in Helm 4. `watcher` needs `list` and `watch` on deployed kinds. |
| `rollbackOnFailure` | `true` | Roll back an upgrade that fails, and uninstall an install that fails. |
| `cleanupOnFail` | `true` | Delete resources created by a failed upgrade. |
| `timeout` | `10m` | Per operation. |
| `historyMax` | `10` | Same default as the Helm CLI. |
| `createNamespace` | `false` | Same default as Helm. |
| `apply` | `auto` | `auto` (Helm 4: server-side for installs; upgrades keep the release's current method), `server` or `client`. |

Releases are labeled `hilo.app`, `hilo.chart` and `hilo.environment` in Helm's release storage. hilo applies release content with the field manager `helm`, the Helm CLI's, so `helm upgrade` and `helm rollback` can take over hilo's releases without field conflicts (see [D19](DECISIONS.md#d19-field-managers-helm-for-releases-hilo-for-day-2-changes)).

### Image

When `deploy.image` is set, the override `deploy.image.key` gets the first of:
1. `--image`;
2. the first container image of Deployment `deploy.image.deployment` in the unit's namespace;
3. `deploy.image.fallback`.

### Units and fan-out

A deploy expands into units:
- apps × targets (or namespaces of the current cluster);
- with `--all-releases`, every release found in each namespace. A release's app and chart come from its `hilo.*` labels, falling back to the release name.

Each unit runs these steps:
1. Build the chart. The chart must pass the SDK's lint.
2. With `--skip-unchanged`, skip the unit when the release's last revision is deployed and its `appVersion` equals the new one. A missing release, or one whose last revision failed or is pending, is deployed.
3. When the upgrade would apply server-side, fail the unit if the release's HPAs or Services carry `ops scale` or `ops maintenance` changes (see [D20](DECISIONS.md#d20-refuse-server-side-upgrades-over-day-2-changes)).
4. Run `pre-deploy` hooks; a non-zero exit fails the unit.
5. Install or upgrade.
6. Run `post-deploy` hooks; a failure is logged but doesn't change the unit's result.

Fan-out rules:
- Up to `--concurrency` units run at once (default 1).
- After the first failure, no new units start. Units already running finish.
- Each unit's output is buffered and printed on stderr as one block, headed `APP → TARGET/NAMESPACE` (`APP → NAMESPACE` without a target), when the unit ends.
- A summary on stderr lists every unit as deployed, unchanged, dry-run, failed or not started. With `-o json` or `-o yaml`, the results go to stdout instead.

A unit on a protected target needs `--yes`. `--dry-run` renders and asks Helm for a dry run (`client` by default) without changing anything.

## Targets and credentials

Targets come from `targets.file`: the list under `targets.key`, with each item's fields renamed by `targets.fields`.

| Field | Use |
|---|---|
| `name` | Required, unique. |
| `environment`, `namespace` | Fill those facts. |
| `region` | Cloud region. |
| `context` | Kubeconfig context to use. |
| `cluster`, `role` | When no `context` is given: EKS cluster and IAM role. |
| other fields | Available as variables in target templates. |

A target is protected when any field listed in `targets.protect` matches one of its glob values.

| Command | Output |
|---|---|
| `target list`, `target show T` | Targets, as text, JSON or YAML. |
| `target env T` | `export NAME=value` lines from `targets.export`, or every field in upper snake case. Values use POSIX shell quoting. |
| `target from-branch [BRANCH]` | Target names from the first matching rule in `targets.branches`; nothing when no rule matches. A rule names a `group` or a list of `targets`. A target it names that doesn't exist is an error. The default branch is the current git branch; `targets.lowercaseBranch` lowercases it before matching. |
| `target credentials T` | AWS `credential_process` JSON after assuming the target's `role`. |
| `target token T` | A `client.authentication.k8s.io/v1` ExecCredential holding an EKS token for the target's cluster. |
| `target kubeconfig T…` | Kubeconfig entries whose users run `hilo target token T`. The context is named `T`; its cluster and user are named `hilo-T`. `--merge` writes them into the active kubeconfig file. |

Kubernetes access is built in memory, from the target (EKS endpoint and CA from `eks:DescribeCluster`, token signed with the role's credentials) or from the kubeconfig context. Base AWS credentials come from the SDK's default chain. In CI that includes web identity (OIDC), so hilo needs no CI-specific code. Assumed-role sessions are named by `targets.sessionName` (default `hilo-%{name}`).

## Secrets

Secret schemes implement one interface:

```go
type Scheme interface {
    Name() string
    Decrypt(ctx context.Context, ciphertext []byte) ([]byte, error)
    Encrypt(ctx context.Context, plaintext []byte) ([]byte, error)
}
```

`KMS` is built in:
- It decrypts the base64 payload with `kms:Decrypt` in `secrets.kms.region`, falling back to the SDK's region.
- It encrypts with `kms:Encrypt` using `secrets.kms.key` or `--key`.
- It assumes `secrets.kms.role` (or `--role`) first, when set.
- When a command runs against a target, `secrets.kms.region` and `secrets.kms.role` are expanded with the target's fields, so each target can decrypt with its own account's key. `secrets … --target T` selects a target the same way.

Other schemes come from `secrets` plugins (see [Plugins](#plugins)).

| Command | Behavior |
|---|---|
| `secrets encrypt` | Reads plaintext from stdin, never from arguments, and prints `ENC[SCHEME,…]`. `--wrap N` splits the token into lines of N characters for a YAML folded block, indenting continuation lines by `--indent` spaces; `ENC[SCHEME,` stays on the first line. |
| `secrets decrypt` | Reads a token from stdin and prints its plaintext. `--file F` prints F with every token decrypted. |
| `secrets rotate [PATH…]` | Re-encrypts every token with the current key. Only the token's bytes change, so formatting and comments are kept. `--dry-run` decrypts and encrypts without writing. |
| `secrets verify [PATH…]` | Checks that every token decrypts and reports `file:line` failures. Never prints plaintext. `--offline` checks only syntax and schemes. |

`rotate` and `verify` default to `paths.data`. Every `secrets` command takes `--target`, `--role` and `--key` to select the KMS placement.

## Lint

`hilo lint [PATH…] [--rules r1,r2]` reports `file:line: rule: message`, as text, JSON or YAML. Rules are enabled in `lint.rules` (default `yaml`). Paths default to `lint.paths`, then `paths.data`. Files under the working directory are shown relative to it.

| Rule | Checks |
|---|---|
| `yaml` | Every YAML file parses as YAML 1.2, the top level is a mapping, and there are no duplicate keys. |
| `yaml11` | Unquoted scalars that YAML 1.1 reads differently from YAML 1.2: `yes/no/on/off/y/n` in any case; numbers with a leading `0` (octal) or with a `8` or `9` after it (text); `0o` octals and exponents without a decimal point (text in 1.1); sexagesimal numbers; numbers with `_` or `,` inside. |
| `fqdn` | In-cluster service names (`name.svc`) are followed by `.<lint.fqdn.clusterDomain>` (default `cluster.local`). |
| `secrets` | Every token parses and names a known scheme. Without `--offline`, every token also decrypts. |
| `placeholders` | For the given apps and targets, every placeholder resolves. |

## Env files, assets and operations

| Command | Behavior |
|---|---|
| `env -a APP …` | Renders the app and prints its ConfigMap `data` in document order. The format is `dotenv` (default), `export` or `json`. When the app renders several ConfigMaps, `--configmap` or `env.configmap` picks one. |
| `assets inject --dir D --map F [--env-file E]` | Replaces literal strings in every file under D with values from E or the environment, in map order and inserted verbatim. A variable the map names that is set nowhere is an error, before any file changes. Files are rewritten atomically and never outside D. `--dry-run` reports what would change. |
| `lookup KEY… [--trace]` | Prints values. With several keys, each value follows its `key:` line, indented. `--trace` lists every level checked and what it contributed, on stderr with redaction. |
| `subst [FILE]` | Substitutes placeholders in FILE or stdin. |
| `ops restart [DEPLOYMENT…]` | Rollout-restarts Deployments in the namespace, filtered by `--selector` or `--group`. |
| `ops health [URL…]` | Sends a GET to each URL and reports 2xx answers as up, anything else as down. Without URLs, it checks one URL per release in the namespace: `ops.health.url` expanded with `%{release}`, `%{host}` (from `ops.health.hosts`, default the release name), `%{namespace}` and the target's fields. Releases matching `ops.health.exclude` are skipped. |
| `ops rollback-stuck [RELEASE…]` | Rolls releases stuck in `pending-*` back to their last deployed revision. The stuck revision stays in history. |
| `ops drain NODE…` | Cordons each node, then evicts its pods through the Eviction API, retrying refusals from PodDisruptionBudgets until `--timeout`. DaemonSet pods are left alone and emptyDir data is discarded. A pod without a controller stops the drain unless `--force` is given. |
| `ops scale GROUP --max-replicas N \| --to-min \| --restore` | Sets the `maxReplicas` of the group's HPAs, or sets it to each HPA's `minReplicas`. The previous value is saved in the annotation `hilo/previous-max-replicas`, and an HPA that already has it is refused until restored. `--restore` puts the value back and removes the annotation. |
| `ops delete GROUP` / `ops restore GROUP` | Deletes the group's workloads. `restore` re-creates the missing ones from their releases' deployed manifests, owned by the release as if Helm had applied them. |
| `ops maintenance on\|off SERVICE` | Points a Service at `ops.maintenance.selector`. The previous selector is saved in the annotation `hilo/previous-selector`, and `off` restores it. `on` refuses a Service that is already in maintenance. |
| `ops apply-configmap -a APP[,APP…]` | Renders each app and applies only its ConfigMaps, owned by the release. `--restart` restarts the app's Deployments afterwards. |

A group (`ops.groups`) is a set of workload kinds plus name `match` and `exclude` regexes. Ops commands that change a protected target need `--yes`.

Ops commands take a target, or `--kubeconfig`, `--kube-context` and `-n`. `--dry-run` sends every change as a server-side dry run, and the output marks each result as a dry run.

Changes that only override a release for a while (restart, scale, maintenance, drain) are applied with the field manager `hilo`. Changes that restore release content (restore, apply-configmap) are applied with the field manager `helm`, the same way the release was last applied: a server-side apply for releases applied server-side, a create or update otherwise. A later deploy then owns them without conflicts (see [D19](DECISIONS.md#d19-field-managers-helm-for-releases-hilo-for-day-2-changes)).

## Plugins

Plugins are external executables (see [D13](DECISIONS.md#d13-subprocess-plugins)). There are three kinds:

| Kind | Invoked as | Contract |
|---|---|---|
| `command` | `hilo NAME args…` | hilo runs the executable with the arguments, the plugin environment and the terminal. Its exit code is hilo's exit code. Names can't shadow built-in commands. |
| `secrets` | Long-lived process per run | JSON Lines over stdin/stdout (see below). It provides the schemes listed in its manifest. |
| `hook` | `exec EVENT`, once per event | `post-render`: manifests on stdin, manifests on stdout. `pre-deploy` and `post-deploy`: an event object on stdin. |

**Manifest.** Each plugin has a `hilo-plugin.yaml`:

```yaml
apiVersion: hilo/v1
name: pkcs7
version: 1.0.0
kind: secrets
protocol: 1
schemes: [PKCS7]
exec: bin/hilo-pkcs7
env: [PKCS7_KEY_DIR]
```

- `name` must equal the name the project declares.
- `description` is optional.
- `schemes` is for `secrets` plugins only. `events` is for `hook` plugins only and lists `post-render`, `pre-deploy` and `post-deploy`.
- A manifest that fails these rules is a configuration error.

**Declaration and install.**
- A project lists its plugins in `hilo.yaml`, either as `source` + `sha256` (per platform) or as `path` inside the config repo.
- `hilo plugin install` downloads each one, checks its sha256 before extracting, and extracts it under `$XDG_DATA_HOME/hilo/plugins/<name>/<sha256>/`.
- Extraction rejects absolute paths, `..`, and links that point outside the plugin directory.
- A declared plugin that isn't installed is an error that gives the install command. hilo never downloads anything during `render` or `deploy`.

**Environment.** A plugin gets only these variables:
- `PATH`, `HOME`, `LANG`, `LC_*`, `TZ`, `TMPDIR`, `TERM` and `NO_COLOR`;
- the variables its manifest lists in `env`; an entry ending in `*` passes every variable with that prefix;
- the following, set by hilo:
  - `HILO_BIN`: path of the running hilo, so a plugin can call `$HILO_BIN lookup …`;
  - `HILO_CONFIG`;
  - `HILO_ROOT`;
  - `HILO_PROTOCOL`;
  - `HILO_LOG_LEVEL`;
  - `HILO_TARGET`: the selected target, as JSON, for hooks that run for a target.

**Secrets protocol, version 1.** One JSON object per line, UTF-8.

```
hilo   → {"type":"hello","protocol":1,"hilo":"1.0.0"}
plugin → {"type":"hello","protocol":1,"schemes":["PKCS7"],"ops":["decrypt","encrypt"]}
hilo   → {"id":"1","op":"decrypt","scheme":"PKCS7","ciphertext":"<base64>"}
plugin → {"id":"1","plaintext":"…"}
plugin → {"id":"2","error":{"code":"denied","message":"…"}}
```

- Responses may arrive in any order; `id` matches each one to its request.
- Each request times out after 30s.
- hilo closes stdin to end the session and kills the process after a grace period.
- The plugin's stderr is logged at debug level, after redaction. A hook's stderr, and the stdout of `pre-deploy` and `post-deploy` hooks, is logged at info level.
- A protocol version mismatch is an error that names both versions.

**Hook events.** `pre-deploy` receives:

```json
{"protocol":1,"event":"pre-deploy","dryRun":false,
 "release":{"name":"api","namespace":"stg-blue","chart":"api-staging","version":"…","appVersion":"…"},
 "target":{"name":"stg-blue","environment":"staging","namespace":"stg-blue"}}
```

`post-deploy` receives the same object plus `status` and `error`.

**Go SDK.** `pkg/pluginsdk` handles the handshake, request loop and environment for plugins written in Go. It is hilo's only public Go API.

## CLI contract

- **Output streams.** stdout carries only the command's result (manifests, values, JSON). Logs, progress and warnings go to stderr. Messages from the Kubernetes client libraries are logged at debug level.
- **Global flags.** `--config`, `-o text|json|yaml` (on data commands), `--log-level`, `--log-format text|json`, `--no-color`. YAML output has the same keys as JSON output.
- **Exit codes.**

  | Code | Meaning |
  |---|---|
  | 0 | Success. |
  | 1 | Failure, or findings: lint errors, `--compare-with` differences, failed health checks. |
  | 2 | Usage or configuration error. |
  | 3 | A multi-unit command finished with at least one unit failed or not started. |

- **Redaction.** Every decrypted plaintext of 4 or more characters is registered with a redactor. Logs, errors, traces, hook stderr and `--compare-with` diffs all pass through it. Only data on stdout (`render`, `lookup`, `secrets decrypt`, `env`) contains plaintext.
- **Stability.** Command names, flags, JSON output, exit codes and the plugin protocol follow semantic versioning from 1.0.

## Security model

- Decrypted values live only in memory. Charts are built and installed in memory; only `package` writes a chart, to the directory it is given.
- Credentials are never written to disk. Kubeconfig entries point at `hilo target token`, and AWS profiles point at `hilo target credentials`.
- Facts are restricted to a safe character set, so hierarchy paths can't leave `paths.data`.
- Plugins are pinned by sha256, get an allowlisted environment, and never run implicitly from a download.
- Changes to protected targets require `--yes`.
- hilo sends no telemetry.

## Code layout

```
cmd/hilo/                main: build the root command, exit with its code
internal/cli/            cobra commands: flags and wiring only
internal/config/         discovery, strict decoding, validation, config templates
internal/facts/          built-in and derived facts
internal/project/        a loaded project: lookup engine, secrets per target, chart builds
internal/yamlx/          ordered YAML 1.2 decoding, duplicate-key and alias checks
internal/hiera/          hierarchy, file cache, strategies, deep merge, interpolation
internal/secrets/        ENC tokens, scheme registry, encrypt/decrypt/rotate/verify
internal/secrets/kms/    built-in KMS scheme
internal/subst/          placeholder scanning and substitution
internal/chart/          source collection, Chart.yaml, render, package (Helm SDK)
internal/deploy/         units, fan-out scheduler, image selection, releases
internal/target/         targets file, branch rules, exports, credentials
internal/cloud/aws/      STS, KMS and EKS clients, EKS tokens
internal/kube/           REST config from target or kubeconfig, clients
internal/ops/            day-2 commands
internal/envfile/        env output formats
internal/assets/         asset injection
internal/lint/           lint rules
internal/plugin/         manifests, install, verification, processes, protocol
internal/output/         stdout/stderr writers, JSON, redaction, grouped output
internal/version/        build information
pkg/pluginsdk/           public helpers for plugin authors
schema/                  hilo.schema.json, generated from internal/config
test/harness/            builds hilo and test plugins, shared testscript commands
test/e2e/                testscript scenarios against the built binary
test/integration/        deploy and ops against a kind cluster, with Helm CLI interop
test/compat/             lookup results recorded from Hiera, replayed and compared live
test/plugins/            plugins used by the tests
test/fixtures/           synthetic config repos
examples/                a complete example config repo
```

Dependencies point one way: `cli` → feature packages (`chart`, `deploy`, `target`, `ops`, `lint`, …) → core (`config`, `facts`, `hiera`, `secrets`, `output`).
- `hiera`, `facts` and `subst` import neither the Helm SDK nor any cloud SDK. They are tested with in-memory data and fake schemes.
- Cloud and Kubernetes access go through interfaces declared where they are used.

## Testing and releases

**Tests**
- Unit tests sit next to the code.
- Lookup semantics have table tests whose expectations were recorded from the reference implementation. The recorder is not part of the build.
- Interpolation and ENC token parsing are fuzz-tested.
- `test/e2e` drives the binary with testscript.
- `test/integration` deploys to a kind cluster in CI, and checks that Helm 3 and Helm 4 CLIs can list, read and roll back hilo's releases.
- `test/compat` replays recorded Hiera results; `make compat-live` compares random data trees with Ruby Hiera directly.

**Releases**
- Built with goreleaser as static binaries (`CGO_ENABLED=0`) for linux/amd64, linux/arm64 and darwin/arm64, plus a container image for both linux platforms.
- Checksums are signed keylessly with cosign.
- Each release ships an SBOM and build provenance.
- `hilo version` prints the version, commit, build date, Go version, Helm SDK version and plugin protocol version.
