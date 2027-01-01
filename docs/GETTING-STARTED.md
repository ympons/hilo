# Getting started

This guide takes about 15 minutes. You will:

1. install hilo;
2. learn its few concepts on the example project in [`examples/basic`](../examples/basic);
3. look up values and render manifests, with no cluster;
4. deploy the example to a local Kubernetes cluster;
5. create a project of your own.

## 1. Install

Pick one:

- **Release binary.** Download the archive for your platform from the [releases page](https://github.com/ympons/hilo/releases), such as `hilo_0.1.0_linux_amd64.tar.gz` (also `linux_arm64` and `darwin_arm64`), extract it, and put `hilo` on your `PATH`.
- **Container image.** `ghcr.io/ympons/hilo:0.1.0`, or `latest`, for `linux/amd64` and `linux/arm64`. It holds only the `hilo` binary, with no shell, so it can't serve as a CI job image. To add hilo to your own image, such as a CI image, copy the binary, pinned by digest; Docker picks the platform that matches the build:

  ```dockerfile
  COPY --from=ghcr.io/ympons/hilo:0.1.0@sha256:<digest> /usr/local/bin/hilo /usr/local/bin/hilo
  ```

  `docker buildx imagetools inspect ghcr.io/ympons/hilo:0.1.0` prints the digest. For a one-off command, mount your project: `docker run --rm -v "$PWD:/work" -w /work ghcr.io/ympons/hilo:0.1.0 lint`.
- **Go.** With Go 1.27.5 or later: `go install github.com/ympons/hilo/cmd/hilo@latest`.

Check the install:

```console
$ hilo version
hilo v0.1.0
commit:          …
built:           …
go:              go1.27.5
helm sdk:        v4.3.3
plugin protocol: 1
platform:        darwin/arm64
```

The release workflow signs each release's `checksums.txt` with [cosign](https://github.com/sigstore/cosign). To verify an archive before you use it:

```sh
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/ympons/hilo/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --ignore-missing -c checksums.txt
```

Each archive and the image also have a build provenance attestation, which GitHub stores; for the image it is the only signature. The [GitHub CLI](https://cli.github.com) checks it:

```sh
id='^https://github.com/ympons/hilo/\.github/workflows/release\.yml@refs/tags/v'
gh attestation verify hilo_0.1.0_linux_amd64.tar.gz -R ympons/hilo --cert-identity-regex "$id"
gh attestation verify oci://ghcr.io/ympons/hilo:0.1.0 -R ympons/hilo --cert-identity-regex "$id"
```

Without the GitHub CLI, fetch the image's attestation and check it with cosign:

```sh
digest=$(docker buildx imagetools inspect ghcr.io/ympons/hilo:0.1.0 --format '{{.Manifest.Digest}}')
curl -fsSL "https://api.github.com/repos/ympons/hilo/attestations/$digest" | jq '.attestations[0].bundle' > hilo.sigstore.json
cosign verify-blob-attestation --bundle hilo.sigstore.json --type slsaprovenance1 \
  --digest "${digest#sha256:}" --digestAlg sha256 \
  --certificate-identity-regexp '^https://github.com/ympons/hilo/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

For shell completion, add `source <(hilo completion zsh)` (or `bash`, `fish`) to your shell profile.

## 2. Concepts

A hilo **project** is a directory with a `hilo.yaml`. It holds three kinds of input:

| Input | What it is | In the example |
|---|---|---|
| **Data** | YAML files of settings, arranged in a **hierarchy** from most specific to least specific. | `data/` |
| **Chart sources** | Ordinary Helm templates, one directory per application. They reference settings by name. | `charts/web/` |
| **Targets** | Named places to deploy: an environment, a namespace and, for remote clusters, how to reach them. | `targets.yaml` |

When you run a command for an application (`-a web`) on a target (`-t stg-us`), hilo:

```mermaid
%%{init: {"flowchart": {"wrappingWidth": 320}}}%%
flowchart LR
  T["target <b>stg-us</b><br/>+ app <b>web</b>"] --> F["<b>facts</b><br/>app = web<br/>environment = staging<br/>namespace = us-east-1-stg<br/>region = us-east-1"]
  F --> H["<b>hierarchy</b><br/>picks the data files<br/>that apply"]
  H --> V["<b>values</b><br/>each referenced name,<br/>looked up in those files"]
  V --> C["<b>chart</b><br/>sources rendered<br/>with the values"]
  C --> R["<b>Helm release</b><br/>installed or upgraded"]
```

- **Facts** are named strings known up front: `app`, `chart`, `environment`, `namespace`, `version`, plus any you derive in `hilo.yaml` (the example derives `region` from the namespace).
- **The hierarchy** is a list of file paths with `%{fact}` placeholders. Filled in with the facts, it names the files that apply to this app on this target, most specific first. Missing files are skipped.
- **A lookup** finds a key in those files. By default the most specific file that has the key wins. Keys can also be merged across files.
- **Chart sources** reference keys as `%{key}`, substituted as text, or as `.Values.config.key` in Helm template expressions. hilo looks up every name they reference, renders the chart, and deploys it as a standard Helm release.

## 3. Explore the example project

```sh
git clone https://github.com/ympons/hilo.git
cd hilo/examples/basic
```

```text
examples/basic
├── hilo.yaml                     # project configuration
├── targets.yaml                  # stg-us, stg-eu, prod-us
├── data/                         # the hierarchy
│   ├── _default.yaml             #   defaults for everything
│   ├── app/web.yaml              #   app "web", any environment
│   └── env/
│       ├── staging/_default.yaml #   every app in staging
│       └── production/_default.yaml
├── charts/web/                   # chart sources for app "web"
│   ├── Chart.yaml
│   ├── configmap.yaml
│   ├── deployment.yaml
│   └── service.yaml
└── templates/_helpers.tpl        # shared templates, added to every chart
```

The parts of [`hilo.yaml`](../examples/basic/hilo.yaml) that matter here:

```yaml
paths:
  data: data
  charts: charts
  templates: templates

facts:
  - name: region                  # "us-east-1" from namespace "us-east-1-stg"
    value: "%{namespace}"
    match: '^([a-z]+-[a-z]+-[0-9])'

hierarchy:                        # most specific first
  - "env/%{environment}/%{namespace}/%{app}"
  - "env/%{environment}/%{namespace}/_default"
  - "env/%{environment}/_default"
  - "app/%{app}"
  - "_default"

lookup:
  rules:
    - match: '^template::'        # keys starting with template:: are
      strategy: deep              # merged across every level

render:
  valuesKey: config               # templates read .Values.config.<key>
```

The targets are plain data. `prod-us` is protected because its environment is `production`:

```console
$ hilo target list
NAME     ENVIRONMENT  NAMESPACE       REGION  PROTECTED
stg-us   staging      us-east-1-stg
stg-eu   staging      eu-west-1-stg
prod-us  production   us-east-1-prod          yes
```

## 4. Look up values

For app `web` on target `stg-us`, the hierarchy resolves to these files. Only three of them exist:

```mermaid
%%{init: {"flowchart": {"wrappingWidth": 320}}}%%
flowchart TB
  L1["env/staging/us-east-1-stg/web.yaml"]:::missing
  L2["env/staging/us-east-1-stg/_default.yaml"]:::missing
  L3["env/staging/_default.yaml<br/>log_level: debug<br/>template::env: API_URL"]
  L4["app/web.yaml<br/>port: 80<br/>template::env: APP"]
  L5["_default.yaml<br/>replicas: 1, log_level: info<br/>template::env: LOG_LEVEL, REGION"]
  L1 --> L2 --> L3 --> L4 --> L5
  classDef missing stroke-dasharray: 5 5,color:#888
```

`replicas` comes from the first file that has it. `template::env` matches the `deep` rule, so the maps from all three files are merged:

```console
$ hilo lookup -a web -t stg-us replicas template::env
replicas: 1
template::env:
  LOG_LEVEL: debug
  REGION: us-east-1
  APP: web
  API_URL: http://api.example.svc.cluster.local:8080
```

Production overrides `replicas` and `log_level`:

```console
$ hilo lookup -a web -t prod-us replicas log_level
replicas: 3
log_level: warn
```

`LOG_LEVEL: "%{hiera('log_level')}"` in `_default.yaml` pulled in `log_level` from the most specific level, and `REGION: "%{region}"` pulled in a fact. To see where each value comes from, add `--trace`. It lists every level checked, on stderr:

```console
$ hilo lookup -a web -t stg-us template::env --trace
trace key=template::env level=env/staging/us-east-1-stg/web found=false
trace key=template::env level=env/staging/us-east-1-stg/_default found=false
trace key=template::env level=env/staging/_default found=true value=<map>
trace key=template::env level=app/web found=true value=<map>
…
```

## 5. Render the manifests

`render` prints exactly what `deploy` would install. The example takes its image from the cluster at deploy time, so pass one here with `-x` (an override for this run):

```console
$ hilo render -a web -t stg-us -x image=nginx:1.27-alpine
---
# Source: web-staging/templates/hilo-output.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: web-env
…
data:
  API_URL: "http://api.example.svc.cluster.local:8080"
  APP: "web"
  LOG_LEVEL: "debug"
  REGION: "us-east-1"
---
…
kind: Deployment
…
spec:
  replicas: 1
…
          image: "nginx:1.27-alpine"
…
```

Compare it with the sources in `charts/web/`:
- `deployment.yaml` writes `replicas: %{replicas}` and `image: "%{image}"`, which hilo substitutes as text before Helm runs.
- `configmap.yaml` ranges over `.Values.config "template::env"`, a normal Helm template expression.
- The chart is named `web-staging` because `hilo.yaml` sets `chart.name: "%{chart}-%{environment}"`.

Related commands:

| Command | Shows |
|---|---|
| `hilo render … --stage substituted` | The sources after `%{…}` substitution, before Helm renders them. |
| `hilo env -a web -t stg-us -x image=x` | The app's ConfigMap as a `.env` file, for running the app locally. |
| `hilo package -a web -t stg-us -x image=x -d out/` | The chart as a `.tgz` archive. |
| `hilo lint` | Problems in the data files, with the rules in `lint.rules`: invalid YAML, values that YAML 1.1 parsers read differently, in-cluster service names without the cluster domain, secrets that don't decrypt. |

## 6. Deploy to a local cluster

This step needs Docker and [kind](https://kind.sigs.k8s.io/). Create a cluster; kind makes it your current kubeconfig context:

```sh
kind create cluster --name hilo-demo
```

`stg-us` names no cluster, so hilo deploys to the current context. Deploy `web`, choosing the image:

```console
$ hilo deploy -a web -t stg-us --image nginx:1.27-alpine
--- web → stg-us/us-east-1-stg ---
image ref=nginx:1.27-alpine from=--image
deploying release=web namespace=us-east-1-stg chart=web-staging-1.0.0 appVersion=1.0.0
deployed release=web revision=1 action=install
UNIT                        STATUS       DETAIL
web → stg-us/us-east-1-stg  deployed     release web revision 1
```

The result is an ordinary Helm release, which `helm list -n us-east-1-stg` also shows. To reach the app:

```sh
kubectl -n us-east-1-stg port-forward svc/web 8080:80   # then open http://localhost:8080
```

Try a few more commands:

```console
$ hilo deploy -a web -t stg-us --app-version 1.0.1    # no --image: reuses the running image
image ref=nginx:1.27-alpine from="deployment web"
…
web → stg-us/us-east-1-stg  deployed     release web revision 2

$ hilo deploy -a web -t stg-us --app-version 1.0.1 --skip-unchanged
web → stg-us/us-east-1-stg  unchanged    release web revision 2

$ hilo ops restart -t stg-us
Deployment/web  restart

$ hilo deploy -a web -t prod-us
web → prod-us/us-east-1-prod  failed       target prod-us is protected; pass --yes to deploy to it
```

`hilo deploy -a web --group staging` deploys to every staging target at once, and `--dry-run` shows what would happen without changing anything.

Clean up:

```sh
kind delete cluster --name hilo-demo
```

## 7. Start your own project

A working project needs only a few small files. This one deploys a ConfigMap with a different greeting and replica count per environment:

```text
my-project
├── hilo.yaml
├── targets.yaml
├── data/
│   ├── _default.yaml
│   └── env/prod.yaml
└── charts/hello/configmap.yaml
```

```yaml
# hilo.yaml
apiVersion: hilo/v1

paths:
  data: data
  charts: charts

hierarchy:
  - "env/%{environment}"
  - "_default"

chart:
  version: "0.1.0"

targets:
  file: targets.yaml
```

```yaml
# targets.yaml
targets:
  - name: dev
    environment: dev
    namespace: hello-dev
  - name: prod
    environment: prod
    namespace: hello-prod
```

```yaml
# data/_default.yaml
greeting: Hello
replicas: 1
```

```yaml
# data/env/prod.yaml
replicas: 3
```

```yaml
# charts/hello/configmap.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: hello
data:
  greeting: "%{greeting} from %{environment}"
  replicas: "{{ .Values.values.replicas }}"
```

```console
$ hilo render -a hello -t prod
---
# Source: hello/templates/hilo-output.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: hello
data:
  greeting: "Hello from prod"
  replicas: "3"
```

Without `render.valuesKey`, templates read values under `.Values.values`. Without a `Chart.yaml`, the chart is named after the app, and `chart.version` sets its version.

From there, grow it as you need. Each step links to the reference:

- **Editor completion.** Run `hilo schema > hilo.schema.json` and add `# yaml-language-server: $schema=hilo.schema.json` as the first line of `hilo.yaml`.
- **More levels.** Add facts and hierarchy entries for regions, namespaces or apps ([Facts](ARCHITECTURE.md#facts), [Data lookup](ARCHITECTURE.md#data-lookup)).
- **Secrets.** Set `secrets.default: KMS` and `secrets.kms.key`. Then `printf '%s' 'the-secret' | hilo secrets encrypt` prints an `ENC[KMS,…]` token to paste into any data file. hilo decrypts it when a lookup reaches it. This needs AWS credentials allowed to use the key ([Secrets](ARCHITECTURE.md#secrets)).
- **Remote clusters.** Give a target a kubeconfig `context`, or an EKS `cluster` and IAM `role`. `hilo target kubeconfig T --merge` adds it to your kubeconfig for kubectl ([Targets and credentials](ARCHITECTURE.md#targets-and-credentials)).
- **Protection and groups.** `targets.protect` marks targets that need `--yes`; `targets.groups` names sets of targets ([example](../examples/basic/hilo.yaml)).
- **CI.** Map branches to targets with `targets.branches`, then deploy from the pipeline:

  ```sh
  targets=$(hilo target from-branch "$BRANCH" | paste -sd, -)
  if [ -n "$targets" ]; then
    hilo deploy -a my-app --targets "$targets" --app-version "$COMMIT_SHA" --yes
  fi
  ```

  In CI, hilo gets AWS credentials from the AWS SDK's standard chain, which includes the OIDC web identity tokens that CI providers issue. It needs no stored keys.
- **Plugins.** Add commands, secret schemes or deploy hooks ([Plugins](ARCHITECTURE.md#plugins)).

## Where to go next

- [Architecture](ARCHITECTURE.md): every configuration field, the exact lookup rules, all commands and the plugin protocol.
- [Decisions](DECISIONS.md): why hilo works the way it does.
