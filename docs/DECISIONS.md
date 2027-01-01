# Decisions

Each record gives the decision, the reasons for it, and what follows from it. All records were accepted on 2026-12-17 unless a record says otherwise. To change a decision, add a new record that supersedes the old one, and mark the old one as superseded.

## D1. One static Go binary

**Decision.** hilo is a single Go binary built with cgo disabled. It contains the data lookup, the secrets handling, and the Helm, Kubernetes and AWS clients.

**Why.** Tools for this job usually need a scripting runtime and its packages, a version manager, and several CLIs (helm, kubectl, a cloud CLI, jq, yq), all at compatible versions. Installs and CI images break whenever one of them drifts. Go has first-party SDKs for Helm, Kubernetes and AWS, and it cross-compiles to static binaries.

**Consequences.**
- The binary is tens of megabytes.
- A security fix in Helm, client-go or the AWS SDK means a new hilo release.

## D2. Embed the Helm 4 SDK

**Decision.** hilo links `helm.sh/helm/v4` to load, render, lint and package charts and to manage releases. It never runs a `helm` executable.

**Why.**
- Helm 3 bug fixes ended on 2026-09-09, and its security fixes end on 2027-02-10.
- Embedding fixes the Helm behavior for each hilo release.
- It returns typed results and errors instead of output to parse.
- It removes a runtime dependency.
- Helm 4 release storage is compatible with Helm 3, so a release can be managed by either.

**Consequences.**
- Helm 4 behavior applies:
  - server-side apply is the default for new installs (configurable, see D10);
  - the `watcher` wait strategy needs `list` and `watch` permissions (`release.wait: legacy` avoids that);
  - `--atomic` is now `rollbackOnFailure`.
- hilo keeps the Helm 3 rendering behaviors that chart sources depend on: how user values merge, trailing whitespace trimmed from each manifest, and nested `.Chart` fields as plain dictionaries. Other sources that render differently under Helm 4 must be fixed in the sources. While Helm 3 tooling still renders the same repo, the fix must work under both versions.
- The SDK names its field manager after the running binary. hilo sets it to `helm` (see D19).
- `k8s.io/api`, `apimachinery`, `cli-runtime` and `client-go` stay on the Kubernetes minor version that the Helm release uses, because the Helm SDK doesn't compile against a newer one. Dependabot ignores their minor updates; a Helm update that needs a newer minor raises them with it.

## D3. Not a Helm plugin

**Decision.** hilo is a standalone command and ships no Helm plugin manifest.

**Why.**
- Helm 4 deprecates the Helm 3 plugin format, which Helm 5 will remove, and verifies plugin archives by default. A plugin would need two manifests and a signing process, and would gain no capability.
- A plugin runs under whatever Helm the user has installed, while hilo embeds its own. Two Helm versions in one command can disagree.
- The only thing a plugin receives from Helm is its environment. hilo reads those variables directly.

**Consequences.**
- Users run `hilo …`, not `helm hilo …`.
- hilo works with Helm through standard artifacts:
  - its releases show up in `helm list`, `history` and `rollback`;
  - `hilo package` writes a standard chart;
  - Helm's environment variables are honored.
- A wrapper script can keep an older command name working.

## D4. Hiera 3 data model, implemented natively

**Decision.** hilo reimplements Hiera 3's YAML hierarchy, lookup, merge and interpolation in Go. It has a single data backend and two strategies:
- `first`;
- `deep`, which has deep_merge's `deeper` semantics, optionally with `mergeHashArrays`.

These Hiera features are not supported, and configuration that uses them is rejected:
- multiple backends;
- the native `array` and `hash` merges;
- Hiera 5 `lookup()`;
- `knockout_prefix` and `sort_merged_arrays`.

**Why.**
- Data trees in Hiera 3 format already exist and must keep working unchanged.
- The Ruby runtime is exactly what hilo removes.
- Implementing only what those trees use keeps the specification small and fully testable.

**Consequences.**
- Setups that list both an encrypted backend and a plain backend over the same files behave in a surprising way under deep merges:
  - the encrypted backend merges shallowly;
  - the plain backend does not decrypt;
  - so some nested values stay encrypted and some lists hold both forms.
- A `deep` rule with `shallowOverlay` reproduces the shape of that result, but hilo still decrypts every value.
- Without `shallowOverlay`, hilo merges once, so its output differs from such setups wherever the shallow merge dropped keys. Review the difference with `render --compare-with` before dropping the option.

## D5. Interpolation scope is facts and overrides

**Decision.** `%{name}` in data resolves only against facts and overrides.

**Why.**
- A scope that grows as keys are looked up makes results depend on lookup order.
- A fixed scope gives the same answer in any order, and it is known before the first lookup.
- Data that needs another key's value uses `%{hiera('key')}`.

**Consequences.** Data that relied on an earlier lookup filling the scope must switch to `hiera()`. The `placeholders` lint rule and `render --compare-with` show where.

## D6. hiera-eyaml token format, KMS built in

**Decision.** Encrypted values are written as `ENC[SCHEME,base64]`.
- The `KMS` scheme (AWS KMS) is built in.
- Any other scheme is a `secrets` plugin.
- As in hiera-eyaml, the plaintext has its trailing line break removed and is then interpolated.

**Why.**
- Existing encrypted data keeps working.
- KMS keeps key material out of the repository and out of hilo.
- Plugins avoid bundling every crypto provider.

**Consequences.**
- A decrypted value that contains `%{` is interpolated. Use `%{literal('%')}` for a literal `%`.
- Decrypting needs credentials allowed to call `kms:Decrypt` on the key.

## D7. YAML 1.2 for data

**Decision.**
- Data, targets and configuration are parsed as YAML 1.2 (core schema).
- Duplicate keys are an error.
- The `yaml11` lint rule flags scalars that a YAML 1.1 parser reads differently.

**Why.**
- Go's maintained YAML library implements YAML 1.2.
- YAML 1.2 drops the `yes`/`no`/`on`/`off` booleans and the implicit octals that surprise people.
- Hiera 3 parses YAML 1.1, so the lint rule catches values whose meaning would change. They can be quoted while both parsers are in use.
- Some parsers resolve duplicate keys silently, keeping the last one. An error is safer.

**Consequences.** An unquoted `no` is the string `"no"` in hilo but `false` under YAML 1.1. Run `hilo lint --rules yaml,yaml11` before moving a data tree to hilo.

## D8. One-pass, verbatim substitution

**Decision.**
- Each `%{name}` in chart sources is replaced once, by the string form of its value, inserted verbatim. Inserted text is not scanned again.
- A map or list in `%{}` is an error.
- A name that doesn't resolve becomes `""` with a warning. `--missing=error` makes that an error.

**Why.**
- Substituting repeatedly until no placeholder is left can loop forever, and it makes the output depend on what the values contain.
- Replacement functions that process escapes corrupt values containing backslashes or `&`.
- The string form of a map is never valid in a template. Structured values belong in `.Values`.

**Consequences.** A value that contains `%{…}` is inserted as is. Interpolation inside data still happens at lookup time.

## D9. The packaged chart holds pre-rendered manifests

**Decision.** hilo renders the chart and packages the rendered manifests as the chart's only template. Helm renders that template again at install.

**Why.**
- The package contains exactly what `hilo render` showed, whatever values Helm sees at install.
- It keeps chart sources written for this two-pass model working. For example, they apply `tpl` to data values in the first pass, and `.Chart` fields there describe the package being built.

**Consequences.**
- Anything that still looks like a template action after the first pass is evaluated a second time.
- `helm get manifest` for the release shows the documents of `hilo render`, each under one more `# Source:` comment that the second render adds.
- Chart dependencies and library archives are not supported.

## D10. Explicit release options

**Decision.** hilo sets every install and upgrade option on the SDK actions explicitly. Its defaults:
- wait with `watcher`;
- roll back on failure;
- clean up on failure;
- a 10-minute timeout;
- keep 10 history entries.

Namespace creation and the apply method follow Helm 4's defaults and are configurable.

**Why.**
- The SDK's zero values differ from the CLI's defaults. For example, a `MaxHistory` of 0 keeps unlimited history, and the zero value doesn't wait.
- Setting every option explicitly puts all of them in one table, and they stay stable across SDK upgrades.
- Unattended deploys need safe defaults: a failed deploy must not leave a half-applied release.

**Consequences.**
- When an SDK upgrade adds an option, someone has to decide its value.
- Tests assert the complete option set.

## D11. One strict, versioned project configuration

**Decision.**
- A project has one `hilo.yaml` with `apiVersion: hilo/v1`. It is decoded strictly and validated against a schema generated from the Go types.
- A per-user configuration only points at a config repo and holds personal preferences.
- hilo has no organization defaults. Paths, hierarchy, naming, targets and conventions are all configuration.

**Why.**
- How a repo deploys can be read in one place.
- Typos fail immediately.
- The schema gives editors completion.
- With no hidden conventions, anyone can use hilo.

**Consequences.** A breaking configuration change introduces `hilo/v2`. hilo keeps reading `hilo/v1` until its next major version.

## D12. Built-in commands for common workflows, plugins for the rest

**Decision.** These are built-in commands, configured generically:
- deploy and fan-out;
- targets and credentials;
- secrets;
- lint;
- env files;
- asset injection;
- common day-2 operations.

Plugins cover what only one organization needs.

**Why.**
- Nearly every team that deploys this way needs these commands.
- They share the lookup, render and Kubernetes code.
- Built-in commands are tested and versioned with hilo.

**Consequences.** Built-in commands carry no organization defaults (D16). Behavior that configuration can't express goes into a plugin, not into a special case in hilo.

## D13. Subprocess plugins

**Decision.**
- Plugins are executables of three kinds: `command`, `secrets` and `hook`.
- Each one has a manifest and is pinned by sha256 in `hilo.yaml`.
- Plugins run with an allowlisted environment.
- `secrets` and `hook` plugins speak a versioned JSON protocol over stdio.
- The built-in KMS scheme implements the same interface as a `secrets` plugin.

**Why.**
- Plugins can be written in any language.
- A crashing plugin can't take hilo down.
- Nothing is loaded into hilo's process.

Alternatives considered and rejected:
- **Go's `plugin` package.** It needs cgo, the exact same toolchain and dependency versions, and doesn't work on every platform.
- **HashiCorp go-plugin.** It adds gRPC and more machinery than a few request types need, and it is Go-centric.
- **WebAssembly.** It has no network or cloud SDK access without host functions.

**Consequences.**
- Each hook event costs a process start.
- The protocol and manifest are public API, versioned semantically.

## D14. No credentials on disk

**Decision.** hilo never writes credentials. Assumed-role credentials and cluster tokens stay in memory. For other tools, hilo acts as an AWS `credential_process` and as a Kubernetes exec credential provider.

**Why.** Static keys in credential files and tokens in kubeconfig files outlive their purpose, and they leak through backups and copies.

**Consequences.** kubectl and AWS tools call hilo whenever a token expires, so hilo must be on their `PATH`.

## D15. Output contract and exit codes

**Decision.**
- stdout carries data and stderr carries logs.
- Data commands support `-o json`.
- Exit codes: 0 success, 1 failure or findings, 2 usage or configuration error, 3 a fan-out finished with failed or unstarted units.
- Decrypted values are redacted everywhere except data written to stdout.

**Why.**
- Scripts and CI need parseable output.
- They also need to tell a bad invocation from a failed deploy, and a failed deploy from a partially failed fan-out.
- Secrets must not reach logs.

**Consequences.** These behaviors are public API, versioned semantically.

## D16. Organization-agnostic by construction

**Decision.**
- The repository holds no organization's names, hosts, accounts, paths or data.
- Fixtures and examples use reserved names (`example.com`, `acme`).
- A CI check scans for organization-specific terms. Its patterns come from CI configuration, not from the repository.

**Why.**
- hilo is meant for anyone.
- An internal name or account ID published in an open repository is hard to take back.
- Keeping the patterns out of the repository avoids publishing the very list the check protects.

**Consequences.** Organization-specific behavior lives in the organization's config repo, its plugins and its CI.

## D17. Signed releases with SBOM and provenance

**Decision.**
- Tagged releases are built in CI with goreleaser: static binaries and a container image.
- Checksums are signed keylessly with cosign.
- The image is verified by its build provenance in GitHub's attestation store. Nothing is written into the registry next to it: ghcr.io has no referrers API, so a registry signature would be a `sha256-…` tag, and ghcr.io shows the most recently created tag as the package's latest version.
- Each release ships an SBOM and build provenance.
- Dependencies are pinned, and CI runs vulnerability scanning and static analysis.

**Why.** hilo runs with deploy credentials, so users must be able to verify what they run.

**Consequences.** Only CI publishes releases.

## D18. Apache License 2.0

**Decision.** hilo is licensed under the Apache License 2.0.

**Why.** It is permissive and grants patents explicitly. Helm and Kubernetes, which hilo links, use the same license.

**Consequences.** Contributions are accepted under the same license.

## D19. Field managers: `helm` for releases, `hilo` for day-2 changes

**Decision.**
- Releases are applied with the field manager `helm`, the one the Helm CLI uses.
- Day-2 changes that override a release for a while (restart, scale, maintenance, drain) use the field manager `hilo`.
- Commands that put release content back (`ops restore`, `ops apply-configmap`) use `helm`, and apply the way the release was last applied: server-side apply for releases applied server-side, create or update otherwise.

**Why.**
- The Helm 4 SDK names its field manager after the running binary. Under server-side apply, fields owned by `hilo` conflict with a later `helm upgrade` or `helm rollback`, so the Helm CLI could no longer manage hilo's releases (D3).
- A create or update by `helm` and an apply by `helm` are still different owners. Restored objects must be owned the way the next deploy will apply them, or that deploy conflicts.
- A separate manager for temporary overrides shows in `managedFields` who changed what.

**Consequences.**
- The Helm 4 CLI can upgrade and roll back hilo's releases, and both Helm 3 and Helm 4 list and read them.
- Day-2 overrides conflict with server-side upgrades (see D20).

## D20. Refuse server-side upgrades over day-2 changes

**Decision.** Before an upgrade that applies server-side, `deploy` checks the release's HPAs and Services for the annotations that `ops scale` and `ops maintenance` leave. If any has one, the unit fails before `pre-deploy` hooks run, with a message naming the objects.

**Why.**
- A server-side apply that touches fields owned by `hilo` fails with a conflict. Helm's rollback after that failure hits the same conflict, so the release is left failed.
- Forcing the apply would silently end a scale-down or a maintenance window.
- Client-side apply (Helm 3's three-way merge) never conflicts: it overwrites the override with the chart's value. That is the existing behavior where releases are applied client-side.

**Consequences.**
- Undo the change (`ops scale --restore`, `ops maintenance off`) before deploying, or set `release.apply: client` to have deploys overwrite it.
- When the deploy credentials can't list HPAs or Services, the check is skipped with a warning.
