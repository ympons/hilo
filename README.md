# hilo

hilo builds and deploys Helm releases from hierarchical configuration data.

You keep settings in layered YAML files: global defaults, then per environment, per namespace and per application. Your chart sources reference those settings by name. For each deploy target, hilo:
- looks up every referenced value in the hierarchy;
- decrypts inline secrets;
- renders the chart with the embedded Helm 4 SDK;
- installs or upgrades it as an ordinary Helm release, on one target or across many in parallel.

```mermaid
flowchart LR
  data[("Data hierarchy<br/>YAML files")] --> hilo
  charts[("Chart sources")] --> hilo
  targets[("Targets")] --> hilo
  hilo(["hilo"]) -- "lookup → decrypt →<br/>render → install/upgrade" --> rel["Helm releases<br/>on your clusters"]
```

It also covers the work around a deploy: credentials for each target, secret encryption, linting, env files, and day-2 operations such as restarts, scaling and maintenance mode.

hilo is a single static binary. It needs no Helm CLI, kubectl, cloud CLI or scripting runtime. Every path, hierarchy level and naming convention comes from your configuration; hilo has none built in.

> Status: pre-release. Command names, flags and the configuration format may still change before 1.0.

## Quick start

Install hilo with Go 1.27.5 or later:

```sh
go install github.com/ympons/hilo/cmd/hilo@latest
```

Then try it on the example project. None of these commands need a cluster or cloud credentials:

```sh
git clone https://github.com/ympons/hilo.git
cd hilo/examples/basic

hilo target list                                         # where it can deploy
hilo lookup -a web -t stg-us replicas template::env      # values for app "web" on target "stg-us"
hilo render -a web -t stg-us -x image=nginx:1.27-alpine  # the manifests it would deploy
```

The [getting started guide](docs/GETTING-STARTED.md) walks through the example, deploys it to a local cluster, and shows how to start your own project.

## Documentation

| Document | Read it to |
|---|---|
| [Getting started](docs/GETTING-STARTED.md) | Install hilo, learn the concepts on a working example, deploy it, and set up your own project. |
| [Architecture](docs/ARCHITECTURE.md) | Look up configuration fields, lookup rules, commands, the plugin protocol and how the code is organized. |
| [Decisions](docs/DECISIONS.md) | Understand why hilo works the way it does. |
| [Contributing](CONTRIBUTING.md) | Build, test and change hilo. |
| [Security](SECURITY.md) | Report a vulnerability. |

## License

Apache License 2.0. See [LICENSE](LICENSE).
