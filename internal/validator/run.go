// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

package validator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fhirlint/fhirlint/internal/cache"
	"github.com/fhirlint/fhirlint/internal/igaudit"
)

// Issue is our internal representation, mapped from OperationOutcome.issue.
type Issue struct {
	Severity       string `json:"severity"` // fatal | error | warning | information
	Message        string `json:"message"`
	Location       string `json:"location"`
	MessageID      string `json:"messageId"`
	SuppressReason string `json:"suppressReason,omitempty"` // set when the issue is suppressed

	// MessageIDInferred marks a MessageID that the validator did not state but
	// fhirlint recovered by matching the text against the JAR's message
	// templates. Under 7.0.x many terminology issues, answered by tx.fhir.de,
	// arrive without one (see messageid.go), and baselines and suppressions key
	// on it (#449).
	MessageIDInferred bool `json:"messageIdInferred,omitempty"`

	// OriginalSeverity is what the validator reported before a severity-override
	// re-levelled the issue; empty when nothing changed it. Severity above is
	// always the effective level, so a report carries both and cannot mislead a
	// reader who does not have the config to hand.
	OriginalSeverity string `json:"originalSeverity,omitempty"`

	// Redacted marks a finding whose message text was removed by --redact. It
	// is carried into every report so that a stripped finding can never be read
	// as one the validator described that tersely.
	Redacted bool `json:"redacted,omitempty"`

	// Cause is why the validator reported this issue, when it logged that on
	// stdout only: the exception behind "has no snapshot" (#521). Empty for
	// almost every issue.
	Cause string `json:"cause,omitempty"`

	// Hint names the installed package that defines a canonical the validator
	// could not find (#523). nil for every other issue.
	Hint *PackageHint `json:"hint,omitempty"`

	// Advice is a fhirlint option that would have avoided the issue, as one
	// sentence: --snomed-edition for an issue the SNOMED CT edition clash
	// caused (#734). Empty for every other issue.
	Advice string `json:"advice,omitempty"`
}

// PackageHint says where a canonical the validator could not find is defined
// in the local FHIR package cache.
type PackageHint struct {
	// Canonical is the URL the message named.
	Canonical string `json:"canonical"`
	// Package is the suggested package, "id#version": the highest final
	// release that defines it. Empty when no installed package does.
	Package string `json:"package,omitempty"`
	// Packages are all installed packages that define it, best first, so a
	// version is never picked silently.
	Packages []string `json:"packages,omitempty"`
	// Alias is a built-in fhirlint alias for the same package, if there is one.
	Alias string `json:"alias,omitempty"`
}

// Result holds the outcome for one validated resource.
type Result struct {
	Filename   string  `json:"filename"`
	Label      string  `json:"label"` // human-readable source (path, URL, "stdin")
	Valid      bool    `json:"valid"`
	Issues     []Issue `json:"issues"`
	Suppressed []Issue `json:"suppressed,omitempty"` // populated after suppress.Apply
	Cached     bool    `json:"cached,omitempty"`     // true when result came from the result cache

	// DurationMs is how long the validator took on this file, as it logged it
	// (#522). Zero when it logged no time, as for a crashed file, and for a
	// cached result, which took no validation time in this run.
	DurationMs int64 `json:"durationMs,omitempty"`

	// ImplicitPackages are the packages the validator loaded while on this
	// file without anyone requesting them (#520). Per run in truth: the JSON
	// report lifts them into its meta once. Not serialised per file, and not
	// cached, because a replayed result loaded nothing.
	ImplicitPackages []PackageRef `json:"-"`

	// AppliedProfiles are the profiles profile-map added to this file, with
	// the entry that matched (#524). Empty when profile-map added none.
	AppliedProfiles []AppliedProfile `json:"appliedProfiles,omitempty"`

	// ValidatorBuild is the validator's own description of itself, taken from
	// the validator-version extension it adds to each OperationOutcome from
	// 7.0.0 on — version, Git SHA and build date in one line, without the
	// JAR's age (see stableBuildLine). Per run in
	// truth, per result in shape, because the JAR states it on every outcome;
	// reporters lift it into the report's provenance once. Not serialised: the
	// JSON report says it in one place rather than once per file, and the
	// result cache keys on the JAR version already.
	ValidatorBuild string `json:"-"`

	// SourcePath is the file the validator actually read, which is what the
	// line/col in Issue.Location refer to. It is usually the same as Filename,
	// but differs when the input was preprocessed (--extract, --ignore,
	// --bundle-entries, NDJSON): those validate a temp copy, while Filename is
	// remapped back to the user's file for display. Anything resolving those
	// coordinates against a file must use this, not Filename.
	SourcePath string `json:"-"`
}

// AppliedProfile is a profile that profile-map added to a file, and why.
type AppliedProfile struct {
	Profile string `json:"profile"`
	// Reason names the profile-map key and, for a conditional entry, its
	// condition: "profile-map: Observation when code.coding.exists()".
	Reason string `json:"reason"`
}

// operationOutcome mirrors the FHIR OperationOutcome resource the validator emits.
type operationOutcome struct {
	ResourceType string    `json:"resourceType"`
	Extension    []extItem `json:"extension"`
	Issue        []ooIssue `json:"issue"`
}

type ooIssue struct {
	Severity   string    `json:"severity"`
	Code       string    `json:"code"`
	Details    ooDetails `json:"details"`
	Expression []string  `json:"expression"`
	Extension  []extItem `json:"extension"`
}

type ooDetails struct {
	Text string `json:"text"`
}

type extItem struct {
	URL          string `json:"url"`
	ValueString  string `json:"valueString,omitempty"`
	ValueInteger int    `json:"valueInteger,omitempty"`
	ValueCode    string `json:"valueCode,omitempty"`
}

type Options struct {
	FHIRVersion         string
	Profiles            []string
	IGs                 []string
	NoTerminologyServer bool
	TerminologyServer   string
	// Ecosystem is the tx registry (-ecosystem) the validator asks which
	// terminology server is authoritative for a code system. Only fhirlint's
	// own recorder and player set it, so that a recording keeps the routing a
	// live run has (#465). Validator 7.0.4 and later.
	Ecosystem                string
	BestPractice             string        // ignore | hint | warning | error (empty = JAR default)
	TxCache                  string        // path to terminology cache dir, or "n/a" to disable
	Locale                   string        // Java locale code, e.g. "de", "fr" (empty = JAR default)
	Language                 string        // language codings' displays are checked against, e.g. "de-DE" (-language); not the message language
	AllowExampleURLs         bool          // pass -allow-example-urls to suppress example.org warnings
	AllowInsecureTx          bool          // suppress HTTP terminology server warning
	TxLog                    string        // path to write terminology server request log (-txLog)
	Jurisdiction             string        // jurisdiction for country-specific bindings, e.g. "urn:iso:std:iso:3166#DE" (-jurisdiction)
	SnomedEdition            string        // SNOMED CT edition assumed where none is stated, as in a ValueSet include: a name such as "de", or a module id (-sct)
	DisplayIssuesAreWarnings bool          // downgrade coded-display mismatches to warnings (-display-issues-are-warnings)
	UnknownCSCauseErrors     bool          // unknown code system or version in a required binding is an error (-unknown-codesystems-cause-errors); 7.0.7+, see minUnknownCSCauseErrorsVersion
	POFiles                  []string      // .po translation override files loaded at runtime (-po, repeatable)
	JARPath                  string        // override auto-downloaded JAR (--jar / FHIRLINT_JAR)
	ValidatorVersion         string        // pin the auto-downloaded JAR to an upstream release (--validator-version)
	ExtraArgs                []string      // raw arguments appended verbatim to the JAR invocation (--validator-arg)
	FHIRSettings             string        // path to a fhir-settings.json for the JAR (-fhir-settings)
	ExpansionParameters      string        // path to a Parameters resource pinning code system versions (-expansion-parameters)
	Proxy                    ProxyConfig   // http/https proxy for the JAR's terminology calls (-proxy/-https-proxy/-auth)
	ValidationTimeout        time.Duration // stop validating after this long, returning partial results (-validation-timeout); 0 = unbounded
	MaxMessages              int           // stop after this many validation messages, returning partial results (-max-validation-messages); 0 = unbounded

	// CodeSystemSizeLimit caps how many codes the validator checks against a
	// code system for a single ValueSet include, ConceptMap group or CodeSystem
	// supplement (-codesystem-validation-size-limit). Past the cap the
	// validator checks none of them and issues a hint instead, because every
	// code costs a terminology round trip.
	//
	// Offline forbids this run from using the network. fhirlint refuses to
	// download the JAR or fetch IG packages, and — when nothing in the run
	// needs a local loopback server — the JAR is told to block HTTP itself with
	// -no-http-access, which is what turns the promise into an enforced one.
	Offline bool

	// A pointer because upstream's 0 means "no limit", so it cannot double as
	// "not specified". nil passes no argument at all and leaves the validator's
	// own default in place (1000 as of 6.10.2, where the parameter appeared).
	// A plain int would make every existing Options literal request "no limit"
	// by omission — and on a validator older than 6.10.2, fail outright.
	CodeSystemSizeLimit *int
	Timeout             time.Duration // 0 means no timeout
}

// reservedValidatorArgs are flags fhirlint sets itself and whose values the
// result pipeline depends on. A passthrough argument that sets them again would
// break output parsing, surfacing as a confusing downstream error instead of a
// clear message here.
var reservedValidatorArgs = map[string]string{
	"output":       "fhirlint writes the validator report to a temp file and parses it",
	"output-style": "fhirlint needs -output-style json to read the results",
	"jar":          "use --jar or FHIRLINT_JAR to point at a different validator JAR",
}

// validateExtraArgs rejects passthrough arguments that collide with the flags
// fhirlint manages itself. Everything else is passed through unchecked.
func validateExtraArgs(extra []string) error {
	for _, a := range extra {
		name := a
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		name = strings.ToLower(strings.TrimLeft(name, "-"))
		if why, ok := reservedValidatorArgs[name]; ok {
			return fmt.Errorf("--validator-arg %q is not allowed: %s", a, why)
		}
	}
	return nil
}

// validateExpansionParameters rejects an unreadable -expansion-parameters path
// before a JVM is started for it.
//
// The validator throws FHIRException("Unable to read expansion parameters ...")
// out of ValidationEngine.loadExpansionParameters, which arrives as a JAR-side
// failure with the stack trace attached — the class of error #351 was about. A
// mistyped path is the common case here and deserves the plain answer.
//
// Existence and readability only. Whether the file parses as a Parameters
// resource is the validator's judgement to make, and duplicating it here would
// mean maintaining a second opinion about FHIR that could disagree with the
// engine actually doing the work.
func validateExpansionParameters(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("--expansion-parameters: cannot read %s: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("--expansion-parameters: %s is a directory, not a Parameters resource", path)
	}
	return nil
}

// buildArgs constructs the java -jar argument list for the given inputs and options.
// Separated from Run() so it can be unit-tested without invoking the JAR.
func buildArgs(jarPath string, inputPaths []string, outputPath string, opts Options) []string {
	args := jvmArgs(jarPath)
	for _, p := range inputPaths {
		args = append(args, jarSourcePath(p))
	}
	args = append(args, "-version", opts.FHIRVersion)
	// outputPath is empty in watch mode — skip structured output flags.
	if outputPath != "" {
		args = append(args, "-output-style", "json", "-output", outputPath)
	}
	for _, ig := range opts.IGs {
		args = append(args, "-ig", ig)
	}
	for _, p := range opts.Profiles {
		if strings.Contains(p, "#") {
			args = append(args, "-ig", p)
		} else {
			args = append(args, "-profile", p)
		}
	}
	switch {
	case opts.NoTerminologyServer:
		args = append(args, "-tx", "n/a")
	case opts.TerminologyServer != "":
		args = append(args, "-tx", opts.TerminologyServer)
		// With -tx alone the validator turns the registry off; with both, it
		// routes and uses -tx in place of tx.fhir.org in the registry's answers.
		if opts.Ecosystem != "" {
			args = append(args, "-ecosystem", opts.Ecosystem)
		}
	}
	if opts.BestPractice != "" {
		args = append(args, "-best-practice", opts.BestPractice)
	}
	if opts.TxCache != "" {
		args = append(args, "-txCache", opts.TxCache)
	}
	if opts.FHIRSettings != "" {
		args = append(args, "-fhir-settings", opts.FHIRSettings)
	}
	if opts.ExpansionParameters != "" {
		args = append(args, "-expansion-parameters", opts.ExpansionParameters)
	}
	if opts.Locale != "" {
		args = append(args, "-locale", opts.Locale)
	}
	if opts.Language != "" {
		args = append(args, "-language", opts.Language)
	}
	if opts.AllowExampleURLs {
		args = append(args, "-allow-example-urls")
	}
	if opts.TxLog != "" {
		args = append(args, "-txLog", opts.TxLog)
	}
	if opts.Jurisdiction != "" {
		args = append(args, "-jurisdiction", opts.Jurisdiction)
	}
	// The edition was checked by validateSnomedEdition; the JAR gets the
	// module id, which every release reads the same way.
	if sct, _ := snomedEditionModule(opts.SnomedEdition); sct != "" {
		args = append(args, "-sct", sct)
	}
	if opts.DisplayIssuesAreWarnings {
		args = append(args, "-display-issues-are-warnings")
	}
	if opts.UnknownCSCauseErrors {
		args = append(args, "-unknown-codesystems-cause-errors")
	}
	for _, po := range opts.POFiles {
		args = append(args, "-po", po)
	}
	// Both bounds make the validator return what it found so far rather than
	// erroring out, which is what you want in a pipeline: partial findings beat
	// a job that hangs or a report nobody can read.
	if opts.ValidationTimeout > 0 {
		args = append(args, "-validation-timeout", strconv.FormatInt(opts.ValidationTimeout.Milliseconds(), 10))
	}
	if blocksJARNetwork(opts.Offline, opts.TerminologyServer) {
		args = append(args, "-no-http-access")
	}
	if opts.CodeSystemSizeLimit != nil {
		args = append(args, "-codesystem-validation-size-limit", strconv.Itoa(*opts.CodeSystemSizeLimit))
	}
	if opts.MaxMessages > 0 {
		args = append(args, "-max-validation-messages", strconv.Itoa(opts.MaxMessages))
	}
	// fhirlint's own downloads already honour the proxy environment via Go's
	// default transport; the JAR does not, so its terminology calls need these
	// passed explicitly.
	args = append(args, proxyArgs(opts.Proxy)...)
	// Passthrough arguments go last so that, for flags the JAR resolves
	// last-wins, the user's explicit choice takes effect. Reserved flags are
	// rejected up front by validateExtraArgs.
	args = append(args, opts.ExtraArgs...)
	return args
}

// validateFHIRVersion returns an error when version names no release in
// FHIRVersions, which is the list the HL7 validator JAR accepts.
func validateFHIRVersion(version string) error {
	if _, ok := LookupFHIRVersion(version); ok {
		return nil
	}
	return fmt.Errorf("unknown FHIR version %q — allowed: %s", version, FHIRVersionList())
}

// jarSourcePath is the path the JAR gets for an input file. A relative path
// that climbs out of the working directory ("../fhir/a.json") makes the
// validator throw in PathBuilder.checkPathIsChildOfTarget ("Computed path does
// not start with first element") before it validates anything, so such a path
// goes in absolute (#560). Every other path is passed as given. The results
// keep the path the user wrote: they are mapped back by position.
func jarSourcePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if c := filepath.Clean(p); c != ".." && !strings.HasPrefix(c, ".."+string(filepath.Separator)) {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// jvmArgs starts the argument list for every JVM fhirlint launches.
//
// It pins user.home to the home directory fhirlint itself uses. On Linux the
// JVM takes user.home from the OS passwd entry and ignores $HOME, so a CI job
// that exports a writable $HOME — because the runner's real home is not
// writable — gets fhirlint writing to one place and the validator reading from
// another. The validator then dies listing a package cache it cannot reach
// (#351).
//
// The two are the same directory on any ordinary machine, so this is a no-op
// there. When they differ, fhirlint's answer is the right one: it is the same
// $HOME that decided where ~/.fhirlint and the ~/.fhir package cache the
// --offline check inspects live.
//
// A user.home already set through JAVA_TOOL_OPTIONS wins: someone who spelled
// it out deliberately should not have it overruled.
//
// It also turns off the JVM's Base64 intrinsics (#743). On x86-64 with AVX-512
// VBMI, the intrinsic decoder of JDK 17.0.6 and later overflows the heap
// (CVE-2026-114938, "Java4Shell"), fixed in 17.0.21.1, 21.0.13.1, 25.0.5.1 and
// 27.0.1.1. The validator decodes Attachment.data and Attachment.hash of the
// file it validates with java.util.Base64, so a file fhirlint is asked to check
// chooses the bytes. Outside the Docker image fhirlint runs whatever java is on
// the PATH, patched or not; without the intrinsic, Base64 runs as plain Java,
// which is correct on every JDK. Measured with 6.10.3 on 21.0.13.1 (an
// AVX-512 VBMI machine): a 20 MB attachment and 30 kbv.basis examples took the
// same time either way, with identical findings. HotSpot declares the flag on
// every platform; OpenJ9 ignores -XX options it does not know.
//
// Someone who sets the flag themselves, either way, in one of the variables the
// JVM reads keeps their choice: _JAVA_OPTIONS would win anyway, but
// JAVA_TOOL_OPTIONS and JDK_JAVA_OPTIONS are read before the command line, so
// the command line would overrule them.
func jvmArgs(jarPath string) []string {
	var args []string
	if !envSetsJVMOption("UseBASE64Intrinsics") {
		args = append(args, "-XX:-UseBASE64Intrinsics")
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" && !strings.Contains(os.Getenv("JAVA_TOOL_OPTIONS"), "-Duser.home") {
		args = append(args, "-Duser.home="+home)
	}
	return append(args, "-jar", jarPath)
}

// envSetsJVMOption reports whether one of the environment variables the JVM
// reads its options from mentions option.
func envSetsJVMOption(option string) bool {
	for _, v := range []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"} {
		if strings.Contains(os.Getenv(v), option) {
			return true
		}
	}
	return false
}

// UnsetCodeSystemSizeLimit is what a command-line int uses to say "not
// specified", since a flag cannot carry nil. It cannot be 0: upstream gives 0
// the meaning "check every code, however many there are".
const UnsetCodeSystemSizeLimit = -1

// SkippedCheckMessageIDs are the messages that report a check the validator did
// not run, rather than a problem with the resource.
//
// They share a failure mode: filter them out, as most projects do, and a run
// where nothing was checked looks exactly like a run where everything passed.
// Reporters use this list to count them regardless of the severity filter.
//
// Two causes, both of which produce that shape.
//
// The budget messages fire when a set of codes is larger than
// -codesystem-validation-size-limit allows, so the validator checks none of
// them (#338). They arrive as hints.
//
// The unresolved-code-system messages fire when the code system itself is not
// available, so no code in it can be checked. They arrive as warnings, which is
// no better: a German project is in this state by default, because the content
// of ICD-10-GM, OPS, ATC and Alpha-ID is not on any public registry or
// terminology server (#391). `fhirlint explain UNKNOWN_CODESYSTEM` spells that
// out.
var SkippedCheckMessageIDs = []string{
	// Budget: more codes than the limit allows.
	"VALUESET_INC_TOO_MANY_CODES",       // a ValueSet include
	"CONCEPTMAP_VS_TOO_MANY_CODES",      // a ConceptMap group
	"CODESYSTEM_CS_SUPP_TOO_MANY_CODES", // a CodeSystem supplement

	// Unresolved: the code system is not available at all. The validator words
	// these eight ways depending on what it knows about versions and context;
	// all of them mean the same thing for the reader.
	"UNKNOWN_CODESYSTEM",
	"UNKNOWN_CODESYSTEM_VERSION",
	"UNKNOWN_CODESYSTEM_VERSION_UNK",
	"UNKNOWN_CODESYSTEM_VERSION_NONE",
	"UNKNOWN_CODESYSTEM_CODING_NOT_CHECKED",
	"UNKNOWN_CODESYSTEM_EXP",
	"UNKNOWN_CODESYSTEM_VERSION_EXP",
	"UNKNOWN_CODESYSTEM_VERSION_EXP_NONE",
}

// IsBudgetSkippedCheck reports a check skipped because the code set was larger
// than -codesystem-validation-size-limit allows.
func IsBudgetSkippedCheck(messageID string) bool {
	return matchesAnyID(messageID, SkippedCheckMessageIDs[:3])
}

// IsUnresolvedCodeSystem reports a check skipped because the code system was
// not available at all. The remedy differs from the budget case, so reporters
// tell the two apart rather than offering one fix for both (#391).
func IsUnresolvedCodeSystem(messageID string) bool {
	return matchesAnyID(messageID, SkippedCheckMessageIDs[3:])
}

func matchesAnyID(messageID string, ids []string) bool {
	for _, id := range ids {
		if strings.EqualFold(messageID, id) {
			return true
		}
	}
	return false
}

// requireCachedJAR stops an offline run before EnsureJAR reaches for the
// network. Downloading 250 MB is exactly what --offline promises not to do, and
// finding that out from a stalled progress line would be worse than an error.
func requireCachedJAR(offline bool, jarPath string) error {
	if !offline || jarPath != "" {
		return nil
	}
	path, err := cache.JARPath()
	if err != nil {
		return fmt.Errorf("--offline: cannot locate the JAR cache: %w", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		return fmt.Errorf(
			"--offline: no validator JAR in the cache (%s) — run 'fhirlint update' once with network access, or point --jar at a local copy",
			path)
	}
	return nil
}

// minCodeSystemSizeLimitVersion is the first validator release that understands
// -codesystem-validation-size-limit.
const minCodeSystemSizeLimitVersion = "6.10.2"

// MinEcosystemVersion is the first validator release with -ecosystem, which
// separates the tx registry from the terminology server (core f98718128).
// Checked against the source: ValidationEngineOptionsConvertor has no
// "ecosystem" at 7.0.3 and handles it at 7.0.4 and 7.0.5.
const MinEcosystemVersion = "7.0.4"

// HasEcosystem reports whether a validator release understands -ecosystem.
func HasEcosystem(version string) bool {
	cmp, ok := igaudit.CompareVersions(version, MinEcosystemVersion)
	return ok && cmp >= 0
}

// minUnknownCSCauseErrorsVersion is the first validator release in which
// -unknown-codesystems-cause-errors does anything (core#2629, 7.0.7). Older
// releases parse the flag and carry it to the validator, but both places that
// report an unknown code system hardcode a warning, so it never changes a
// finding (measured with 6.10.3, #424). A guard that only caught unknown flags
// would let such a run pass quietly, which is the one outcome a user of this
// flag must not get.
const minUnknownCSCauseErrorsVersion = "7.0.7"

// minNoHTTPAccessVersion is the first validator release that understands
// -no-http-access (added with the managed-web-access options in 6.10.0).
const minNoHTTPAccessVersion = "6.10.0"

// blocksJARNetwork reports whether this run can hand the JAR its own network
// block.
//
// -no-http-access sets the validator's access policy to PROHIBITED, and that
// policy refuses every request unconditionally — there is no loopback
// exemption (the localhost list in ManagedWebAccess only governs the
// http→https upgrade). So a run replaying terminology from fhirlint's local
// server cannot use it: the block would cut off the replay server too.
//
// The guarantee therefore differs by mode, and the caller says which one is in
// force rather than leaving the user to guess.
func blocksJARNetwork(offline bool, terminologyServer string) bool {
	return offline && terminologyServer == ""
}

// checkOptionsSupported rejects options the JAR in use is too old to
// understand. An unknown parameter makes the validator exit without producing
// output; the error now carries what it printed (#351), but a picocli stack
// trace is still a poor way to learn that a pinned JAR is the reason.
//
// An empty or unorderable version is not treated as evidence: better to let the
// run proceed and fail upstream than to refuse on a guess.
func checkOptionsSupported(opts Options, jarVersion string) error {
	if jarVersion == "" {
		return nil
	}
	if opts.CodeSystemSizeLimit != nil {
		if err := requireVersion(jarVersion, minCodeSystemSizeLimitVersion, "--codesystem-size-limit"); err != nil {
			return err
		}
	}
	if opts.UnknownCSCauseErrors {
		if err := requireVersion(jarVersion, minUnknownCSCauseErrorsVersion, "--unknown-codesystems-cause-errors"); err != nil {
			return err
		}
	}
	if opts.Ecosystem != "" {
		if err := requireVersion(jarVersion, MinEcosystemVersion, "a terminology recording with registry routing"); err != nil {
			return err
		}
	}
	if blocksJARNetwork(opts.Offline, opts.TerminologyServer) {
		if err := requireVersion(jarVersion, minNoHTTPAccessVersion, "--offline"); err != nil {
			return err
		}
	}
	return nil
}

// RunValidatorVersion reports the version of the JAR a run with opts executes,
// for a report to say what produced it. See VersionFor.
func RunValidatorVersion(opts Options) string {
	return VersionFor(opts.JARPath, opts.ValidatorVersion)
}

// VersionFor reports the version of the validator a command will execute: the
// manifest of jarPath (--jar / FHIRLINT_JAR) when one is set, otherwise the
// pin, otherwise whatever is cached. Empty when it cannot be told, never a
// placeholder — a caller should omit or skip rather than record "unknown".
//
// Everything that records or compares the validator version goes through
// this: the report, the lock file, a tx recording's manifest, the replay drift
// check, qualify and the result cache key. ValidatorVersion alone answers a
// different question — what is in the cache — and asking it with --jar set
// wrote the cached version into the lock and served a cached result from
// another validator (#450).
func VersionFor(jarPath, pinned string) string {
	v := ""
	if jarPath != "" {
		v = jarVersion(jarPath)
	} else {
		v = EffectiveValidatorVersion(pinned)
	}
	if v == "unknown" {
		return ""
	}
	return v
}

// jarVersion reports the version of the JAR this run actually executes.
//
// ValidatorVersion() answers a different question — what is in the cache — and
// a run started with --jar or FHIRLINT_JAR does not execute that file. Asking
// the cache there produces a version guard that refuses a JAR new enough to
// have the flag, which is the most annoying way for a guard to be wrong.
func jarVersion(jarPath string) string {
	cachedPath, err := cache.JARPath()
	if err == nil && jarPath == cachedPath {
		return ValidatorVersion()
	}
	if v := versionFromJARManifest(jarPath); v != "" {
		return v
	}
	// Unknown rather than the cache's answer: an unreadable manifest must not
	// be reported as some other JAR's version.
	return ""
}

// requireVersion rejects a flag the JAR in use is too old to understand. An
// unorderable version is not treated as evidence.
func requireVersion(jarVersion, minVersion, flag string) error {
	cmp, ok := igaudit.CompareVersions(jarVersion, minVersion)
	if !ok || cmp >= 0 {
		return nil
	}
	return fmt.Errorf(
		"%s needs validator %s or newer, but the JAR in use is %s — run 'fhirlint update', or drop the flag",
		flag, minVersion, jarVersion)
}

// allowedBestPractice lists the values the HL7 validator JAR accepts for -best-practice.
var allowedBestPractice = []string{"ignore", "hint", "warning", "error"}

// validateBestPractice returns an error when value is not in allowedBestPractice.
// An empty value means "use JAR default" and is always valid.
func validateBestPractice(value string) error {
	if value == "" {
		return nil
	}
	for _, v := range allowedBestPractice {
		if value == v {
			return nil
		}
	}
	return fmt.Errorf("unknown --best-practice value %q — allowed: %s", value, strings.Join(allowedBestPractice, ", "))
}

// warnInsecureTerminologyServer writes a warning to w when the terminology server URL
// uses HTTP and the user has not suppressed the warning with AllowInsecureTx.
func warnInsecureTerminologyServer(w io.Writer, opts Options) {
	if opts.AllowInsecureTx || !strings.HasPrefix(opts.TerminologyServer, "http://") {
		return
	}
	_, _ = fmt.Fprintln(w, "warning: terminology server URL uses HTTP — data will be transmitted unencrypted.")
	_, _ = fmt.Fprintln(w, "Use HTTPS or suppress this warning with --allow-insecure-tx.")
}

// WatchConfig carries the three watch-mode settings.
//
// Grouped rather than passed positionally because two of them are millisecond
// counts: RunWatch(paths, opts, "all", 500, 100) is a call nobody can read, and
// transposing the two costs a debugging session rather than a compile error
// (#425).
type WatchConfig struct {
	Mode string // "single" or "all"

	// ScanDelayMS is --watch-interval. 0 leaves the JAR's default in place.
	ScanDelayMS int

	// SettleTimeMS is --watch-settle-time. 0 leaves the JAR's default in place.
	SettleTimeMS int
}

// watchArgs is the watch-mode half of the JAR's argument list, split out from
// RunWatch so it can be asserted without starting a JVM (#405).
//
// The validator has exactly three watch options and fhirlint now sends all of
// them. The two delays do different jobs and neither substitutes for the other:
//
//   - -watch-scan-delay (fhirlint's --watch-interval, default 1000ms) is how
//     often the validator looks at the content to decide to run again.
//   - -watch-settle-time (--watch-settle-time, default 100ms) is how long it
//     waits after seeing a change before revalidating. Raising it is what helps
//     when a generator writes a directory — SUSHI rewriting fsh-generated/, an
//     IG build emitting hundreds of files — and the default debounce starts a
//     run against a half-written tree. Raising the scan delay does not help
//     there: it only notices the change later, then still settles for 100ms.
//
// The names differ from fhirlint's, and the validator's are the ones that have
// to be sent. It never had a -watch-interval — not in the picocli options, and
// not in the Params.java they replaced, which already knew exactly -watch-mode,
// -watch-scan-delay and -watch-settle-time. picocli rejects an unknown option
// outright, so getting this wrong does not degrade watch mode, it ends the run
// before the first file is read.
func watchArgs(w WatchConfig) []string {
	args := []string{"-watch-mode", w.Mode}
	if w.ScanDelayMS > 0 {
		args = append(args, "-watch-scan-delay", strconv.Itoa(w.ScanDelayMS))
	}
	if w.SettleTimeMS > 0 {
		args = append(args, "-watch-settle-time", strconv.Itoa(w.SettleTimeMS))
	}
	return args
}

// RunWatch starts the JAR in watch mode and blocks until the process is killed (Ctrl-C).
// The JAR prints results directly to stdout/stderr — no structured output is captured.
func RunWatch(inputPaths []string, opts Options, w WatchConfig) error {
	if err := validateExtraArgs(opts.ExtraArgs); err != nil {
		return err
	}
	if err := validateFHIRVersion(opts.FHIRVersion); err != nil {
		return err
	}
	if err := validateBestPractice(opts.BestPractice); err != nil {
		return err
	}
	if err := validateExpansionParameters(opts.ExpansionParameters); err != nil {
		return err
	}
	if err := validateSnomedEdition(opts.SnomedEdition); err != nil {
		return err
	}

	if err := requireCachedJAR(opts.Offline, opts.JARPath); err != nil {
		return err
	}
	jarPath, err := EnsureJAR(opts.JARPath, opts.ValidatorVersion)
	if err != nil {
		return err
	}
	if err := checkOptionsSupported(opts, jarVersion(jarPath)); err != nil {
		return err
	}

	warnInsecureTerminologyServer(os.Stderr, opts)
	args := append(buildArgs(jarPath, inputPaths, "", opts), watchArgs(w)...)

	cmd := exec.Command("java", args...) //nolint:gosec // intentional: runs java with user-controlled paths
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Run validates a single file and returns its result.
func Run(inputPath string, opts Options) (*Result, error) {
	results, err := RunMultiple([]string{inputPath}, opts)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("validator produced no result for %s", inputPath)
	}
	return results[0], nil
}

// RunMultiple validates all inputPaths in a single JVM invocation.
// For directories, this avoids repeated JVM startup and terminology load overhead.
func RunMultiple(inputPaths []string, opts Options) ([]*Result, error) {
	if len(inputPaths) == 0 {
		return nil, nil
	}

	if err := validateExtraArgs(opts.ExtraArgs); err != nil {
		return nil, err
	}
	if err := validateFHIRVersion(opts.FHIRVersion); err != nil {
		return nil, err
	}
	if err := validateBestPractice(opts.BestPractice); err != nil {
		return nil, err
	}
	if err := validateExpansionParameters(opts.ExpansionParameters); err != nil {
		return nil, err
	}
	if err := validateSnomedEdition(opts.SnomedEdition); err != nil {
		return nil, err
	}

	if err := requireCachedJAR(opts.Offline, opts.JARPath); err != nil {
		return nil, err
	}
	jarPath, err := EnsureJAR(opts.JARPath, opts.ValidatorVersion)
	if err != nil {
		return nil, err
	}
	if err := checkOptionsSupported(opts, jarVersion(jarPath)); err != nil {
		return nil, err
	}

	warnInsecureTerminologyServer(os.Stderr, opts)

	// One deadline for the whole run, re-runs after a crash included: --timeout
	// bounds what the user waits, not each JVM.
	ctx := context.Background()
	var cancel context.CancelFunc = func() {}
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
	}
	defer cancel()

	catalog := messageCatalogFor(jarPath)

	// When the validator throws on one file it exits without writing output
	// for any of them. Rather than lose every file's findings to that one
	// (#471), report the file it crashed on and run the rest again in a new
	// JVM — those before it too, which it validated but never wrote out.
	results := make([]*Result, len(inputPaths))
	pending := make([]int, len(inputPaths))
	for i := range pending {
		pending[i] = i
	}
	crashes := 0
	for len(pending) > 0 {
		paths := make([]string, len(pending))
		for j, i := range pending {
			paths[j] = inputPaths[i]
		}

		out, err := runJAR(ctx, jarPath, paths, opts)
		if err != nil {
			return nil, err
		}

		if out.timedOut {
			if crashes == 0 {
				return nil, fmt.Errorf("validator timed out after %s — use --timeout to increase the limit", formatDuration(opts.Timeout))
			}
			markNotValidated(results, inputPaths, pending, fmt.Sprintf(
				"--timeout (%s) ran out while re-running the files after a validator crash", formatDuration(opts.Timeout)))
			break
		}

		read, err := readRun(out, paths, opts, catalog)
		if err != nil {
			return nil, err
		}

		if rs := read.results; rs != nil {
			if crashes == 0 {
				return rs, nil
			}
			for j, i := range pending {
				if j < len(rs) {
					results[i] = rs[j]
				}
			}
			markNotValidated(results, inputPaths, pending, "the validator returned no result for this file")
			break
		}

		j := read.crashed
		crashed := pending[j]
		results[crashed] = crashResult(inputPaths[crashed], read.exception)
		crashes++
		pending = append(pending[:j:j], pending[j+1:]...)

		if len(pending) > 0 && crashes >= maxValidatorCrashes {
			markNotValidated(results, inputPaths, pending, fmt.Sprintf(
				"the validator crashed on %d files in this run, so fhirlint stopped re-running it", crashes))
			break
		}
		if len(pending) > 0 {
			fmt.Fprint(os.Stderr, crashSummary(inputPaths[crashed], len(pending)))
		}
	}
	return results, nil
}

// runReading is what one validator process means for the files it was given:
// either their results, or the file it crashed on.
type runReading struct {
	results   []*Result // the JAR wrote output; one per path
	crashed   int       // otherwise: the index in paths of the file it threw on
	exception string    // and the first line it logged after that file
}

// readRun interprets what one validator process left behind. It is everything
// between the process and the re-run loop in RunMultiple, kept apart so that
// the recordings of real JAR runs in testdata/validator-output go through the
// same code a live run does (#715). It does not handle a timeout: that is
// decided before there is output to read.
func readRun(out jarRun, paths []string, opts Options, catalog *messageCatalog) (runReading, error) {
	if len(out.json) > 0 {
		rs, err := parseOutputWith(out.json, paths, out.diagnostics(), catalog)
		if err != nil {
			return runReading{}, err
		}
		attachSnapshotFailures(rs, snapshotFailures(out.stdout, paths))
		attachDurations(rs, fileDurations(out.stdout, paths))
		attachImplicitPackages(rs, implicitPackages(out.stdout, paths))
		return runReading{results: rs}, nil
	}

	// The recognisers look at both streams: which one carries a given
	// message is the JAR's business and has changed between releases.
	combined := out.stderr + "\n" + out.stdout
	if err := oomError(combined); err != nil {
		return runReading{}, err
	}
	if err := txUnreachableError(combined, opts); err != nil {
		return runReading{}, err
	}

	j, exception, ok := crashedFile(out.stdout, paths)
	if !ok || !out.failed {
		// Nothing recognised. Say the validator produced no result — which
		// is what we know — rather than asserting a crash, and show what
		// it did say instead of leaving the user with an empty stderr.
		return runReading{}, fmt.Errorf("validator produced no result\nfiles: %v\n%s", paths, out.diagnostics())
	}
	return runReading{crashed: j, exception: exception}, nil
}

// markNotValidated gives every file in pending that has no result yet one
// saying why it was not validated.
func markNotValidated(results []*Result, inputPaths []string, pending []int, reason string) {
	for _, i := range pending {
		if results[i] == nil {
			results[i] = notValidatedResult(inputPaths[i], reason)
		}
	}
}

// jarRun is what one validator process left behind.
type jarRun struct {
	json           []byte
	stdout, stderr string
	failed         bool // non-zero exit
	timedOut       bool
}

func (r jarRun) diagnostics() string { return jarDiagnostics(r.stdout, r.stderr) }

// runJAR runs the validator once over paths. Only fhirlint's own failures are
// errors; what the validator did is in the jarRun.
func runJAR(ctx context.Context, jarPath string, paths []string, opts Options) (jarRun, error) {
	// Write JSON output to a temp file to avoid mixing with validator log output.
	tmpFile, err := os.CreateTemp("", "fhirlint-result-*.json")
	if err != nil {
		return jarRun{}, fmt.Errorf("creating temp output file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return jarRun{}, fmt.Errorf("closing temp output file: %w", err)
	}
	defer func() { _ = os.Remove(tmpFile.Name()) }()

	args := buildArgs(jarPath, paths, tmpFile.Name(), opts)

	// Both streams, because the validator uses stdout for everything — its
	// banner, its progress, and the exception it dies on. Reporting only
	// stderr is why a JAR-side failure used to arrive as "produced no output"
	// with nothing after it (#351).
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "java", args...) //nolint:gosec // intentional: runs java with user-controlled input paths
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	// Non-zero exit is expected when validation finds errors — not a tool failure.
	runErr := cmd.Run()

	if ctx.Err() == context.DeadlineExceeded {
		return jarRun{timedOut: true}, nil
	}

	jsonBytes, err := os.ReadFile(tmpFile.Name())
	if err != nil {
		return jarRun{}, fmt.Errorf("reading validator output: %w", err)
	}
	return jarRun{
		json:   jsonBytes,
		stdout: stdoutBuf.String(),
		stderr: stderrBuf.String(),
		failed: runErr != nil,
	}, nil
}

// txCapabilityFailure is the sentence the validator emits when it cannot read a
// terminology server's capability statement — the first thing it asks for, so
// this is what an unreachable server looks like whatever the underlying cause.
// It covers a refused connection, an unresolvable host and a proxy that is not
// answering; only the detail after the colon differs.
const txCapabilityFailure = "Error fetching the server's capability statement"

// DefaultTerminologyServer is the server the validator uses when none is given.
// Recording and replay need to name it explicitly, so it cannot stay implicit
// in the JAR's own defaults.
const DefaultTerminologyServer = "https://tx.fhir.org"

// DefaultTerminologyEndpoint returns the versioned base URL the validator would
// use for a FHIR version when no -tx is given.
//
// The distinction matters for recording: the JAR appends a version path to its
// own default (tx.fhir.org/r4/metadata) but uses an explicit -tx URL verbatim.
// Pointing the JAR at a local recorder therefore means reconstructing the path
// it would otherwise have used, or every proxied request 404s.
//
// The path per release comes from FHIRVersions, where R4B maps to /r4 rather
// than the /r4b that tx.fhir.org does not serve. An unrecognised version — one
// that never passed validateFHIRVersion — falls back to /r4, which is what this
// function has always answered for anything it did not recognise.
func DefaultTerminologyEndpoint(fhirVersion string) string {
	if v, ok := LookupFHIRVersion(fhirVersion); ok {
		return DefaultTerminologyServer + v.TxPath
	}
	return DefaultTerminologyServer + "/r4"
}

// terminologyRoutingSince is the first validator release that routes
// terminology requests through the tx registry when no -tx is given, sending
// e.g. the German SNOMED CT edition to tx.fhir.de rather than tx.fhir.org.
// 6.2.8 is the first tag whose TerminologyClientManager queries tx-reg; routing
// was observed on 6.10.3 and 7.0.1 (#465).
const terminologyRoutingSince = "6.2.8"

// RoutesTerminology reports whether validator version routes terminology
// requests to several servers when run without -tx. With an explicit -tx, as
// in recording and replay, it sends them all there instead, so such runs can
// differ from live ones. An unknown or unorderable version reports false: it
// is not evidence either way.
func RoutesTerminology(version string) bool {
	cmp, ok := igaudit.CompareVersions(version, terminologyRoutingSince)
	return ok && cmp >= 0
}

// txUnreachableError turns an unreachable terminology server into an
// explanation instead of "the JAR may have crashed". The JAR did not crash: it
// could not reach the server it needs for code and value-set checks, and the
// three ways out are not obvious from a Java stack trace.
func txUnreachableError(stderr string, opts Options) error {
	idx := strings.Index(stderr, txCapabilityFailure)
	if idx < 0 {
		return nil
	}

	server := opts.TerminologyServer
	if server == "" {
		server = DefaultTerminologyServer + " (the default)"
	}
	detail := strings.TrimSpace(stderr[idx+len(txCapabilityFailure):])
	detail = strings.TrimSpace(strings.TrimPrefix(detail, ":"))
	if i := strings.IndexAny(detail, "\r\n"); i >= 0 {
		detail = detail[:i]
	}

	// An SSRF refusal is not an unreachable server, and the generic advice
	// below does not apply to it: no proxy helps, the URL was not wrong, and
	// the server answers fine. Tell those apart (#386).
	if strings.Contains(detail, ssrfRefusal) {
		return ssrfRefusedError(server, detail, opts)
	}

	fmt.Fprintf(os.Stderr, "Cannot reach the terminology server %s.\n", server)
	// For an unresolvable host the detail is just the hostname, which the line
	// above already named — printing it again reads like a mistake.
	if detail != "" && !strings.Contains(server, detail) {
		fmt.Fprintf(os.Stderr, "  %s\n", detail)
	}
	fmt.Fprintln(os.Stderr, "The validator needs it to check codes and value sets. Either:")
	fmt.Fprintln(os.Stderr, "  --proxy / --https-proxy       if this network requires a proxy")
	fmt.Fprintln(os.Stderr, "  --terminology-server <url>    point at a reachable server")
	fmt.Fprintln(os.Stderr, "  --no-terminology-server       validate without terminology checks")
	return errors.New("terminology server unreachable")
}

// ssrfRefusal is how the validator words a destination its SSRF protection
// blocks. Added in 6.10.0, alongside the protection itself.
const ssrfRefusal = "Refusing to fetch from non-https URL"

// ssrfRefusedError explains a destination the validator blocked on principle.
//
// The server is reachable; the validator declined to talk to it because the URL
// is plain HTTP, or resolves onto a private network, or both. Someone pointing
// at a local terminology server means to do exactly that.
func ssrfRefusedError(server, detail string, opts Options) error {
	fmt.Fprintf(os.Stderr, "The validator refused to contact %s.\n", server)
	fmt.Fprintf(os.Stderr, "  %s\n", detail)
	fmt.Fprintln(os.Stderr,
		"This is not a connection failure. Validator 6.10.0 and later block plain HTTP\n"+
			"and private-network destinations, so a proxy or a different URL will not help.")
	if opts.AllowInsecureTx {
		// Already opted in and still refused: the exemption did not reach the
		// JAR, which is a fhirlint problem rather than a user one.
		fmt.Fprintln(os.Stderr,
			"\n--allow-insecure-tx was given but the exemption did not take effect.\n"+
				"Check whether a -fhir-settings argument of your own is overriding it.")
	} else {
		fmt.Fprintln(os.Stderr,
			"\nIf this is your own terminology server and you meant to use it over HTTP:\n"+
				"  --allow-insecure-tx           exempt exactly this URL, nothing else\n"+
				"  --no-terminology-server       validate without terminology checks")
	}
	return errors.New("terminology server refused by SSRF protection")
}

// trimJavaFrames keeps the exception message and the first few stack frames,
// replacing the rest with a count. A validator stack trace runs to dozens of
// frames of HAPI internals, which pushes the one line that says what went wrong
// off the top of the terminal.
// jarDiagnosticLines bounds how much of the validator's output an error
// carries. It prints a banner and a line per loaded package before it fails, so
// the whole buffer would bury the message that matters; the failure is at the
// end.
const jarDiagnosticLines = 15

// jarDiagnostics renders what the validator said when it produced no result.
//
// Both streams are shown, labelled, because the split is not intuitive: the
// validator writes even fatal errors to stdout, and stderr is usually empty.
// Omitting an empty stream keeps the common case to one block.
func jarDiagnostics(stdout, stderr string) string {
	var b strings.Builder
	for _, s := range []struct{ name, text string }{{"stdout", stdout}, {"stderr", stderr}} {
		trimmed := strings.TrimSpace(s.text)
		if trimmed == "" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", s.name, tailLines(trimJavaFrames(trimmed), jarDiagnosticLines))
	}
	if b.Len() == 0 {
		return "the validator wrote nothing to stdout or stderr"
	}
	return strings.TrimRight(b.String(), "\n")
}

// tailLines keeps the last n lines, noting what it dropped so the output is not
// silently partial.
func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	kept := lines[len(lines)-n:]
	return fmt.Sprintf("(%d earlier line(s) omitted)\n%s", len(lines)-n, strings.Join(kept, "\n"))
}

func trimJavaFrames(stderr string) string {
	const keep = 3
	lines := strings.Split(stderr, "\n")
	var out []string
	frames, dropped := 0, 0
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimRight(l, "\r"), "\tat ") {
			frames++
			if frames > keep {
				dropped++
				continue
			}
		}
		out = append(out, l)
	}
	if dropped > 0 {
		out = append(out, fmt.Sprintf("\t… %d more frames", dropped))
	}
	return strings.Join(out, "\n")
}

// oomHint is printed when the JVM runs out of memory. It names
// JDK_JAVA_OPTIONS because the java launcher reads that one (Java 9+) and
// ignores JAVA_OPTS, which only start scripts such as Tomcat's pass on (#470).
// JAVA_TOOL_OPTIONS would work too but prints "Picked up …" on every start.
const oomHint = "Java ran out of memory while validating. Try increasing the heap size:\n" +
	`  JDK_JAVA_OPTIONS="-Xmx2g" fhirlint validate`

func oomError(stderr string) error {
	if strings.Contains(stderr, "OutOfMemoryError") {
		fmt.Fprintln(os.Stderr, oomHint)
		return errors.New("out of memory")
	}
	return nil
}

// parseOutput handles both single OperationOutcome (one file) and Bundle (multiple files).
// diagnostics is what the validator said, rendered by jarDiagnostics: both
// streams, labelled and bounded. It is only ever shown when something failed.
func parseOutput(data []byte, inputPaths []string, diagnostics string) ([]*Result, error) {
	return parseOutputWith(data, inputPaths, diagnostics, nil)
}

// parseOutputWith is parseOutput with the message catalog of the JAR that
// produced data, used to recover message ids the validator left out (#449).
// A nil catalog recovers nothing.
func parseOutputWith(data []byte, inputPaths []string, diagnostics string, c *messageCatalog) ([]*Result, error) {
	var peek struct {
		ResourceType string `json:"resourceType"`
	}
	if err := json.Unmarshal(data, &peek); err != nil {
		return nil, fmt.Errorf("parsing validator output: %w\nraw: %s\n%s", err, data, diagnostics)
	}

	switch peek.ResourceType {
	case "OperationOutcome":
		var oo operationOutcome
		if err := json.Unmarshal(data, &oo); err != nil {
			return nil, fmt.Errorf("parsing OperationOutcome: %w\nraw: %s\n%s", err, data, diagnostics)
		}
		filename := ""
		if len(inputPaths) > 0 {
			filename = inputPaths[0]
		}
		return []*Result{toResultWith(oo, filename, c)}, nil

	case "Bundle":
		var bundle struct {
			Entry []struct {
				FullURL  string           `json:"fullUrl"`
				Resource operationOutcome `json:"resource"`
			} `json:"entry"`
		}
		if err := json.Unmarshal(data, &bundle); err != nil {
			return nil, fmt.Errorf("parsing Bundle: %w\nraw: %s\n%s", err, data, diagnostics)
		}
		results := make([]*Result, len(bundle.Entry))
		for i, entry := range bundle.Entry {
			// Use positional mapping: entry[i] corresponds to inputPaths[i].
			filename := ""
			if i < len(inputPaths) {
				filename = inputPaths[i]
			} else {
				filename = strings.TrimPrefix(entry.FullURL, "file://")
			}
			results[i] = toResultWith(entry.Resource, filename, c)
		}
		return results, nil

	default:
		return nil, fmt.Errorf("unexpected resourceType %q in validator output\n%s", peek.ResourceType, diagnostics)
	}
}

// formatDuration formats a duration for display, removing redundant zero components
// (e.g. "5m0s" → "5m", "1h0m0s" → "1h").
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2] // "5m0s" → "5m"
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2] // "1h0m" → "1h"
	}
	return s
}

// extValidatorVersion is the extension the validator adds to each
// OperationOutcome from 7.0.0 on (hapifhir/org.hl7.fhir.core#2459), carrying
// the same version/build line it logs at start-up. There was no 6.10.5: the
// release that shipped it was the 7.0.0 major.
const extValidatorVersion = "http://hl7.org/fhir/tools/StructureDefinition/validator-version"

// buildAge is the trailing "(19 hours old)" of the validator's build line:
// VersionUtil.getDurationSinceBuild, which formats days, hours, mins or ms
// (Utilities.describeDuration) and gives "??" when the build time does not
// parse. Negative under clock skew, so the sign is allowed.
var buildAge = regexp.MustCompile(`\s*\((?:-?\d+ (?:days|hours|mins|ms) old|\?\?)\)\s*$`)

// stableBuildLine drops the JAR's age from its build line. The age is the time
// between the build and this run, so it made two runs with the same JAR and the
// same input write different reports — breaking committed and golden reports,
// report diffs, and every SARIF upload (#452). Version, Git SHA and build
// timestamp stay: those identify the JAR.
func stableBuildLine(s string) string {
	return buildAge.ReplaceAllString(strings.TrimSpace(s), "")
}

func toResult(oo operationOutcome, filename string) *Result {
	return toResultWith(oo, filename, nil)
}

func toResultWith(oo operationOutcome, filename string, c *messageCatalog) *Result {
	valid := true
	issues := make([]Issue, 0, len(oo.Issue))

	build := ""
	for _, ext := range oo.Extension {
		if ext.URL == extValidatorVersion {
			build = stableBuildLine(ext.ValueString)
		}
	}

	for _, i := range oo.Issue {
		if i.Severity == "error" || i.Severity == "fatal" {
			valid = false
		}

		location := strings.Join(i.Expression, ", ")
		line, col := 0, 0
		messageID := ""

		for _, ext := range i.Extension {
			switch ext.URL {
			case "http://hl7.org/fhir/StructureDefinition/operationoutcome-issue-line":
				line = ext.ValueInteger
			case "http://hl7.org/fhir/StructureDefinition/operationoutcome-issue-col":
				col = ext.ValueInteger
			case "http://hl7.org/fhir/StructureDefinition/operationoutcome-message-id":
				messageID = ext.ValueCode
			}
		}

		loc := location
		if line > 0 {
			loc = fmt.Sprintf("%s (line %d, col %d)", location, line, col)
		}

		// Recover a missing id from the untrimmed text: the template describes
		// what the validator wrote, not fhirlint's shortened form of it.
		inferred := false
		if messageID == "" {
			if id := c.infer(i.Details.Text); id != "" {
				messageID, inferred = id, true
			}
		}

		issues = append(issues, Issue{
			Severity:          i.Severity,
			Message:           trimFetchErrorBody(i.Details.Text),
			Location:          loc,
			MessageID:         messageID,
			MessageIDInferred: inferred,
		})
	}

	return &Result{
		Filename:       filename,
		SourcePath:     filename,
		Valid:          valid,
		Issues:         issues,
		ValidatorBuild: build,
	}
}
