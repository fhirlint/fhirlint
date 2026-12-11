# Baseline mode

Baseline mode allows incremental adoption of fhirlint on codebases that already have validation issues. Instead of fixing every pre-existing issue before you can enable CI enforcement, you capture the current state as a baseline and from that point forward only fail on **new** issues (regressions).

## Table of contents

- [When to use baseline mode](#when-to-use-baseline-mode)
- [Generating a baseline](#generating-a-baseline)
- [Running with a baseline](#running-with-a-baseline)
- [Stale baseline entries](#stale-baseline-entries)
- [Message IDs and validator 7.0](#message-ids-and-validator-70)
- [Validator 7.0.7: relative references in Bundles](#validator-707-relative-references-in-bundles)
- [CI workflow](#ci-workflow)
- [Configuration file](#configuration-file)
- [Seeing what is suppressed](#seeing-what-is-suppressed)
- [Baseline vs. suppress rules](#baseline-vs-suppress-rules)

---

## When to use baseline mode

- **Incremental adoption**: You have an existing codebase with many FHIR resources and pre-existing issues. You want CI enforcement from today without blocking the pipeline until all issues are resolved.
- **Technical debt tracking**: Baseline makes existing issues visible (they are committed to version control) while preventing regressions as you work through the backlog.
- **New IG versions**: When you upgrade an IG package, new issues may appear across the codebase. Generate a baseline to capture them, then address them incrementally.

If an issue is truly an accepted permanent deviation from the spec, use [`--suppress`](suppression.md) instead.

---

## Generating a baseline

Run `--generate-baseline` to capture all current issues to a JSON file. The build always exits `0` during baseline generation — it is a snapshot, not a validation gate.

```bash
fhirlint validate ./fhir/ --generate-baseline fhirlint-baseline.json
```

The baseline file records each issue by resource file, line/column, message ID, and expression path, so it can match the same issue across future runs even if other issues in the file change.

Commit `fhirlint-baseline.json` to version control. This makes the suppressed issues transparent and reviewable.

---

## Running with a baseline

Pass `--baseline` to suppress issues recorded in the baseline. Only issues that are **not** in the baseline are subject to `--fail-on`:

```bash
fhirlint validate ./fhir/ --baseline fhirlint-baseline.json
```

- Issues present in the baseline: suppressed (excluded from exit code, hidden from terminal output by default).
- Issues **not** in the baseline: reported and evaluated against `--fail-on` as usual.

The summary always shows the full counts, including suppressed issues.

---

## Stale baseline entries

When you fix an issue that was in the baseline, the baseline entry for that issue no longer matches anything. fhirlint detects this and emits a warning:

```text
warn: 3 baseline occurrence(s) no longer found — regenerate the baseline to remove stale entries
```

This is expected and harmless. Regenerate the baseline once you have fixed a batch of issues to keep it up to date:

```bash
fhirlint validate ./fhir/ --generate-baseline fhirlint-baseline.json
```

Commit the updated baseline so the team can see what was resolved.

---

## Message IDs and validator 7.0

The baseline matches findings by message ID. Under validator 7.0, many terminology issues that 6.10.x reported with an ID arrive without one. The validator does not drop the ID: those issues are the answers of a different terminology server. Without `--terminology-server`, the validator routes code systems through the tx registry ([#465](https://github.com/fhirlint/fhirlint/issues/465)), and 7.0 sends more of them to tx.fhir.de. 6.10.x sent a CodeableConcept with a coding the registry does not know, such as a PZN next to an ATC code, to tx.fhir.org; 7.0 sends it to tx.fhir.de. tx.fhir.de runs Ontoserver, which answered such a CodeableConcept with issues without IDs and with contradictory wording ("Valid versions: [2026]" for version 2026, "not found in the value set ''"). CSIRO fixed this in Ontoserver 6.30.1. As of 2026-10-19, tx.fhir.de still runs 6.24.2, so the issues still appear ([hapifhir/org.hl7.fhir.core#2708](https://github.com/hapifhir/org.hl7.fhir.core/issues/2708) has the analysis).

fhirlint recovers the ID by matching the message text against the validator's own message templates, which it reads from the JAR that ran. A recovered ID is marked `"messageIdInferred": true` in the JSON report. When two templates with different IDs fit the text, fhirlint leaves the ID empty rather than guess.

Recovery cannot undo every change. Where the other server words a finding differently, the recovered ID is that of its text. For example, tx.fhir.org reports `UNKNOWN_CODESYSTEM_VERSION_NONE` ("…No versions of this code system are known"), and tx.fhir.de reports `UNKNOWN_CODESYSTEM_VERSION` ("…Valid versions: []"). A baseline recorded under 6.10.x then misses such a finding at the same place where its old entry goes unmatched. fhirlint names this case instead of showing it only as a new finding plus a stale entry:

```text
warn: 2 finding(s) missed the baseline at a location where a baseline entry went unmatched — the validator changed or dropped their message id …
```

Review the findings and regenerate the baseline, or keep the old IDs by pinning the validator until you are ready to switch:

```bash
fhirlint validate ./fhir/ --baseline fhirlint-baseline.json --validator-version 6.10.4
```

Naming a server with `--terminology-server` also keeps them, because the validator then sends every request to that one server. It also changes which server checks the German SNOMED CT edition, so the findings are not those of a routed run either.

A baseline written by an older fhirlint, which stored an empty ID for a finding that now has a recovered one, still matches it.

## Validator 7.0.7: relative references in Bundles

Validator 7.0.7 (2026-11-25) applies the Bundle rule for relative references to every FHIR version, R4 included. A relative reference such as `Patient/123` resolves against another entry only when the entry that contains it has a RESTful `fullUrl`, such as `https://example.org/fhir/Composition/1`. A `urn:uuid:` or `urn:oid:` fullUrl is not RESTful. The rule is in the [FHIR Bundle spec](https://hl7.org/fhir/R4/bundle.html#references), and earlier validators applied it to R5 only. fhirlint downloads the latest validator unless you pin one, so a baseline recorded before 7.0.7 can see new findings in Bundles that pair `urn:uuid:` fullUrls with `Type/id` references:

| Message ID | Severity | Meaning |
|---|---|---|
| `REFERENCE_REF_REL_UNSOLVEABLE` | information | the reference cannot be resolved |
| `BUNDLE_BUNDLE_POSSIBLE_MATCH_NOT_RESTFUL` | warning | an entry matches the reference by type and id, but the rule does not let it resolve |
| `BUNDLE_BUNDLE_ENTRY_NOTFOUND_CANNOT`, `Bundle_BUNDLE_Entry_Orphan_DOCUMENT` | error | in a document Bundle: the Composition's references, and the entries only they reached |

Some findings also disappear. A reference that no longer resolves is no longer checked against the target profiles its element allows. A wrong target type, which used to be an error (`Reference_REF_CantMatchChoice`), becomes an unresolvable reference at information level. A baseline diff that counts errors reads this as an improvement, but less is being checked.

Measured 7.0.6 against 7.0.8 on the examples in real packages (2026-11-30, #757):

| Package | Change |
|---|---|
| `hl7.fhir.uv.ips#1.1.0`, 3 document Bundles | 80 new errors |
| `de.gematik.dipag#1.1.1` | 104 new warnings and information, 3 `Reference_REF_CantMatchChoice` errors gone |
| MII `seltene#2026.0.1`, `pros#2026.7.0` | warnings and information only |
| `de.gematik.erp-t-prescription#1.2.0` | no change |

The fix is in the data: reference the entry by its `fullUrl` (`"reference": "urn:uuid:…"`) instead of by `Type/id`. Until the data is fixed, pin the validator to 7.0.6 or earlier with `--validator-version` (the 6.10.x line applies the old behaviour to R4 as well). Don't baseline the new findings away: that also hides the target checks that stopped.

`--check-references` reports the same case as `ref:bundle-not-restful` (warning), also under validators that still resolve such references. When the validator reports the reference itself, fhirlint shows only the validator's warning. See [references.md](references.md#relative-references-in-bundles).

---

## CI workflow

A typical setup:

1. **Initial setup** — generate the baseline and commit it:

   ```bash
   fhirlint validate ./fhir/ --generate-baseline fhirlint-baseline.json
   git add fhirlint-baseline.json
   git commit -m "chore: add fhirlint baseline"
   ```

2. **CI pipeline** — run with the baseline on every push:

   ```yaml
   - name: Validate FHIR resources
     run: fhirlint validate ./fhir/ --baseline fhirlint-baseline.json --fail-on error
   ```

3. **When making intentional changes** (new IG, deliberate spec deviation) — regenerate:

   ```bash
   fhirlint validate ./fhir/ --generate-baseline fhirlint-baseline.json
   git add fhirlint-baseline.json
   git commit -m "chore: update fhirlint baseline after IG upgrade"
   ```

4. **As you fix issues** — the baseline shrinks. Regenerate periodically and commit the smaller baseline so progress is visible.

---

## Configuration file

Set the baseline path in `fhirlint.yml` so you don't have to pass `--baseline` on every run:

```yaml
# fhirlint.yml
baseline: fhirlint-baseline.json
fail-on: error
```

CLI flags always take precedence — you can override or disable the baseline for a single run:

```bash
# Temporarily ignore the baseline (e.g. to audit all current issues)
fhirlint validate ./fhir/ --baseline ""
```

---

## Seeing what is suppressed

By default, baseline-suppressed issues are hidden from terminal output. Use `--show-suppressed` to make them visible with a muted `↷ SUPP` label:

```bash
fhirlint validate ./fhir/ --baseline fhirlint-baseline.json --show-suppressed
```

In JSON and HTML output, suppressed issues are always included in a separate `suppressed` array regardless of `--show-suppressed`.

---

## Baseline vs. suppress rules

| | `--suppress` | Baseline (`--baseline`) |
|---|---|---|
| Purpose | Accepted, permanent deviation | Technical debt — plan to fix eventually |
| Scope | Specific message ID, constraint, or expression path | Any issue present when the baseline was generated |
| Committed to VCS | Yes (in `fhirlint.yml`) | Yes (`fhirlint-baseline.json`) |
| Stale detection | Warns if a rule matches 0 issues | Warns if baseline entries no longer match |
| Regeneration | Manual edit of `fhirlint.yml` | `--generate-baseline` |

Use `--suppress` when you have made a deliberate architectural decision (e.g. a IG deviation that your project intentionally does not follow). Use baseline mode when you have issues you intend to fix but cannot address immediately.
