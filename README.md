# hilo

hilo builds and deploys Helm releases from hierarchical configuration data.

You keep values in a hierarchy of YAML files: defaults, then environment, region, namespace and application. hilo does the rest:
- looks up the keys your chart sources reference;
- decrypts inline secrets;
- renders the chart with the embedded Helm 4 SDK;
- installs the result as an ordinary Helm release, on one target or across many in parallel.

It also covers the work around a deploy: deployment targets and their credentials, secret encryption, linting, env files, and day-2 operations.

hilo is a single static binary. It needs no Helm CLI, kubectl, cloud CLI or scripting runtime. Every path, hierarchy level and naming convention comes from your configuration; hilo has none built in.

> Status: design phase. Nothing is released yet.

## Documentation

- [Architecture](docs/ARCHITECTURE.md): concepts, configuration, lookup semantics, commands, plugins and code layout.
- [Decisions](docs/DECISIONS.md): the design decisions and why they were made.

## License

Apache License 2.0. See [LICENSE](LICENSE).
