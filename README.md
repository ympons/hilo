# hilo

hilo builds and deploys Helm releases from hierarchical configuration data.

You keep values in a hierarchy of YAML files: defaults, then environment, region, namespace and application. hilo does the rest:
- looks up the keys your chart sources reference;
- decrypts inline secrets;
- renders the chart with the embedded Helm 4 SDK;
- installs the result as an ordinary Helm release, on one target or across many in parallel.

It also covers the work around a deploy: deployment targets and their credentials, secret encryption, linting, env files, and day-2 operations.

hilo is a single static binary. It needs no Helm CLI, kubectl, cloud CLI or scripting runtime. Every path, hierarchy level and naming convention comes from your configuration; hilo has none built in.

> Status: pre-release. Command names, flags and the configuration format may still change before 1.0.

## Getting started

Build from source with Go (the version is pinned in `mise.toml`):

```sh
go install github.com/ympons/hilo/cmd/hilo@latest
```

[`examples/basic`](examples/basic) is a small, complete project to try commands on. `hilo schema` prints the JSON Schema of `hilo.yaml` for editor completion.

## Documentation

- [Architecture](docs/ARCHITECTURE.md): concepts, configuration, lookup semantics, commands, plugins and code layout.
- [Decisions](docs/DECISIONS.md): the design decisions and why they were made.
- [Contributing](CONTRIBUTING.md): development setup and tests.
- [Security](SECURITY.md): how to report a vulnerability.

## License

Apache License 2.0. See [LICENSE](LICENSE).
