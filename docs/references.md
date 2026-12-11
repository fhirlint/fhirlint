# Referential integrity

Profile validation checks each resource on its own. It does not detect a
**dangling reference** — a `reference` that points at a resource which is not
present in the dataset. `--check-references` adds that cross-resource check.

```bash
fhirlint validate ./fhir/ --check-references
```

Or enable it in `fhirlint.yml`:

```yaml
check-references: true
```

## How it works

fhirlint builds an index of every resource's identity across the whole input
set — a directory, a Bundle, or an NDJSON file — and then resolves each literal
reference against it:

**Indexed as resolvable targets**

- `ResourceType/id` of every resource in the set.
- `fullUrl` of every Bundle entry (e.g. `urn:uuid:…` or an absolute URL).
- The `ResourceType/id` of each Bundle entry's `resource`.
- The same for every Bundle nested in a resource: a Bundle inside a Bundle
  entry, or a Bundle contained in another resource, such as a Questionnaire's
  extraction template.

**Reference resolution**

| Reference form | Resolves against | Unresolved severity |
|----------------|------------------|---------------------|
| Relative `Patient/123` (with optional `/_history/…`) | indexed `ResourceType/id`; inside a Bundle entry, see [below](#relative-references-in-bundles) | error (`ref:unresolved`) |
| `urn:uuid:…` / `urn:oid:…` | Bundle entry `fullUrl` | error (`ref:unresolved`) |
| Contained `#id` | the `contained` array of the enclosing resource; inside a contained resource, its siblings in the container | error (`ref:unresolved`) |
| Absolute `https://host/fhir/Patient/1` | an indexed `fullUrl`, or the trailing `ResourceType/id` | information (`ref:external`) |

Absolute references to a server outside the validated set cannot be verified, so
they are reported at **information** severity rather than failing the build.

### Relative references in Bundles

Inside a Bundle the spec adds a rule ([bundle.html#references](https://hl7.org/fhir/R4/bundle.html#references)): a relative `Patient/123` resolves against another entry only when the entry that contains it has a RESTful `fullUrl` (`https://host/fhir/Type/id`). In an entry with a `urn:uuid:` or `urn:oid:` fullUrl it does not resolve, even when another entry of the same Bundle is `Patient/123`. That case is reported as a **warning** with message ID `ref:bundle-not-restful`. The message names the matching entry's `fullUrl`, which is the reference to use instead.

Validator 7.0.7 and later apply this rule to every FHIR version, earlier ones only to R5 and later. When the validator reports the reference itself (`BUNDLE_BUNDLE_POSSIBLE_MATCH_NOT_RESTFUL`), fhirlint keeps the validator's warning and drops its own, so a reference is never reported twice. With an older validator, `ref:bundle-not-restful` is the only report. See [Validator 7.0.7: relative references in Bundles](baseline.md#validator-707-relative-references-in-bundles) for what changes in the validator's findings.

The rule does not apply to:

- a `batch` or `transaction` Bundle, or their responses. There a relative reference usually means a resource on the server the Bundle is sent to, not another entry.
- an entry without a `fullUrl`. The validator reports the missing `fullUrl` as an error (`Bundle_BUNDLE_Entry_NoFullUrl`), and adding it is the fix.
- a target that is in another file of the set rather than in the same Bundle. That is fhirlint's own cross-file resolution, which the Bundle rule doesn't cover.

**Not reference-resolved**

- References by `identifier` only (no literal `.reference`) — logical references
  cannot be resolved by id.
- Canonical URLs (`StructureDefinition.baseDefinition`, `Questionnaire.item.definition`,
  …) — these are `url`-typed, not `Reference` datatypes.
- An element of the resource itself that happens to be called `reference`,
  such as `DetectedIssue.reference` (a `uri`). Only the `reference` of a
  Reference datatype is checked.

How the check is tested against real-world data is in
[corpus-scan.md](corpus-scan.md).

## Findings

Findings carry the message ID `ref:unresolved` (error), `ref:external`
(information) or `ref:bundle-not-restful` (warning) and a precise location, e.g.
`Encounter.participant[0].individual.reference`. They flow through every
reporter and respect `--severity`, `--fail-on`, suppression, and baseline:

```bash
# Silence external-reference notices
fhirlint validate ./fhir/ --check-references --suppress messageId:ref:external
```

## Opt-in semantics

The check is opt-in because it is only meaningful over a **complete** set. If you
validate a single file or a subset, references to resources you did not include
will correctly report as unresolved. Point `--check-references` at the full
dataset (directory / Bundle / NDJSON) that should be internally consistent.

XML resources are skipped with a notice — reference checking supports JSON input
only.

## Deferred

Orphan detection (resources in the set that nothing references) was considered
but left out of the initial version: at directory scale most resources are
legitimately unreferenced, so it would be noisy. It may be added later as an
opt-in, most usefully scoped to a single Bundle.
