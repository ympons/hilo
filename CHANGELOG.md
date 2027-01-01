# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0] - 2027-01-01

### Added

- Hierarchical lookup compatible with Hiera 3 and hiera-eyaml: deep merge, interpolation, aliases and inline `ENC[...]` secrets.
- Chart builds from substituted sources, rendered and packaged with the embedded Helm 4 SDK.
- `deploy`: install or upgrade releases on one target, a list or a group, in parallel, with image reuse, skip-unchanged, dry runs and rollback on failure.
- Targets with protection, groups, branch rules, exported variables, AWS credentials, EKS tokens and kubeconfig entries.
- Secrets: encrypt, decrypt, rotate and verify, with a built-in KMS scheme chosen per target.
- `lint`, `env`, `assets inject`, `lookup`, `render`, `package` and `schema`.
- Day-2 operations: restart, health, rollback-stuck, drain, scale, delete, restore, maintenance and apply-configmap.
- Plugins over a versioned JSON Lines protocol: commands, secret schemes and hooks, pinned by sha256.

[Unreleased]: https://github.com/ympons/hilo/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/ympons/hilo/releases/tag/v0.1.0
