# Testing fhirlint

fhirlint sits between the HL7 FHIR Validator and the people and tools that act on its findings. It must not change what the validator decided, except where that is documented, and it must not lose anything on the way: a dropped finding gives false confidence, a wrong one teaches people to ignore the report. This page is the overview of how fhirlint is tested, what each layer protects against and when it runs. How to run each layer locally is in [CONTRIBUTING.md](CONTRIBUTING.md#running-tests).

## Principles

- **Every bug leaves a test behind.** A wrong parse of validator output becomes a stdout or OperationOutcome fixture in `internal/validator/testdata`, per validator version (as in #521). A crash found by fuzzing becomes a seed in `testdata/fuzz/`. A cache-key mistake becomes a row in `TestKeyedOptions_EveryFieldHasBeenConsidered`.
- **The validator is the reference.** fhirlint changes the validator's verdict only where documented: suppressions, the baseline, `--severity`, `--display-issues-are-warnings` and the 2,000-character message cap (#519). Tests cover what fhirlint adds, and that nothing gets lost between the JAR and the report.
- **When unsure, don't drop a finding.** Unknown output lines, unparseable OperationOutcome entries and missing message IDs are kept and reported, not ignored.
- **Pinned, then canary.** CI tests against a pinned validator release and, weekly, against the latest one (#310), so upstream drift shows within a week without blocking pull requests.
- **All platforms count.** Unit tests run on Linux, macOS and Windows; integration tests on Linux and macOS.

## Layers

Grouped by what they check: [findings](#findings), [reports and consistency](#reports-and-consistency), [robustness and performance](#robustness-and-performance), [code health](#code-health), [supply chain and repository security](#supply-chain-and-repository-security), [packages](#packages), [documentation](#documentation), the checks [before each release](#before-each-release) and the [scheduled watches](#scheduled-watches). Layers marked *planned* have an open issue.

### Findings

Whether fhirlint reports the validator's findings, all of them and only those.

| Layer | Protects against | Runs |
|---|---|---|
| Unit tests with faked validator output (`go test -short -race ./...`) | wrong parsing, mapping, filtering or output in fhirlint's own code | every pull request, Linux, macOS and Windows |
| End-to-end runs against a fake validator (#595): `internal/tools/fakejava` stands in for `java`, built by the tests of `cmd`, `pkg/fhirlint` and `internal/validator`; `fhirlint validate` and the subcommands run in-process from flag parsing to exit code, with markers in the input deciding the findings | a broken path between the flags and the exit code that unit tests of single functions miss: formats, suppressions, baselines, the result cache, overrides, `--since`, `--url`, a crashed JAR reported as a pass. It found #597 | every pull request, Linux, macOS and Windows, as part of the unit tests |
| Recorded validator output (#715): real stdout, stderr and OperationOutcome of the pinned validators and two earlier 7.x releases (6.10.4, 7.0.6, 7.0.10 and 7.0.11) for one file, two files, a crash, a snapshot failure, a refused and an unreachable terminology server, and German codes answered without message ids, in `internal/validator/testdata/validator-output`; parsed by the same `readRun` a live run uses and compared with `expected.json`, plus a check per case of what it is for. Single fixtures for older versions sit next to it in `internal/validator/testdata` | a validator release whose OperationOutcome, console lines or message ids fhirlint no longer reads, noticed on every `go test` instead of first in the integration suite or the canary | every pull request, as part of the unit tests; re-recorded by hand with `scripts/record-validator-output.sh <version>` (needs Java and the network) when an integration pin moves |
| Integration tests with the real JAR (`-tags integration`), one pinned validator of each line (6.10.4 and 7.0.11) in [`integration-test.yml`](.github/workflows/integration-test.yml) | a broken JAR invocation, download, Java detection or temp IG bundling (`internal/localig`), none of which the unit tests touch | pull requests that change `internal/validator`, `internal/localig`, `cmd/validate.go`, `go.mod` or `go.sum`; every push to `main`; Linux and macOS |
| Canary: the integration tests against the latest validator, with no JAR cache | an upstream release that breaks fhirlint, noticed within a week instead of at the next pin bump | weekly |
| Registry tests (`-tags registry`): the built-in profile aliases and their dependency closure, resolved as the validator resolves it (#796), the FHIR version table and the R6 sentinel against packages.fhir.org and tx.fhir.org | an alias pointing at a package or version that doesn't exist, or at one whose dependencies no public registry serves, a wrong terminology path | weekly via [`alias-monitor.yml`](.github/workflows/alias-monitor.yml), which opens an issue on failure |
| Corpus false-positive scan ([docs/corpus-scan.md](docs/corpus-scan.md), #577): the built-in lint rules and the reference check over ~13,000 real-world resources (HL7 and IG examples, Synthea), two builds diffed per rule (`scripts/rule-diff.sh`), a precision sample for each new or changed rule, and a must-stay-reported list of true positives | a rule that fires on resources nobody wrote a fixture for, which green unit tests can't show (the first run found 1,281 false reference findings and a `Device.url` taken for a canonical); a false-positive fix that also drops true positives | by hand: every pull request that adds or changes a built-in lint rule or the reference check, and before each release |
| Equivalent routes (`cmd/routes_integration_test.go`, #544): each fixture in `testdata/routes` (JSON, XML, Bundle, a MedicationRequest) through a directory run, stdin, `--cache` cold and warm, `--server` and `pkg/fhirlint` gives the same findings as the one-shot file run | a route that drops or changes a finding, a location, a message ID or a severity while the others don't | with the integration tests |

### Reports and consistency

Whether the output stays readable for the tools that consume it, and the parts that must agree do.

| Layer | Protects against | Runs |
|---|---|---|
| Cache key completeness: `TestKeyedOptions_EveryFieldHasBeenConsidered` | a new option that changes the result but not the `--cache` key, so a stale result is served | every pull request |
| Config consistency: `fhirlint.schema.json` generated equals committed, every config key known to `fhirlint config check`, `fhirlint.yml.example` checked with `check-jsonschema` | an editor schema or example config that disagrees with what fhirlint reads | every pull request |
| FHIR version table checks (#318, #494): README row and example comment against `validator.FHIRVersions` | a FHIR version added in one place and missed in another | every pull request |
| Report schemas (#542): golden SARIF, Code Climate, JUnit and JSON reports in `internal/reporter/testdata/golden`, built from findings that use every field (`TestGoldenReports`, `-update` to regenerate), and checked in CI (`lint.yml`, "Report schemas") against the OASIS SARIF 2.1.0 schema, Jenkins' JUnit XSD, the fields GitLab documents for Code Quality and [`fhirlint-report.schema.json`](fhirlint-report.schema.json) | a report GitHub code scanning or GitLab rejects or reads only in part; a JSON field renamed or retyped without notice | every pull request |
| Finding identity snapshot (`internal/identity`, #543): baseline entries, Code Climate fingerprint, SARIF `ruleId` and `partialFingerprints`, and which suppression rules match, for a fixed set of issues; `-update` to regenerate, and the PR explains the change | a refactor that silently makes existing findings look new in GitLab or code scanning, or a baseline or suppression stop matching | every pull request |

### Robustness and performance

| Layer | Protects against | Runs |
|---|---|---|
| [Fuzzing](CONTRIBUTING.md#running-tests) of every parser of input fhirlint didn't write, 24 targets listed in [`fuzz.yml`](.github/workflows/fuzz.yml) | crashes and hangs on hostile or broken resources, validator output, tx recordings and the LSP stream | 45 s per target on pull requests and pushes to `main`, 10 minutes weekly |
| Race detector | data races in the server, watch and LSP modes | every pull request, all three OSes |
| Hardening tests: control characters and clipping (`internal/termsafe`), symbolic links (`internal/input`, `internal/coverage`, `cmd`), cache entry trust (`internal/resultcache`), `--redact`, long messages | input that makes fhirlint read outside its directory, inject terminal escapes, trust a planted cache entry, or print data the user asked to redact | every pull request, as part of the unit tests |
| Linear scaling (#552): the output parsers (`internal/validator`) and every stage after them — suppression, baseline, package hints, `--group`, every report format, `--slowest` (`internal/scaling`) — on 8× the input must stay under 12× the allocations and 20× the time | a quadratic step that only shows on a whole IG (it found one: the stdout parsers matched each `Validate` line against every path) | every pull request, Linux, without `-race` |
| Benchmarks `BenchmarkParsers`, `BenchmarkPipeline` (#552), 400 files × 40 issues | — (measurement, not a gate) | by hand: `go test -run '^$' -bench . ./internal/scaling ./internal/validator` |

### Code health

| Layer | Protects against | Runs |
|---|---|---|
| [golangci-lint](CONTRIBUTING.md#linting) with gosec | bugs and insecure patterns in fhirlint's own code | every pull request |
| `go mod tidy -diff`, `go mod verify` | an untidy `go.mod`, a module that doesn't match its checksum | every pull request |
| Coverage (#545): statement floors on the total and on `pkg/fhirlint` and `internal/validator`, coverage of the lines a pull request changes (`internal/tools/patchcoverage`), and a branch coverage floor measured with [gobco](https://github.com/rillig/gobco) (#617); the integration profile is shown, not gated | code no test exercises, also while the total stays high | every pull request (Linux leg of the unit tests) |
| Unreachable code: [deadcode](https://pkg.go.dev/golang.org/x/tools/cmd/deadcode) from every main package, against the allowlist [`.github/deadcode-allow.txt`](.github/deadcode-allow.txt) (golangci-lint's `unused` covers unexported code) (#547) | exported functions nothing calls any more, such as a wrapper only tests use after a refactor, so the tests check a path production doesn't take; allowlist entries that went stale | every pull request |
| Workflow and script lint (#546): [actionlint](https://github.com/rhysd/actionlint) on every workflow, including the shell in their `run:` blocks, and [ShellCheck](https://www.shellcheck.net/) on `hooks/*.sh`, `.github/scripts/*.sh` and the shell inside `action.yml` and the GitLab templates (`internal/tools/extractshell`), both pinned | invalid workflow syntax or expressions, shell bugs in fhirlint's CI, in the plugin hook users run, and in the Action and GitLab component that run in users' pipelines | every pull request |
| Workflow consistency (`internal/workflows`, #551): every job has `timeout-minutes`, every workflow a duration budget; `duration-watch.sh` run against a fake `gh` (#736) | a hung job running for GitHub's default 6 hours and blocking the pull requests behind it; a workflow the duration watch doesn't see; a failed API query filed as a budget overrun | every pull request |

### Supply chain and repository security

| Layer | Protects against | Runs |
|---|---|---|
| govulncheck | a reachable known vulnerability in a Go dependency | every pull request, push to `main`, weekly |
| cfgaudit, glsec, zizmor | injection, excessive permissions, unpinned actions and dangerous triggers in the workflows and the GitLab templates | every pull request, push to `main`, weekly |
| License headers (#602): the SPDX line in every `.go` file, shell script and `Dockerfile`, and `reuse lint` over the repository ([`REUSE.toml`](REUSE.toml), `LICENSES/`) | a source file that loses its license when copied out of the repository; a file from another project filed under fhirlint's license | every pull request, push to `main` |
| Sensitive paths gate ([`.github/scripts/sensitive-paths.sh`](.github/scripts/sensitive-paths.sh), tests in `internal/sensitivepaths`) | an unreviewed change to files that reach plugin or pipeline users, the release build, the JAR verification or a maintainer's agent setup; fails until a maintainer sets `sensitive-paths-reviewed`. A new push removes the label unless the sensitive diff is unchanged (#541) | every pull request |
| Release gate (`require-green-ci.yml`) | a release or image built from a commit CI didn't pass | every tag push, before Release and Docker build anything |
| HL7 JAR signature check with a pinned key; key expiry and advisory watch ([`jar-monitor.yml`](.github/workflows/jar-monitor.yml)) | running a validator JAR that HL7 didn't sign, a signing key that expires unnoticed, a known advisory against the JAR | every download; weekly watch |
| OSV-Scanner on `go.mod` and the hash-pinned Python tools in `.github/requirements` (#550) | a known vulnerability or malicious package in a Go module or a CI tool, also where fhirlint's code doesn't reach it | every pull request, push to `main`, weekly |
| Dependency review (#550) | a pull request that adds a dependency with a known vulnerability or a license outside the allowed list | every pull request |
| OpenSSF Scorecard ([`scorecard.yml`](.github/workflows/scorecard.yml), #578); its findings and the OSPS Baseline self-assessment are in [docs/osps-baseline.md](docs/osps-baseline.md) | a regression in the repository's supply-chain practices, such as a workflow without top-level permissions, an image pinned by tag only or a release without provenance, reported as a code scanning alert | weekly, on pushes to `main` and when branch protection changes |
| pinact (#550) | an action whose `# vX.Y.Z` comment doesn't match its pinned SHA, misleading reviewers and Dependabot | every pull request, push to `main`, weekly |
| Reproducible build ([`reproducible-build.yml`](.github/workflows/reproducible-build.yml), #549): the release archives built twice in different directories must be byte-identical | a release binary that differs from what the source builds; a build path, build time or runner user leaking into an archive | pull requests that change `.goreleaser.yml`, `go.mod`, `go.sum`, `main.go` or `cmd/` (tests excluded); every push to `main` |

### Packages

| Layer | Protects against | Runs |
|---|---|---|
| Container image: hadolint, Trivy, dockle, runs as non-root, reports its version, validates `testdata` | Dockerfile mistakes, a fixable HIGH or CRITICAL vulnerability, an image that runs as root or doesn't start | every pull request, push to `main`, weekly |
| JRE watch ([`jre-watch.yml`](.github/workflows/jre-watch.yml), `internal/tools/jrewatch` with tests against a fake registry and Adoptium, #747) | an image whose Temurin JRE is behind the newest release, which Trivy cannot see because the JRE is not an apk package (#742) | daily |
| GoReleaser watch ([`goreleaser-watch.yml`](.github/workflows/goreleaser-watch.yml), `internal/tools/goreleaserwatch` with tests against a fake GitHub API, #788) and `TestGoReleaserPinsMatch` (`internal/workflows`) | a release built with a GoReleaser that is behind on security fixes, which Dependabot cannot see because the version is an env value; the release and the reproducibility rebuild drifting to different GoReleaser versions | weekly; the pin test on every pull request |
| Composite Action smoke test ([`action-test.yml`](.github/workflows/action-test.yml)) | an Action that doesn't install or run | pull requests and pushes that change `action.yml` |
| Release archive smoke test ([`smoke-archives.yml`](.github/workflows/smoke-archives.yml), [`smoke-test.sh`](.github/scripts/smoke-test.sh), #549): each archive unpacked and run on its platform, version checked, `explain` and `config check` run, a fixture validated on Linux | an archive with a wrong binary, a missing version (`dev`) or a broken zip, noticed only by users and `self-update` | with the reproducible build; on every tag before anything is published, and the published archives must equal the tested ones |

### Documentation

| Layer | Protects against | Runs |
|---|---|---|
| Link check: [lychee](https://lychee.cli.rs/) on every Markdown file, anchors and code blocks included ([`lychee.toml`](lychee.toml), each exclusion with its reason) (#548) | dead links and anchors, here and on linked pages | pull requests that change Markdown; weekly, opening an issue |
| [markdownlint-cli2](https://github.com/DavidAnson/markdownlint-cli2), structure and rendering rules only ([`.markdownlint-cli2.jsonc`](.markdownlint-cli2.jsonc)) (#548) | tables that split into the wrong cells, lists and code blocks glued to a paragraph, code blocks without a language, broken in-page anchors | pull requests and pushes to `main` that change Markdown |

### Before each release

| Check | Protects against |
|---|---|
| `fhirlint upgrade-check` on real IG data (kbv.basis) before moving the validator pin | a validator release that changes findings in ways the fixtures don't show |
| `scripts/rule-diff.sh` against the previous release over the real-world corpus ([docs/corpus-scan.md](docs/corpus-scan.md)) | a release that changes what fhirlint's own rules report without anyone having read the difference |
| The weekly ecosystem review of FHIR and tooling news | upstream changes (validator, registry, terminology servers, profiles) that need an issue before they become a bug report |
| Is this page still accurate? | layers added or removed without the overview following |

### Scheduled watches

| Watch | Runs | On failure |
|---|---|---|
| Canary integration tests, latest validator | Monday | red run |
| `alias-monitor.yml`: aliases, FHIR version table, R6 sentinel | Monday | opens an issue |
| `jar-monitor.yml`: signing key expiry, advisories | Monday | opens an issue |
| `jre-watch.yml`: the Dockerfile's Temurin pins and the published image against Adoptium's newest release (#747) | daily | opens an issue, closes it when current |
| `goreleaser-watch.yml`: `GORELEASER_VERSION` against the newest GoReleaser release, with the advisories in the notes of each newer one (#788) | Monday | opens an issue, closes it when current |
| Docker image scan, govulncheck, zizmor | Monday | red run |
| Fuzzing, 10 minutes per target | Sunday | red run, crash input as artifact |
| `duration-watch.yml`: p90 of each workflow's longest job against `.github/workflow-budgets.txt`, with the wall time next to it (#551, #721) | Monday | opens an issue |

## Keeping this page current

A pull request that adds, removes or changes a test layer updates this page in the same pull request; the pull request template has a checklist line for it.
