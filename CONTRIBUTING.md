# Contributing

Thanks for helping improve hilo. Read [ARCHITECTURE](docs/ARCHITECTURE.md) and [DECISIONS](docs/DECISIONS.md) before larger changes, and open an issue first to agree on the approach.

## Development

The toolchain is pinned in `mise.toml`; `mise install` sets it up.

| Command | What it does |
| --- | --- |
| `make build` | builds `bin/hilo` |
| `make test` | unit, compatibility replay, end-to-end, getting started guide and architecture tests |
| `make race` | the same with the race detector |
| `make lint` | golangci-lint |
| `make integration` | deploys to a throwaway kind cluster (needs Docker, kind and kubectl) |
| `make compat-live` | compares lookups with Ruby Hiera (needs the hiera and hiera-eyaml gems) |
| `make schema` | regenerates `schema/hilo.schema.json` after configuration changes |

## Pull requests

- Keep changes focused, with tests next to the code and a testscript scenario in `test/e2e` for user-visible behavior.
- Keep the docs true. The getting started guide's examples run as tests, and `test/arch` checks the package layers in `docs/ARCHITECTURE.md`.
- Behavior that differs from Hiera or Helm needs an entry in `docs/DECISIONS.md`.
- Fixtures and examples use reserved names only (`example.com`, `acme`, account `000000000000`).
- Commits are signed off under the [Developer Certificate of Origin](https://developercertificate.org/): `git commit -s`.

By contributing you agree that your contributions are licensed under the Apache License 2.0.
