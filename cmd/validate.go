// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fhirlint/fhirlint/internal/baseline"
	"github.com/fhirlint/fhirlint/internal/cache"
	"github.com/fhirlint/fhirlint/internal/coverage"
	"github.com/fhirlint/fhirlint/internal/igbaseline"
	"github.com/fhirlint/fhirlint/internal/iglock"
	"github.com/fhirlint/fhirlint/internal/input"
	"github.com/fhirlint/fhirlint/internal/jarsettings"
	"github.com/fhirlint/fhirlint/internal/lint"
	"github.com/fhirlint/fhirlint/internal/localig"
	"github.com/fhirlint/fhirlint/internal/ndjson"
	"github.com/fhirlint/fhirlint/internal/pkgindex"
	"github.com/fhirlint/fhirlint/internal/profiles"
	"github.com/fhirlint/fhirlint/internal/redact"
	"github.com/fhirlint/fhirlint/internal/refcheck"
	"github.com/fhirlint/fhirlint/internal/reporter"
	"github.com/fhirlint/fhirlint/internal/resultcache"
	"github.com/fhirlint/fhirlint/internal/rules"
	"github.com/fhirlint/fhirlint/internal/suppress"
	"github.com/fhirlint/fhirlint/internal/txauth"
	"github.com/fhirlint/fhirlint/internal/txreplay"
	"github.com/fhirlint/fhirlint/internal/validator"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/tidwall/gjson"
	"go.yaml.in/yaml/v3"
)

const defaultFHIRVersion = validator.DefaultFHIRVersion

// errValidationFailed is returned by checkExitCode when issues exceed the
// --fail-on threshold. Using a sentinel instead of os.Exit allows deferred
// temp-file cleanup to run before the process exits.
var errValidationFailed = errors.New("validation failed")

// configOverride is a single entry in the overrides: config key.
// Matching overrides are merged on top of the global config for each file.
type configOverride struct {
	Files        []string        // gitignore-style glob patterns
	IGs          []string        // appended to global IGs for matching files
	Profiles     []string        // appended to global profiles for matching files
	BestPractice string          // replaces global best-practice for matching files
	Severity     string          // filters issues to this level and above for matching files
	FailOn       string          // "never" = matching files don't contribute to the exit code
	Suppress     []suppress.Rule // additional suppress rules for matching files
}

var (
	flagProfile                  []string
	flagIG                       []string
	flagFHIRVersion              string
	flagFormat                   []string
	flagOutput                   string
	flagSeverity                 string
	flagFailOn                   string
	flagURLs                     []string
	flagExtract                  string
	flagIgnore                   []string
	flagNoTerminologyServer      bool
	flagTerminologyServer        string
	flagBestPractice             string
	flagTxCache                  string
	flagLocale                   string
	flagLanguage                 string
	flagAllowExampleURLs         bool
	flagAllowInsecureTx          bool
	flagExclude                  []string
	flagTxLog                    string
	flagExpansionParameters      string
	flagPackageBaseline          bool
	flagJurisdiction             string
	flagSnomedEdition            string
	flagDisplayIssuesAreWarnings bool
	flagUnknownCSCauseErrors     bool
	flagPO                       []string
	flagMaxWarnings              int
	flagWatch                    string
	flagWatchInterval            int
	flagWatchSettleTime          int
	flagSuppress                 []string
	flagShowSuppressed           bool
	flagExtractEach              string
	flagCodeSystem               []string
	flagValueSet                 []string
	flagCache                    bool
	flagCacheDir                 string
	flagTimeout                  string
	flagValidationTimeout        string
	flagProxy                    string
	flagHTTPSProxy               string
	flagMaxMessages              int
	flagCodeSystemSizeLimit      int
	flagOffline                  bool
	flagURLTimeout               string
	flagLock                     bool
	flagGenerateBaseline         string
	flagBaseline                 string
	flagBundleEntries            bool
	flagSkipNonFHIR              bool
	flagValidatorArg             []string
	flagRequireSuppressReason    bool
	flagShowSource               bool
	flagRedact                   bool
	flagGroup                    bool
	flagSlowest                  int
	flagQuiet                    bool
	flagNoColor                  bool
	flagRulesFile                string
	flagCheckReferences          bool
	flagSince                    string
	flagTxOffline                bool
	flagTxDir                    string
	flagServer                   string
)

var validateCmd = &cobra.Command{
	Use:   "validate [file-or-dir...]",
	Short: "Validate FHIR resource(s)",
	Long: `Validate one or more FHIR resources against profiles and implementation guides.

Input sources (pick one):
  validate patient.json                              file
  validate a.json b.json ./fhir/                     several files and/or directories
  validate ./fhir/                                   directory (all .json/.xml files)
  cat patient.json | validate                        stdin
  validate --url https://...                         HTTP endpoint (repeatable)
  validate api.json --extract-each "$.medications"   each element of a JSON array`,
	Args:         cobra.ArbitraryArgs,
	RunE:         runValidate,
	SilenceUsage: true,
}

func init() {
	validateCmd.Flags().StringArrayVarP(&flagProfile, "profile", "p", nil,
		"Profile alias or URL (repeatable). See: fhirlint profiles")
	validateCmd.Flags().StringArrayVar(&flagIG, "ig", nil,
		"Implementation guide package, e.g. kbv.basis#1.5.0 (repeatable)")
	validateCmd.Flags().StringArrayVar(&flagCodeSystem, "codesystem", nil,
		"Local FHIR CodeSystem JSON file to load without a full IG package (repeatable)")
	validateCmd.Flags().StringArrayVar(&flagValueSet, "valueset", nil,
		"Local FHIR ValueSet JSON file to load without a full IG package (repeatable)")
	validateCmd.Flags().BoolVar(&flagCache, "cache", false,
		"Cache validation results per file hash to skip unchanged files on subsequent runs")
	validateCmd.Flags().StringVar(&flagCacheDir, "cache-dir", "",
		"Directory for result cache (default: ~/.fhirlint/result-cache/)")
	validateCmd.Flags().StringVar(&flagFHIRVersion, "fhir-version", defaultFHIRVersion,
		"FHIR version ("+validator.FHIRVersionList()+")")
	validateCmd.Flags().StringArrayVarP(&flagFormat, "format", "f", []string{"terminal"},
		"Output format: terminal, json, html, junit, sarif, markdown, codeclimate, github (repeatable)")
	validateCmd.Flags().StringVarP(&flagOutput, "output", "o", "",
		"Output file for json/html (stdout if omitted)")
	validateCmd.Flags().StringVarP(&flagSeverity, "severity", "s", "information",
		"Minimum severity to show: information, warning, error")
	validateCmd.Flags().StringVar(&flagFailOn, "fail-on", "error",
		"Exit non-zero when issues at this level or above are found: error, warning, information, never")
	validateCmd.Flags().IntVar(&flagMaxWarnings, "max-warnings", -1,
		"Exit non-zero when warning count exceeds N (ratchet pattern; -1 disables)")
	validateCmd.Flags().StringArrayVar(&flagURLs, "url", nil,
		"Fetch and validate a resource from an HTTP endpoint (repeatable)")
	validateCmd.Flags().StringVar(&flagExtract, "extract", "",
		"JSONPath to extract from the response before validating (e.g. $.entry[0].resource)")
	validateCmd.Flags().StringVar(&flagExtractEach, "extract-each", "",
		"JSONPath to an array — validates each element as a separate FHIR resource (mutually exclusive with --extract)")
	validateCmd.Flags().StringArrayVar(&flagIgnore, "ignore", nil,
		"JSONPath field(s) to remove before validating (repeatable, e.g. $.meta.tag)")
	validateCmd.Flags().BoolVar(&flagNoTerminologyServer, "no-terminology-server", false,
		"Disable terminology server — no data is sent to tx.fhir.org")
	validateCmd.Flags().StringVar(&flagTerminologyServer, "terminology-server", "",
		"Custom terminology server URL (default: https://tx.fhir.org)")
	validateCmd.Flags().BoolVar(&flagAllowInsecureTx, "allow-insecure-tx", false,
		"Suppress warning when terminology server URL uses HTTP instead of HTTPS")
	validateCmd.Flags().StringArrayVar(&flagExclude, "exclude", nil,
		"Exclude files or directories matching pattern (repeatable, gitignore-style)")
	validateCmd.Flags().StringVar(&flagBestPractice, "best-practice", "",
		"Best-practice constraint handling: ignore, hint, warning, error (default: warning)")
	validateCmd.Flags().StringVar(&flagTxCache, "tx-cache", "",
		"Terminology cache directory (pass n/a to disable, useful with actions/cache in CI)")
	validateCmd.Flags().StringVar(&flagTxLog, "tx-log", "",
		"Write terminology server request log to this file (for debugging and auditing)")
	validateCmd.Flags().StringVar(&flagExpansionParameters, "expansion-parameters", "",
		"Parameters resource pinning code system and value set versions, e.g. ICD-10-GM 2026")
	validateCmd.Flags().BoolVar(&flagPackageBaseline, "package-baseline", false,
		"Trust an IG package's own QA baseline: resources it already records errors for do not fail the run")
	validateCmd.Flags().StringVar(&flagLocale, "locale", "",
		"Locale for validation messages, e.g. de, fr (default: system locale)")
	validateCmd.Flags().StringVar(&flagLanguage, "language", "",
		"Language that coding displays are checked against, e.g. de-DE (not the message language, see --locale)")
	validateCmd.Flags().BoolVar(&flagAllowExampleURLs, "allow-example-urls", false,
		"Suppress warnings about example.org and similar placeholder URLs")
	validateCmd.Flags().StringVar(&flagJurisdiction, "jurisdiction", "",
		"Jurisdiction for country-specific bindings, e.g. urn:iso:std:iso:3166#DE (default: derived from locale)")
	validateCmd.Flags().StringVar(&flagSnomedEdition, "snomed-edition", "",
		"SNOMED CT edition assumed where none is stated, as in a ValueSet include: a name such as de, intl, uk, or a module id (default: international)")
	validateCmd.Flags().BoolVar(&flagDisplayIssuesAreWarnings, "display-issues-are-warnings", false,
		"Downgrade coded-display mismatch errors to warnings")
	validateCmd.Flags().BoolVar(&flagUnknownCSCauseErrors, "unknown-codesystems-cause-errors", false,
		"Report an unknown code system, or an unknown version of one, in a required binding as an error, not a warning (validator 7.0.7 or newer)")
	validateCmd.Flags().StringArrayVar(&flagPO, "po", nil,
		"Load message translations from a .po file at runtime, e.g. validator-messages-de.po (repeatable)")
	validateCmd.Flags().StringVar(&flagWatch, "watch", "",
		"Watch for file changes and re-validate: single (changed files only) or all (all files on any change)")
	validateCmd.Flags().Lookup("watch").NoOptDefVal = "single"
	validateCmd.Flags().IntVar(&flagWatchInterval, "watch-interval", 0,
		"How often --watch looks for changes, in milliseconds (default: 1000)")
	validateCmd.Flags().IntVar(&flagWatchSettleTime, "watch-settle-time", 0,
		"How long --watch waits after a change before re-validating, in milliseconds (default: 100)")
	validateCmd.Flags().StringArrayVar(&flagSuppress, "suppress", nil,
		"Silence a known issue: type:value (repeatable). Types: messageId, constraint, expression")
	validateCmd.Flags().BoolVar(&flagShowSuppressed, "show-suppressed", false,
		"Show suppressed issues with a muted label instead of hiding them")
	validateCmd.Flags().StringVar(&flagTimeout, "timeout", "5m",
		"Timeout for the Java validator process (e.g. 30s, 5m, 1h). Set to 0 to disable.")
	// Distinct from --timeout: that one kills the JVM and yields nothing, this
	// one asks the validator to stop and hand back what it has.
	validateCmd.Flags().StringVar(&flagValidationTimeout, "validation-timeout", "",
		"Stop validating after this long and report partial results (e.g. 90s, 2m). Unset = unbounded.")
	validateCmd.Flags().IntVar(&flagMaxMessages, "max-messages", 0,
		"Stop after this many validation messages and report partial results. 0 = unbounded.")
	validateCmd.Flags().IntVar(&flagCodeSystemSizeLimit, "codesystem-size-limit",
		validator.UnsetCodeSystemSizeLimit,
		"Max codes checked per ValueSet include, ConceptMap group or CodeSystem supplement. "+
			"0 = no limit; -1 leaves the validator's own default (1000) in place.")
	validateCmd.Flags().BoolVar(&flagOffline, "offline", false,
		"Forbid all network access: use the cached JAR and cached IG packages, and block the validator's own HTTP")
	// Credentials deliberately have no flag and no config key — see
	// validator.ProxyAuthEnvVar.
	validateCmd.Flags().StringVar(&flagProxy, "proxy", "",
		"HTTP proxy for the validator's terminology calls, host:port (default: $HTTP_PROXY)")
	validateCmd.Flags().StringVar(&flagHTTPSProxy, "https-proxy", "",
		"HTTPS proxy for the validator's terminology calls, host:port (default: $HTTPS_PROXY)")
	validateCmd.Flags().StringVar(&flagURLTimeout, "url-timeout", "30s",
		"Timeout for HTTP fetches via --url (e.g. 10s, 1m). Set to 0 to disable.")
	validateCmd.Flags().BoolVar(&flagLock, "lock", false,
		"Write or update fhirlint.lock with SHA256 hashes of all resolved IG packages")
	validateCmd.Flags().StringVar(&flagGenerateBaseline, "generate-baseline", "",
		"Generate a baseline file from current issues (build always succeeds; re-run to update)")
	validateCmd.Flags().StringVar(&flagBaseline, "baseline", "",
		"Baseline file — issues recorded here are suppressed; only new issues fail the build")
	validateCmd.Flags().BoolVar(&flagBundleEntries, "bundle-entries", false,
		"Also validate each entry.resource inside a FHIR Bundle as a standalone resource")
	validateCmd.Flags().BoolVar(&flagSkipNonFHIR, "skip-non-fhir", false,
		"Skip files that are not FHIR resources instead of reporting them as errors")
	validateCmd.Flags().StringArrayVar(&flagValidatorArg, "validator-arg", nil,
		"Extra argument passed straight to the validator JAR (repeatable, unvalidated)")
	validateCmd.Flags().BoolVar(&flagRequireSuppressReason, "require-suppress-reason", false,
		"Fail when a suppression rule has no reason")
	validateCmd.Flags().BoolVar(&flagShowSource, "show-source", false,
		"Show the offending source line under each finding (terminal output only)")
	validateCmd.Flags().BoolVar(&flagRedact, "redact", false,
		"Remove message text and source lines from all reports, keeping severity, location and message ID (for reports that leave a trusted environment)")
	validateCmd.Flags().BoolVar(&flagGroup, "group", false,
		"Group repeated findings into one block each with a count (terminal output only)")
	validateCmd.Flags().IntVar(&flagSlowest, "slowest", 0,
		"After the summary, list the N files the validator took longest on (terminal output only)")
	validateCmd.Flags().BoolVarP(&flagQuiet, "quiet", "q", false,
		"Suppress per-file output for valid files; only files with issues are printed")
	validateCmd.Flags().BoolVar(&flagNoColor, "no-color", false,
		"Disable ANSI color output")
	validateCmd.Flags().StringVar(&flagRulesFile, "rules-file", "",
		"Load custom FHIRPath lint rules from a YAML file (overrides rules: in config)")
	validateCmd.Flags().BoolVar(&flagCheckReferences, "check-references", false,
		"Check that references resolve within the validated resource set (dangling-reference detection)")
	validateCmd.Flags().StringVar(&flagSince, "since", "",
		"Validate only files changed against this git ref (e.g. main), including uncommitted and untracked ones")
	validateCmd.Flags().BoolVar(&flagTxOffline, "tx-offline", false,
		"Replay terminology responses recorded by 'fhirlint tx warm' instead of contacting a server; an unrecorded request is an error")
	validateCmd.Flags().StringVar(&flagTxDir, "tx-dir", "",
		"Directory holding the terminology recording (default: "+txreplay.DefaultDir+"/)")
	validateCmd.Flags().StringVar(&flagServer, "server", "",
		"Validate via a running validator server instead of a per-run JVM (e.g. http://localhost:8080; see 'fhirlint serve')")

	registerFlagCompletions(validateCmd)
	bindValidateConfig()
}

// bindValidateConfig binds the validate flags to viper, so fhirlint.yml values
// are used as defaults; CLI flags always take precedence over config file
// values. Separate from init so tests can restore it after a viper.Reset.
func bindValidateConfig() {
	_ = viper.BindPFlag("offline", validateCmd.Flags().Lookup("offline"))
	_ = viper.BindPFlag("codesystem-size-limit", validateCmd.Flags().Lookup("codesystem-size-limit"))
	_ = viper.BindPFlag("validation-timeout", validateCmd.Flags().Lookup("validation-timeout"))
	_ = viper.BindPFlag("max-messages", validateCmd.Flags().Lookup("max-messages"))
	_ = viper.BindPFlag("proxy", validateCmd.Flags().Lookup("proxy"))
	_ = viper.BindPFlag("https-proxy", validateCmd.Flags().Lookup("https-proxy"))
	_ = viper.BindPFlag("baseline", validateCmd.Flags().Lookup("baseline"))
	_ = viper.BindPFlag("bundle-entries", validateCmd.Flags().Lookup("bundle-entries"))
	_ = viper.BindPFlag("skip-non-fhir", validateCmd.Flags().Lookup("skip-non-fhir"))
	_ = viper.BindPFlag("validator-arg", validateCmd.Flags().Lookup("validator-arg"))
	_ = viper.BindPFlag("require-suppress-reason", validateCmd.Flags().Lookup("require-suppress-reason"))
	_ = viper.BindPFlag("show-source", validateCmd.Flags().Lookup("show-source"))
	_ = viper.BindPFlag("redact", validateCmd.Flags().Lookup("redact"))
	_ = viper.BindPFlag("group", validateCmd.Flags().Lookup("group"))
	_ = viper.BindPFlag("slowest", validateCmd.Flags().Lookup("slowest"))
	_ = viper.BindPFlag("quiet", validateCmd.Flags().Lookup("quiet"))
	_ = viper.BindPFlag("no-color", validateCmd.Flags().Lookup("no-color"))
	_ = viper.BindPFlag("check-references", validateCmd.Flags().Lookup("check-references"))
	_ = viper.BindPFlag("since", validateCmd.Flags().Lookup("since"))
	_ = viper.BindPFlag("tx-offline", validateCmd.Flags().Lookup("tx-offline"))
	_ = viper.BindPFlag("tx-dir", validateCmd.Flags().Lookup("tx-dir"))
	_ = viper.BindPFlag("server", validateCmd.Flags().Lookup("server"))
	_ = viper.BindPFlag("profile", validateCmd.Flags().Lookup("profile"))
	_ = viper.BindPFlag("ig", validateCmd.Flags().Lookup("ig"))
	_ = viper.BindPFlag("fhir-version", validateCmd.Flags().Lookup("fhir-version"))
	_ = viper.BindPFlag("format", validateCmd.Flags().Lookup("format"))
	_ = viper.BindPFlag("output", validateCmd.Flags().Lookup("output"))
	_ = viper.BindPFlag("severity", validateCmd.Flags().Lookup("severity"))
	_ = viper.BindPFlag("fail-on", validateCmd.Flags().Lookup("fail-on"))
	_ = viper.BindPFlag("max-warnings", validateCmd.Flags().Lookup("max-warnings"))
	_ = viper.BindPFlag("url", validateCmd.Flags().Lookup("url"))
	_ = viper.BindPFlag("extract", validateCmd.Flags().Lookup("extract"))
	_ = viper.BindPFlag("ignore", validateCmd.Flags().Lookup("ignore"))
	_ = viper.BindPFlag("no-terminology-server", validateCmd.Flags().Lookup("no-terminology-server"))
	_ = viper.BindPFlag("terminology-server", validateCmd.Flags().Lookup("terminology-server"))
	_ = viper.BindPFlag("allow-insecure-tx", validateCmd.Flags().Lookup("allow-insecure-tx"))
	_ = viper.BindPFlag("exclude", validateCmd.Flags().Lookup("exclude"))
	_ = viper.BindPFlag("best-practice", validateCmd.Flags().Lookup("best-practice"))
	_ = viper.BindPFlag("tx-cache", validateCmd.Flags().Lookup("tx-cache"))
	_ = viper.BindPFlag("tx-log", validateCmd.Flags().Lookup("tx-log"))
	_ = viper.BindPFlag("expansion-parameters", validateCmd.Flags().Lookup("expansion-parameters"))
	_ = viper.BindPFlag("package-baseline", validateCmd.Flags().Lookup("package-baseline"))
	_ = viper.BindPFlag("locale", validateCmd.Flags().Lookup("locale"))
	_ = viper.BindPFlag("language", validateCmd.Flags().Lookup("language"))
	_ = viper.BindPFlag("allow-example-urls", validateCmd.Flags().Lookup("allow-example-urls"))
	_ = viper.BindPFlag("jurisdiction", validateCmd.Flags().Lookup("jurisdiction"))
	_ = viper.BindPFlag("snomed-edition", validateCmd.Flags().Lookup("snomed-edition"))
	_ = viper.BindPFlag("display-issues-are-warnings", validateCmd.Flags().Lookup("display-issues-are-warnings"))
	_ = viper.BindPFlag("unknown-codesystems-cause-errors", validateCmd.Flags().Lookup("unknown-codesystems-cause-errors"))
	_ = viper.BindPFlag("po", validateCmd.Flags().Lookup("po"))
	_ = viper.BindPFlag("watch", validateCmd.Flags().Lookup("watch"))
	_ = viper.BindPFlag("watch-interval", validateCmd.Flags().Lookup("watch-interval"))
	_ = viper.BindPFlag("watch-settle-time", validateCmd.Flags().Lookup("watch-settle-time"))
	_ = viper.BindPFlag("timeout", validateCmd.Flags().Lookup("timeout"))
	_ = viper.BindPFlag("url-timeout", validateCmd.Flags().Lookup("url-timeout"))
}

func runValidate(cmd *cobra.Command, args []string) error {
	if err := validator.CheckJava(); err != nil {
		return err
	}

	// Merge config file values: use CLI flag if explicitly set, otherwise fall
	// back to fhirlint.yml value, then the flag default.
	if !cmd.Flags().Changed("severity") && viper.IsSet("severity") {
		flagSeverity = viper.GetString("severity")
	}
	if !cmd.Flags().Changed("fail-on") && viper.IsSet("fail-on") {
		flagFailOn = viper.GetString("fail-on")
	}
	if !cmd.Flags().Changed("max-warnings") && viper.IsSet("max-warnings") {
		flagMaxWarnings = viper.GetInt("max-warnings")
	}
	if !cmd.Flags().Changed("fhir-version") && viper.IsSet("fhir-version") {
		flagFHIRVersion = viper.GetString("fhir-version")
	}
	if !cmd.Flags().Changed("profile") && viper.IsSet("profile") {
		flagProfile = viper.GetStringSlice("profile")
	}
	if !cmd.Flags().Changed("ig") && viper.IsSet("ig") {
		flagIG = viper.GetStringSlice("ig")
	}
	if !cmd.Flags().Changed("format") && viper.IsSet("format") {
		flagFormat = viper.GetStringSlice("format")
	}
	if !cmd.Flags().Changed("output") && viper.IsSet("output") {
		flagOutput = viper.GetString("output")
	}
	if !cmd.Flags().Changed("ignore") && viper.IsSet("ignore") {
		flagIgnore = viper.GetStringSlice("ignore")
	}
	if !cmd.Flags().Changed("extract") && viper.IsSet("extract") {
		flagExtract = viper.GetString("extract")
	}
	if !cmd.Flags().Changed("extract-each") && viper.IsSet("extract-each") {
		flagExtractEach = viper.GetString("extract-each")
	}
	if !cmd.Flags().Changed("url") && viper.IsSet("url") {
		flagURLs = viper.GetStringSlice("url")
	}
	if !cmd.Flags().Changed("no-terminology-server") && viper.IsSet("no-terminology-server") {
		flagNoTerminologyServer = viper.GetBool("no-terminology-server")
	}
	if !cmd.Flags().Changed("terminology-server") && viper.IsSet("terminology-server") {
		flagTerminologyServer = viper.GetString("terminology-server")
	}
	if !cmd.Flags().Changed("allow-insecure-tx") && viper.IsSet("allow-insecure-tx") {
		flagAllowInsecureTx = viper.GetBool("allow-insecure-tx")
	}
	if !cmd.Flags().Changed("exclude") && viper.IsSet("exclude") {
		flagExclude = viper.GetStringSlice("exclude")
	}
	if !cmd.Flags().Changed("best-practice") && viper.IsSet("best-practice") {
		flagBestPractice = viper.GetString("best-practice")
	}
	if !cmd.Flags().Changed("tx-cache") && viper.IsSet("tx-cache") {
		flagTxCache = viper.GetString("tx-cache")
	}
	if !cmd.Flags().Changed("tx-log") && viper.IsSet("tx-log") {
		flagTxLog = viper.GetString("tx-log")
	}
	if !cmd.Flags().Changed("expansion-parameters") && viper.IsSet("expansion-parameters") {
		flagExpansionParameters = viper.GetString("expansion-parameters")
	}
	if !cmd.Flags().Changed("package-baseline") && viper.IsSet("package-baseline") {
		flagPackageBaseline = viper.GetBool("package-baseline")
	}
	if !cmd.Flags().Changed("locale") && viper.IsSet("locale") {
		flagLocale = viper.GetString("locale")
	}
	if !cmd.Flags().Changed("language") && viper.IsSet("language") {
		flagLanguage = viper.GetString("language")
	}
	if !cmd.Flags().Changed("allow-example-urls") && viper.IsSet("allow-example-urls") {
		flagAllowExampleURLs = viper.GetBool("allow-example-urls")
	}
	if !cmd.Flags().Changed("jurisdiction") && viper.IsSet("jurisdiction") {
		flagJurisdiction = viper.GetString("jurisdiction")
	}
	if !cmd.Flags().Changed("snomed-edition") && viper.IsSet("snomed-edition") {
		flagSnomedEdition = viper.GetString("snomed-edition")
	}
	if !cmd.Flags().Changed("display-issues-are-warnings") && viper.IsSet("display-issues-are-warnings") {
		flagDisplayIssuesAreWarnings = viper.GetBool("display-issues-are-warnings")
	}
	if !cmd.Flags().Changed("unknown-codesystems-cause-errors") && viper.IsSet("unknown-codesystems-cause-errors") {
		flagUnknownCSCauseErrors = viper.GetBool("unknown-codesystems-cause-errors")
	}
	if !cmd.Flags().Changed("po") && viper.IsSet("po") {
		flagPO = viper.GetStringSlice("po")
	}
	if !cmd.Flags().Changed("watch") && viper.IsSet("watch") {
		flagWatch = viper.GetString("watch")
	}
	if !cmd.Flags().Changed("watch-interval") && viper.IsSet("watch-interval") {
		flagWatchInterval = viper.GetInt("watch-interval")
	}
	if !cmd.Flags().Changed("watch-settle-time") && viper.IsSet("watch-settle-time") {
		flagWatchSettleTime = viper.GetInt("watch-settle-time")
	}
	if !cmd.Flags().Changed("show-suppressed") && viper.IsSet("show-suppressed") {
		flagShowSuppressed = viper.GetBool("show-suppressed")
	}
	if !cmd.Flags().Changed("cache") && viper.IsSet("cache") {
		flagCache = viper.GetBool("cache")
	}
	cacheDirFromConfig = !cmd.Flags().Changed("cache-dir") && viper.IsSet("cache-dir")
	if cacheDirFromConfig {
		flagCacheDir = viper.GetString("cache-dir")
	}
	if !cmd.Flags().Changed("timeout") && viper.IsSet("timeout") {
		flagTimeout = viper.GetString("timeout")
	}
	if !cmd.Flags().Changed("url-timeout") && viper.IsSet("url-timeout") {
		flagURLTimeout = viper.GetString("url-timeout")
	}
	if !cmd.Flags().Changed("validation-timeout") && viper.IsSet("validation-timeout") {
		flagValidationTimeout = viper.GetString("validation-timeout")
	}
	if !cmd.Flags().Changed("max-messages") && viper.IsSet("max-messages") {
		flagMaxMessages = viper.GetInt("max-messages")
	}
	if !cmd.Flags().Changed("codesystem-size-limit") && viper.IsSet("codesystem-size-limit") {
		flagCodeSystemSizeLimit = viper.GetInt("codesystem-size-limit")
	}
	if !cmd.Flags().Changed("offline") && viper.IsSet("offline") {
		flagOffline = viper.GetBool("offline")
	}
	if !cmd.Flags().Changed("proxy") && viper.IsSet("proxy") {
		flagProxy = viper.GetString("proxy")
	}
	if !cmd.Flags().Changed("https-proxy") && viper.IsSet("https-proxy") {
		flagHTTPSProxy = viper.GetString("https-proxy")
	}
	if !cmd.Flags().Changed("baseline") && viper.IsSet("baseline") {
		flagBaseline = viper.GetString("baseline")
	}
	if !cmd.Flags().Changed("bundle-entries") && viper.IsSet("bundle-entries") {
		flagBundleEntries = viper.GetBool("bundle-entries")
	}
	if !cmd.Flags().Changed("skip-non-fhir") && viper.IsSet("skip-non-fhir") {
		flagSkipNonFHIR = viper.GetBool("skip-non-fhir")
	}
	if !cmd.Flags().Changed("validator-arg") && viper.IsSet("validator-arg") {
		flagValidatorArg = viper.GetStringSlice("validator-arg")
	}
	if !cmd.Flags().Changed("require-suppress-reason") && viper.IsSet("require-suppress-reason") {
		flagRequireSuppressReason = viper.GetBool("require-suppress-reason")
	}
	if !cmd.Flags().Changed("show-source") && viper.IsSet("show-source") {
		flagShowSource = viper.GetBool("show-source")
	}
	if !cmd.Flags().Changed("redact") && viper.IsSet("redact") {
		flagRedact = viper.GetBool("redact")
	}
	if !cmd.Flags().Changed("group") && viper.IsSet("group") {
		flagGroup = viper.GetBool("group")
	}
	if !cmd.Flags().Changed("slowest") && viper.IsSet("slowest") {
		flagSlowest = viper.GetInt("slowest")
	}
	if !cmd.Flags().Changed("check-references") && viper.IsSet("check-references") {
		flagCheckReferences = viper.GetBool("check-references")
	}
	if !cmd.Flags().Changed("since") && viper.IsSet("since") {
		flagSince = viper.GetString("since")
	}
	if !cmd.Flags().Changed("tx-offline") && viper.IsSet("tx-offline") {
		flagTxOffline = viper.GetBool("tx-offline")
	}
	if !cmd.Flags().Changed("tx-dir") && viper.IsSet("tx-dir") {
		flagTxDir = viper.GetString("tx-dir")
	}
	if !cmd.Flags().Changed("server") && viper.IsSet("server") {
		flagServer = viper.GetString("server")
	}
	if !cmd.Flags().Changed("quiet") && viper.IsSet("quiet") {
		flagQuiet = viper.GetBool("quiet")
	}
	if !cmd.Flags().Changed("no-color") && viper.IsSet("no-color") {
		flagNoColor = viper.GetBool("no-color")
	}

	if flagNoColor {
		reporter.DisableColors()
	}

	// Merge .fhirlintignore patterns into the exclude list.
	excludePatterns := append([]string{}, flagExclude...)
	if ignorePatterns, err := loadRepoIgnoreFile(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "warning: reading .fhirlintignore: %v\n", err)
	} else {
		excludePatterns = append(excludePatterns, ignorePatterns...)
	}
	excludePatterns = append(excludePatterns, txRecordingExcludes(flagTxDir)...)

	profileMap, perr := loadProfileMap()
	if perr != nil {
		return perr
	}
	profileMapApplied.reset()
	overrides, oerr := loadOverrides()
	if oerr != nil {
		return oerr
	}
	// Overrides carry their own suppress rules, so the policy has to reach them
	// too — otherwise it is sidestepped by nesting the rule under `overrides:`.
	for _, ov := range overrides {
		if err := checkSuppressReasons(ov.Suppress, "overrides suppress"); err != nil {
			return err
		}
	}

	var validatorTimeout time.Duration
	if flagTimeout != "0" {
		var parseErr error
		validatorTimeout, parseErr = time.ParseDuration(flagTimeout)
		if parseErr != nil {
			return fmt.Errorf("invalid --timeout value %q (examples: 5m, 30s, 1h): %w", flagTimeout, parseErr)
		}
	}

	var validationTimeout time.Duration
	if flagValidationTimeout != "" && flagValidationTimeout != "0" {
		var parseErr error
		validationTimeout, parseErr = time.ParseDuration(flagValidationTimeout)
		if parseErr != nil {
			return fmt.Errorf("invalid --validation-timeout value %q (examples: 90s, 2m): %w", flagValidationTimeout, parseErr)
		}
		if validationTimeout <= 0 {
			return fmt.Errorf("--validation-timeout must be positive, got %q", flagValidationTimeout)
		}
	}
	if flagMaxMessages < 0 {
		return fmt.Errorf("--max-messages must be zero or positive, got %d", flagMaxMessages)
	}
	if flagSlowest < 0 {
		return fmt.Errorf("--slowest must be zero or positive, got %d", flagSlowest)
	}
	if flagOffline && cmd.Flags().Changed("terminology-server") {
		return fmt.Errorf("--offline forbids network access, so it cannot be combined with --terminology-server — " +
			"drop one, or replay a recording with --tx-offline")
	}
	if flagCodeSystemSizeLimit < validator.UnsetCodeSystemSizeLimit {
		return fmt.Errorf("--codesystem-size-limit must be -1 (the validator's default), 0 (no limit) or positive, got %d",
			flagCodeSystemSizeLimit)
	}

	var urlTimeout time.Duration
	if flagURLTimeout != "0" {
		var parseErr error
		urlTimeout, parseErr = time.ParseDuration(flagURLTimeout)
		if parseErr != nil {
			return fmt.Errorf("invalid --url-timeout value %q (examples: 10s, 30s, 1m): %w", flagURLTimeout, parseErr)
		}
	}

	if flagExtract != "" && flagExtractEach != "" {
		return fmt.Errorf("--extract and --extract-each are mutually exclusive")
	}

	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}

	// Modes that consume exactly one input document cannot be combined with a
	// list of paths.
	if len(args) > 1 {
		switch {
		case len(flagURLs) > 0:
			return fmt.Errorf("cannot combine file arguments with --url; pick one input source")
		case flagExtractEach != "":
			return fmt.Errorf("--extract-each requires a single input; pass one file at a time")
		case flagWatch != "":
			return fmt.Errorf("--watch requires a single file or directory")
		}
	}

	// Bundle any --codesystem / --valueset files into a temporary local IG package.
	localFiles := append(flagCodeSystem, flagValueSet...)
	if len(localFiles) > 0 {
		igDir, igCleanup, igErr := localig.PackageDir(localFiles, flagFHIRVersion)
		if igErr != nil {
			return igErr
		}
		defer igCleanup()
		flagIG = append(flagIG, igDir)
	}
	warnSkippedIGFiles(os.Stderr, flagIG)

	// Resolve profile aliases. An alias may stand for several packages, so the
	// resolved list can be longer than what the user typed.
	resolvedProfiles := profiles.ResolveAll(flagProfile)

	opts := validator.Options{
		FHIRVersion:              flagFHIRVersion,
		Profiles:                 resolvedProfiles,
		IGs:                      flagIG,
		NoTerminologyServer:      flagNoTerminologyServer,
		TerminologyServer:        flagTerminologyServer,
		BestPractice:             flagBestPractice,
		TxCache:                  flagTxCache,
		Locale:                   flagLocale,
		Language:                 flagLanguage,
		AllowExampleURLs:         flagAllowExampleURLs,
		AllowInsecureTx:          flagAllowInsecureTx,
		TxLog:                    flagTxLog,
		ExpansionParameters:      flagExpansionParameters,
		Jurisdiction:             flagJurisdiction,
		SnomedEdition:            flagSnomedEdition,
		DisplayIssuesAreWarnings: flagDisplayIssuesAreWarnings,
		UnknownCSCauseErrors:     flagUnknownCSCauseErrors,
		POFiles:                  flagPO,
		JARPath:                  viper.GetString("jar"),
		ValidatorVersion:         viper.GetString("validator-version"),
		ExtraArgs:                flagValidatorArg,
		ValidationTimeout:        validationTimeout,
		MaxMessages:              flagMaxMessages,
		CodeSystemSizeLimit:      codeSystemSizeLimitOpt(flagCodeSystemSizeLimit),
		Offline:                  flagOffline,
		Proxy:                    validator.ProxyConfig{Proxy: flagProxy, HTTPSProxy: flagHTTPSProxy},
		Timeout:                  validatorTimeout,
	}

	// Offline terminology: stand in for the terminology server with recorded
	// responses. The JAR cannot do this itself — its own -txCache still needs a
	// reachable server for the capability statement it fetches at startup.
	var txPlayer *txreplay.Server
	// The replay server's URL and the recording's manifest, so findings can
	// name the server the recording stands for instead (#663).
	var txReplayBase string
	var txReplayManifest *txreplay.Manifest
	if flagTxOffline {
		switch {
		case flagNoTerminologyServer:
			return fmt.Errorf("--tx-offline and --no-terminology-server are mutually exclusive: one replays terminology, the other skips it")
		case flagServer != "":
			return fmt.Errorf("--tx-offline is not compatible with --server; the validator server's terminology is fixed at its startup")
		case cmd.Flags().Changed("terminology-server"):
			return fmt.Errorf("--tx-offline replaces the terminology server; drop --terminology-server or record against it with 'fhirlint tx warm'")
		}
		dir := txRecordingDir(flagTxDir)
		store, serr := txreplay.Open(dir)
		if serr != nil {
			return serr
		}
		if store.Len() == 0 {
			return fmt.Errorf("no terminology recording in %s/ — record one first with: fhirlint tx warm %s", dir, arg)
		}
		if err := ensureNoUserFHIRSettings(flagValidatorArg); err != nil {
			return err
		}
		txPlayer = txreplay.NewPlayer(store)
		manifest := store.ReadManifest()
		routed := replaysRegistry(manifest)
		if routed {
			txPlayer.WithRegistry("")
		}
		baseURL, perr := txPlayer.Start()
		if perr != nil {
			return perr
		}
		txReplayBase, txReplayManifest = baseURL, manifest
		if routed {
			// The recording holds the registry's answers too: replay them, so
			// the routing is the recorded one (#465). Needs 7.0.4+, which the
			// option check enforces.
			opts.Ecosystem = baseURL + "/tx-reg"
		}
		defer func() { _ = txPlayer.Stop() }()
		// Validator 6.10.0+ refuses plain-HTTP destinations. Exempt only our own
		// loopback replay server; disabling SSRF protection for the whole run
		// would be a far bigger hammer than the problem.
		settingsPath, cleanupSettings, serr := txreplay.WriteJARSettings(baseURL)
		if serr != nil {
			return serr
		}
		defer cleanupSettings()
		opts.FHIRSettings = settingsPath
		opts.TerminologyServer = baseURL + replayTxPath(manifest)
		// Loopback HTTP to our own process; the insecure-transport warning is
		// about sending data unencrypted to a remote server.
		opts.AllowInsecureTx = true
		// Disable the JAR's own terminology cache so every request reaches the
		// replay server. Left on, it would answer from ~/.fhir and hide an
		// incomplete recording — green here, failing on a clean CI runner.
		opts.TxCache = "n/a"
		fmt.Fprintf(os.Stderr, "Replaying %d recorded terminology interaction(s) from %s/\n", store.Len(), dir)
		warnValidatorVersionDrift(os.Stderr, manifest, validator.VersionFor(viper.GetString("jar"), viper.GetString("validator-version")))
		if err := warnExpansionParametersDrift(os.Stderr, manifest, flagExpansionParameters); err != nil {
			return err
		}
	}

	txAuthCleanup, txAuthErr := applyTerminologyAuth(&opts, flagValidatorArg, os.Stderr)
	if txAuthErr != nil {
		return txAuthErr
	}
	defer txAuthCleanup()

	txExemptCleanup, txExemptErr := applyInsecureTxExemption(&opts, flagValidatorArg, os.Stderr)
	if txExemptErr != nil {
		return txExemptErr
	}
	defer txExemptCleanup()

	if flagOffline {
		if err := applyOffline(&opts, os.Stderr); err != nil {
			return err
		}
	}

	// Watch mode: pass -watch-mode to the JAR and block until Ctrl-C.
	if flagServer != "" {
		if flagWatch != "" {
			return fmt.Errorf("--server is not compatible with --watch")
		}
		if cmd.Flags().Changed("fhir-version") || cmd.Flags().Changed("ig") {
			fmt.Fprintln(os.Stderr, "note: --server uses the running server's FHIR version and IGs; --fhir-version/--ig are ignored")
		}
	}

	if flagSince != "" {
		switch {
		case len(flagURLs) > 0:
			return fmt.Errorf("--since is not compatible with --url; it selects files from a git working tree")
		case arg == "" || arg == "-":
			return fmt.Errorf("--since needs a file or directory argument; it cannot select from stdin")
		case flagWatch != "":
			return fmt.Errorf("--since is not compatible with --watch")
		}
		// Resolve the repository from the input path, not the working directory:
		// validating a checkout from somewhere else is ordinary usage and should
		// not fail with "needs a git repository".
		workdir := arg
		if info, statErr := os.Stat(arg); statErr == nil && !info.IsDir() {
			workdir = filepath.Dir(arg)
		}
		changed, serr := input.ChangedSince(flagSince, workdir)
		if serr != nil {
			return serr
		}
		sinceChanged = make(map[string]bool, len(changed))
		for _, p := range changed {
			sinceChanged[p] = true
		}
	}

	if flagWatch != "" {
		if len(flagURLs) > 0 {
			return fmt.Errorf("--watch is not compatible with --url")
		}
		for _, format := range flagFormat {
			if (format == "json" || format == "html") && flagOutput != "" {
				return fmt.Errorf("--watch is not compatible with --format %s --output; use terminal output only", format)
			}
		}
		in, werr := input.Resolve(arg, "", 0)
		if werr != nil {
			return werr
		}
		defer in.Cleanup()
		paths, werr := collectFHIRPaths(in, excludePatterns)
		if werr != nil {
			return werr
		}
		fmt.Fprintf(os.Stderr, "Watching %d file(s) for changes (mode: %s). Press Ctrl-C to stop.\n", len(paths), flagWatch)
		return validator.RunWatch(paths, opts, validator.WatchConfig{
			Mode:         flagWatch,
			ScanDelayMS:  flagWatchInterval,
			SettleTimeMS: flagWatchSettleTime,
		})
	}

	var (
		results []*validator.Result
		err     error
		// tempInputs removes the files a URL or --extract-each run validated.
		// Not before the end of the run: the rules and the reference check read
		// them after validation, and skip a file that is gone (#695).
		tempInputs func()
	)
	defer func() {
		if tempInputs != nil {
			tempInputs()
		}
	}()

	if len(flagURLs) > 0 {
		if arg != "" {
			return fmt.Errorf("cannot combine a file argument with --url; pick one input source")
		}
		if flagExtractEach != "" {
			if len(flagURLs) > 1 {
				return fmt.Errorf("--extract-each can only be used with a single --url")
			}
			in, rerr := input.Resolve("", flagURLs[0], urlTimeout)
			if rerr != nil {
				return rerr
			}
			defer in.Cleanup()
			if len(flagIgnore) > 0 {
				if err := preprocessJSON(in); err != nil {
					return err
				}
			}
			results, tempInputs, err = extractEachAndValidate(in, opts)
		} else {
			results, tempInputs, err = validateURLs(flagURLs, opts, urlTimeout)
		}
	} else if len(args) > 1 {
		// Several files and/or directories: expand them into one path list so
		// everything is validated in as few JVM invocations as possible.
		paths, perr := collectPathsFromArgs(args, excludePatterns)
		if perr != nil {
			return perr
		}
		results, err = validatePaths(paths, opts, profileMap, overrides)
	} else {
		in, rerr := input.Resolve(arg, "", 0)
		if rerr != nil {
			return rerr
		}
		defer in.Cleanup()

		if in.Source == input.SourceDir {
			if flagExtractEach != "" {
				return fmt.Errorf("--extract-each cannot be used with a directory")
			}
			results, err = validateDir(in.Path, opts, excludePatterns, profileMap, overrides)
		} else if flagExtractEach != "" {
			if err := requireParsable(in.Path, "--extract-each"); err != nil {
				return err
			}
			// Apply --ignore to outer document before extracting elements
			if len(flagIgnore) > 0 {
				if err := preprocessJSON(in); err != nil {
					return err
				}
			}
			results, tempInputs, err = extractEachAndValidate(in, opts)
		} else if ndjson.IsNDJSON(in.Path) {
			if flagExtractEach != "" {
				return fmt.Errorf("--extract-each is not supported for NDJSON input")
			}
			results, err = validateNDJSON(in.Path, opts, profileMap, overrides)
		} else if len(filterSincePaths(filterFHIRPaths([]string{in.Path}))) == 0 {
			// Either --skip-non-fhir and this file is not a FHIR resource, or
			// --since and it did not change. Applies to an explicitly named file
			// too: tooling that shells out to fhirlint (pre-commit) passes
			// concrete paths, so filtering only directories would miss the case
			// these flags exist for.
			results, err = nil, nil
		} else {
			// Apply --extract and --ignore on JSON input
			if flagExtract != "" || len(flagIgnore) > 0 {
				flag := "--extract"
				if flagExtract == "" {
					flag = "--ignore"
				}
				if err := requireParsable(in.Path, flag); err != nil {
					return err
				}
				if err := preprocessJSON(in); err != nil {
					return err
				}
			}
			singleOpts := optsWithProfileMap(opts, in.Path, profileMap)
			singleOpts = mergeOverrideOpts(singleOpts, matchingOverrides(in.Path, overrides))
			rs, rerr2 := runWithCache([]string{in.Path}, singleOpts)
			if rerr2 != nil {
				return rerr2
			}
			rs[0].Label = in.Label
			results = rs

			// If --bundle-entries, also validate each entry.resource as a standalone resource.
			if flagBundleEntries {
				entryIns, berr := expandBundleEntries(in.Path)
				if berr != nil {
					return berr
				}
				if len(entryIns) > 0 {
					defer func() {
						for _, t := range entryIns {
							t.Cleanup()
						}
					}()
					entryResults, eerr := validateEntryInputs(entryIns, in.Path, opts, profileMap, overrides)
					if eerr != nil {
						return eerr
					}
					results = append(results, entryResults...)
				}
			}
		}
	}
	if err != nil {
		return err
	}

	// A replay miss must fail the run. The JAR treats some terminology failures
	// as warnings and carries on, so a silently incomplete recording would
	// otherwise produce a green result that skipped real terminology checks.
	// It fails the run at the end, not here: the reports of every file are
	// still written, so one miss doesn't cost the findings of all (#659).
	var txMissErr error
	if txPlayer != nil {
		txMissErr = txMissError(txPlayer.Misses(), txRecordingDir(flagTxDir), arg)
		// Before suppression and every report, so both see the message a live
		// run would give, the same in every replay.
		restoreReplayURLs(results, txReplayBase, txReplayManifest)
	}

	// Say so explicitly: an empty run and a run that found nothing wrong both
	// exit 0, and only the message distinguishes them.
	if flagSince != "" && len(results) == 0 {
		fmt.Fprintf(os.Stderr, "No changed files to validate (--since %s)\n", flagSince)
	}

	// Apply custom FHIRPath rules and built-in style/naming lint rules before
	// suppression so their findings flow through suppression, baseline, severity
	// filtering and every reporter.
	if cerr := applyCustomChecks(cmd, results); cerr != nil {
		return cerr
	}

	// Check referential integrity across the whole validated set (dangling refs).
	if flagCheckReferences {
		applyReferenceCheck(results, sinceExcluded)
	}

	// Name the installed package behind each "could not be found" (#523). After
	// the cache stage, so a cached result gets the hint the cache holds today
	// rather than the one of the run that filled it.
	pkgindex.Annotate(results)

	// Name --snomed-edition on the errors the edition clash caused (#734).
	// With an edition given, the validator assumed what it was told.
	if flagSnomedEdition == "" {
		validator.AnnotateSnomedEdition(results)
	}

	// Say which profile-map entries applied to which file (#524).
	profileMapApplied.attach(results)

	// Re-level findings before anything reads their severity: suppression, the
	// severity filter, baseline, --fail-on and the exit code all have to agree
	// on what a finding is, and they only do if the override lands first (#311).
	severityRules, oerr := buildSeverityOverrides()
	if oerr != nil {
		return oerr
	}
	if len(severityRules) > 0 {
		for i, o := range suppress.ApplySeverity(results, severityRules) {
			reportRuleOutcome(o, "severity-override", severityRules[i].Rule,
				fmt.Sprintf("%s → %s", severityRules[i].Raw, severityRules[i].To))
		}
	}

	// Apply suppression rules (CLI flags + config file).
	suppressRules, serr := buildSuppressRules(cmd)
	if serr != nil {
		return serr
	}
	if len(suppressRules) > 0 {
		outcomes := suppress.Apply(results, suppressRules)
		for i, o := range outcomes {
			reportRuleOutcome(o, "suppress", suppressRules[i], suppressRules[i].Raw)
		}
	}

	// Apply per-file override post-processing: suppress, severity filter, fail-on tracking.
	// Must run after global suppress so that override suppress appends rather than overwrites.
	neverFailPaths := applyOverridePostProcessing(results, overrides)

	// Apply baseline suppression: issues recorded in the baseline are moved to
	// r.Suppressed and do not contribute to the exit code.
	var staleBaselineEntries, driftedBaselineEntries int
	if flagBaseline != "" {
		bf, berr := baseline.Read(flagBaseline)
		if berr != nil {
			return fmt.Errorf("reading baseline %s: %w", flagBaseline, berr)
		}
		if bf != nil {
			staleBaselineEntries, driftedBaselineEntries = baseline.ApplyReport(results, bf)
		}
	}

	// Compare against the QA baseline the IG packages ship about themselves.
	// Always computed, never noisy: a run over files that are not in the package
	// cache produces an empty report and says nothing (#402).
	pkgBaseline := igbaseline.Compare(results)
	if flagPackageBaseline {
		// applyOverridePostProcessing returns nil when no override matched, which
		// is the ordinary case; this is the second contributor to the set.
		if neverFailPaths == nil {
			neverFailPaths = map[string]struct{}{}
		}
		// Expected failures stop counting towards the exit code, the same way an
		// override's never-fail paths do. Deliberately opt-in: silently not
		// failing on errors because a third-party artefact said they were fine
		// is not something to do by default.
		for file, status := range pkgBaseline.Status {
			if status == igbaseline.StatusExpected {
				neverFailPaths[file] = struct{}{}
			}
		}
	}

	// Generate (or update) the baseline from the current active issues. Not
	// from a run with replay misses: its terminology findings are incomplete,
	// and a baseline would carry that gap into every later run.
	// The run still reports, and fails at the end with the misses.
	if flagGenerateBaseline != "" && txMissErr != nil {
		fmt.Fprintf(os.Stderr, "Not writing the baseline %s: the terminology recording is incomplete\n", flagGenerateBaseline)
	}
	if flagGenerateBaseline != "" && txMissErr == nil {
		bf := baseline.Generate(results)
		if werr := baseline.Write(flagGenerateBaseline, bf); werr != nil {
			return fmt.Errorf("writing baseline %s: %w", flagGenerateBaseline, werr)
		}
		fmt.Fprintf(os.Stderr, "Baseline generated: %d entries written to %s\n", len(bf.Entries), flagGenerateBaseline)
	}

	// Strip resource-derived content before anything renders it. This sits
	// after the baseline and cache stages on purpose: both work off the real
	// findings, and only what leaves the process is redacted.
	if flagRedact {
		redact.Apply(results)
		// --show-source is not an error alongside --redact, it simply loses.
		// Failing here would turn a config that is merely over-specified into a
		// broken pipeline, and the safe reading is never in doubt.
		flagShowSource = false
	}

	// What produced these results, for the formats that outlive the run. The
	// validator's own build line, when it states one, is picked up from the
	// results inside each reporter.
	runInfo := reporter.RunInfo{
		Fhirlint:    fhirlintVersion(),
		Validator:   validator.RunValidatorVersion(opts),
		FHIRVersion: flagFHIRVersion,
	}

	// Render output(s)
	for _, format := range flagFormat {
		switch strings.ToLower(format) {
		case "terminal":
			// Grouped output replaces the per-file blocks rather than adding to
			// them: printing both would be strictly more noise than today.
			if flagGroup {
				reporter.TerminalGrouped(results, flagSeverity, flagShowSuppressed, flagShowSource)
			} else {
				for _, r := range results {
					reporter.Terminal(r, flagSeverity, flagShowSuppressed, flagQuiet, flagShowSource)
				}
			}
			reporter.TerminalSummary(results, flagSeverity)
			reporter.Slowest(os.Stdout, results, flagSlowest)
			printPackageBaseline(os.Stdout, pkgBaseline, flagPackageBaseline)
		case "json":
			outFile := outputFile("json")
			if err := reporter.JSON(results, flagSeverity, runInfo, outFile); err != nil {
				return fmt.Errorf("json report: %w", err)
			}
		case "html":
			outFile := outputFile("html")
			if err := reporter.HTML(results, flagSeverity, runInfo, outFile); err != nil {
				return fmt.Errorf("html report: %w", err)
			}
		case "junit":
			outFile := outputFile("xml")
			if err := reporter.JUnit(results, flagSeverity, runInfo, outFile); err != nil {
				return fmt.Errorf("junit report: %w", err)
			}
		case "sarif":
			outFile := outputFile("sarif")
			if err := reporter.SARIF(results, flagSeverity, runInfo, outFile); err != nil {
				return fmt.Errorf("sarif report: %w", err)
			}
		case "markdown", "md":
			outFile := outputFile("md")
			if err := reporter.Markdown(results, flagSeverity, runInfo, outFile); err != nil {
				return fmt.Errorf("markdown report: %w", err)
			}
		case "github":
			// Annotations must land on the job's stdout for the runner to parse
			// them, so --output does not apply here.
			if err := reporter.GitHub(results, flagSeverity); err != nil {
				return err
			}
		case "codeclimate":
			outFile := outputFile("json")
			if err := reporter.CodeClimate(results, flagSeverity, outFile); err != nil {
				return fmt.Errorf("codeclimate report: %w", err)
			}
		default:
			return fmt.Errorf("unknown format %q — use: terminal, json, html, junit, sarif, markdown, codeclimate, github", format)
		}
	}

	// Say it once, on stderr, after every format has been written. A reader who
	// opens an archived report should never have to wonder whether the terse
	// findings are all the validator had to say.
	if flagRedact {
		fmt.Fprintln(os.Stderr,
			"note: --redact applied — message text and source lines were removed from all reports")
	}

	// Handle fhirlint.lock: verify existing lock, or write/update when --lock is set.
	allIGs := collectAllIGs(opts.IGs, overrides)
	running := validator.RunValidatorVersion(opts)
	implicit := validator.ImplicitPackages(results)
	reportImplicitPackages(os.Stderr, implicit, allIGs)
	implicitRefs := make([]string, len(implicit))
	for i, p := range implicit {
		implicitRefs[i] = p.String()
	}
	if flagLock {
		if lerr := runLockWrite(allIGs, implicitRefs, running); lerr != nil {
			return lerr
		}
	} else if lerr := runLockVerify(allIGs, implicitRefs, running); lerr != nil {
		return lerr
	}

	printUpdateNotice()

	warnBaselineIDDrift(os.Stderr, driftedBaselineEntries)
	if staleBaselineEntries > 0 {
		fmt.Fprintf(os.Stderr, "warn: %d baseline occurrence(s) no longer found — run --generate-baseline to update\n", staleBaselineEntries)
	}

	if txMissErr != nil {
		return txMissErr
	}

	// When generating a baseline the build always succeeds: the point is to
	// record the current state, not to enforce it.
	if flagGenerateBaseline != "" {
		return nil
	}

	if err := checkRunBounds(results); err != nil {
		return err
	}
	if err := checkMaxWarnings(results, neverFailPaths); err != nil {
		return err
	}
	return checkExitCode(results, neverFailPaths)
}

// boundMarkers are the CLI option names the validator quotes when it stops early
// because --validation-timeout or --max-messages was reached. Matching on the
// option name rather than the surrounding sentence keeps this working under
// --locale, where the prose around it is translated but the flag name is not.
var boundMarkers = map[string]string{
	"-validation-timeout":      "--validation-timeout",
	"-max-validation-messages": "--max-messages",
}

// checkRunBounds fails the run when a bound cut validation short.
//
// This matters more than it sounds: when the validator stops early it returns
// only the messages gathered so far, so files with real errors come back with
// none and are counted as valid. A capped run over broken input otherwise
// reports "Valid: 2, Errors: 0" and exits 0 — a green pipeline over data that
// does not validate. Partial results must not be indistinguishable from clean
// ones, so hitting a bound is reported as inconclusive rather than passing.
//
// --fail-on never still wins: it is the explicit "do not fail this run" switch.
func checkRunBounds(results []*validator.Result) error {
	if flagFailOn == "never" {
		return nil
	}
	for _, r := range results {
		for _, issue := range r.Issues {
			for marker, flag := range boundMarkers {
				if strings.Contains(issue.Message, marker) {
					return fmt.Errorf(
						"validation stopped early because %s was reached, so the results are partial "+
							"and files with errors may be reported as valid — raise the bound, or set "+
							"--fail-on never to accept partial results", flag)
				}
			}
		}
	}
	return nil
}

// collectAllIGs gathers IGs from the base options and any validator-level overrides.
func collectAllIGs(base []string, overrides []configOverride) []string {
	seen := make(map[string]struct{}, len(base))
	out := append([]string{}, base...)
	for _, ig := range base {
		seen[ig] = struct{}{}
	}
	for _, ov := range overrides {
		for _, ig := range ov.IGs {
			if _, ok := seen[ig]; !ok {
				seen[ig] = struct{}{}
				out = append(out, ig)
			}
		}
	}
	return out
}

// runLockWrite writes or updates fhirlint.lock with current IG hashes and the
// validator version in use.
func runLockWrite(igs, implicit []string, running string) error {
	lf, err := iglock.Read(iglock.LockFileName)
	if err != nil {
		return fmt.Errorf("reading %s: %w", iglock.LockFileName, err)
	}
	if lf == nil {
		lf = &iglock.LockFile{Packages: make(map[string]iglock.Entry)}
	}
	n, err := iglock.Update(lf, igs)
	if err != nil {
		return err
	}
	// Written even when empty: the section opts the lock file into failing on
	// a package the validator loads on its own later (#520).
	implicitSectionNew := lf.Implicit == nil
	m, err := iglock.UpdateImplicit(lf, implicit)
	if err != nil {
		return err
	}
	n += m
	// Record the validator too, so the lock covers every input that can change
	// the result. This is also why an unchanged package set no longer short-
	// circuits: the validator may still need recording.
	validatorChanged := running != "" && lf.Validator != running
	if validatorChanged {
		lf.Validator = running
	}
	if n == 0 && !validatorChanged && !implicitSectionNew {
		return nil
	}
	if err := iglock.Write(iglock.LockFileName, lf); err != nil {
		return fmt.Errorf("writing %s: %w", iglock.LockFileName, err)
	}
	fmt.Fprintf(os.Stderr, "Lock file updated: %s (%d package(s), validator %s)\n",
		iglock.LockFileName, n, lf.Validator)
	return nil
}

// runLockVerify verifies IGs and the validator version against fhirlint.lock
// when the file exists.
func runLockVerify(igs, implicit []string, running string) error {
	lf, err := iglock.Read(iglock.LockFileName)
	if err != nil {
		return fmt.Errorf("reading %s: %w", iglock.LockFileName, err)
	}
	if lf == nil {
		return nil
	}
	if err := iglock.VerifyValidator(lf, running, os.Stderr); err != nil {
		return err
	}
	if err := iglock.Verify(lf, igs, os.Stderr); err != nil {
		return err
	}
	return iglock.VerifyImplicit(lf, implicit, os.Stderr)
}

// collectFHIRPaths returns all .json/.xml file paths for the given input,
// skipping any paths that match an exclude pattern, and any symbolic link that
// leads outside the directory: its target would be quoted into the report
// (#500). The link is named in the warning, never its target.
func collectFHIRPaths(in *input.Input, excludePatterns []string) ([]string, error) {
	if in.Source != input.SourceDir {
		return []string{in.Path}, nil
	}
	var paths []string
	err := filepath.WalkDir(in.Path, func(fpath string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(in.Path, fpath)
		if relErr != nil {
			rel = fpath
		}
		relSlash := filepath.ToSlash(rel)
		for _, pat := range excludePatterns {
			if input.MatchesExclude(relSlash, pat) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if !input.IsFHIRFile(fpath) {
			return nil
		}
		if input.LinkLeaves(in.Path, fpath, d) {
			root := in.Path
			if abs, err := filepath.Abs(root); err == nil {
				root = abs
			}
			fmt.Fprintf(os.Stderr, "warn: skipping %s — it is a symbolic link that leads outside %s\n", fpath, root)
			return nil
		}
		paths = append(paths, fpath)
		return nil
	})
	return paths, err
}

// collectPathsFromArgs expands multiple positional arguments — any mix of files
// and directories — into a single de-duplicated list of FHIR file paths, keeping
// the order in which they were given. Stdin ("-") is rejected: it cannot be
// combined with other inputs.
func collectPathsFromArgs(args []string, excludePatterns []string) ([]string, error) {
	var paths []string
	seen := make(map[string]bool)
	for _, a := range args {
		if a == "-" {
			return nil, fmt.Errorf("stdin (\"-\") cannot be combined with other inputs; pass it on its own")
		}
		in, err := input.Resolve(a, "", 0)
		if err != nil {
			return nil, err
		}
		found, err := collectFHIRPaths(in, excludePatterns)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			if seen[p] {
				continue
			}
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// loadProfileMap parses the profile-map config key.
func loadProfileMap() (profileMapping, error) {
	return parseProfileMap(profileMapRaw())
}

// profileMapRaw returns the profile-map section with its keys as written. Its
// keys are FHIR resource types and filename globs, which are case-sensitive,
// but viper lowercases every key it reads: through viper.Get, `Patient`
// arrived as `patient` and never matched a resource (#597). So the section is
// read from the config file itself; viper is the fallback only when no file
// is in use or it does not parse.
func profileMapRaw() any {
	if path := viper.ConfigFileUsed(); path != "" {
		if data, err := os.ReadFile(path); err == nil { //nolint:gosec // the config file viper already read
			var doc map[string]any
			if yaml.Unmarshal(data, &doc) == nil {
				return doc["profile-map"]
			}
		}
	}
	return viper.Get("profile-map")
}

// loadOverrides parses the overrides: config key into a slice of configOverride.
//
// Parse failures are returned rather than skipped: a malformed rule used to be
// dropped in silence, so a typo simply made the override stop working with no
// indication why (#254).
func loadOverrides() ([]configOverride, error) {
	raw := viper.Get("overrides")
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]interface{})
	if !ok {
		return nil, nil
	}
	var overrides []configOverride
	for _, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		ov := configOverride{
			Files:    toStringSlice(m["files"]),
			IGs:      toStringSlice(m["ig"]),
			Profiles: toStringSlice(m["profile"]),
		}
		if v, ok := m["best-practice"].(string); ok {
			ov.BestPractice = v
		}
		if v, ok := m["severity"].(string); ok {
			ov.Severity = v
		}
		if v, ok := m["fail-on"].(string); ok {
			// Only "never" acts in an override; any other value would be read
			// and then ignored, a typo included (#672).
			if v != "never" {
				return nil, fmt.Errorf("overrides: fail-on %q has no effect: an override only takes \"never\", which keeps its files from failing the run; the threshold is the run's own --fail-on", v)
			}
			ov.FailOn = v
		}
		if v, ok := m["suppress"]; ok {
			rules, err := parseSuppressFromConfig(v)
			if err != nil {
				return nil, fmt.Errorf("overrides: %w", err)
			}
			ov.Suppress = rules
		}
		if len(ov.Files) > 0 {
			overrides = append(overrides, ov)
		}
	}
	return overrides, nil
}

// toStringSlice converts a config value to []string.
func toStringSlice(v interface{}) []string {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case string:
		return []string{t}
	case []interface{}:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// matchingOverrides returns overrides whose file globs match filePath.
// Overrides are returned in declaration order.
func matchingOverrides(filePath string, overrides []configOverride) []configOverride {
	if len(overrides) == 0 {
		return nil
	}
	relSlash := filepath.ToSlash(filePath)
	var matched []configOverride
	for _, ov := range overrides {
		for _, pattern := range ov.Files {
			if input.MatchesExclude(relSlash, pattern) {
				matched = append(matched, ov)
				break
			}
		}
	}
	return matched
}

// mergeOverrideOpts applies the JVM-level fields from matched overrides to opts.
// Later overrides win on scalar conflicts; slice fields are appended.
func mergeOverrideOpts(opts validator.Options, matched []configOverride) validator.Options {
	for _, ov := range matched {
		if len(ov.IGs) > 0 {
			opts.IGs = append(append([]string{}, opts.IGs...), ov.IGs...)
		}
		if len(ov.Profiles) > 0 {
			opts.Profiles = append(append([]string{}, opts.Profiles...), ov.Profiles...)
		}
		if ov.BestPractice != "" {
			opts.BestPractice = ov.BestPractice
		}
	}
	return opts
}

// optsGroupKey returns a stable string that uniquely identifies the JVM-level
// options so that files with identical options can share a JVM invocation.
func optsGroupKey(opts validator.Options) string {
	return strings.Join([]string{
		strings.Join(opts.Profiles, "\x01"),
		strings.Join(opts.IGs, "\x01"),
		opts.BestPractice,
	}, "\x00")
}

// hasValidatorOverrides reports whether any override has fields that affect the JVM invocation.
func hasValidatorOverrides(overrides []configOverride) bool {
	for _, ov := range overrides {
		if len(ov.IGs) > 0 || len(ov.Profiles) > 0 || ov.BestPractice != "" {
			return true
		}
	}
	return false
}

// applyOverridePostProcessing applies per-file severity filtering and suppress
// rules from matching overrides. It returns the set of file paths whose issues
// should not contribute to the exit code (fail-on: never).
// Must be called after global suppress.Apply so that override suppress appends
// to r.Suppressed rather than overwriting it.
func applyOverridePostProcessing(results []*validator.Result, overrides []configOverride) map[string]struct{} {
	if len(overrides) == 0 {
		return nil
	}
	var neverFail map[string]struct{}
	for _, r := range results {
		matched := matchingOverrides(r.Filename, overrides)
		if len(matched) == 0 {
			continue
		}
		for _, ov := range matched {
			if len(ov.Suppress) > 0 {
				applySuppressToResult(r, ov.Suppress)
			}
			if ov.Severity != "" {
				r.Issues = filterIssuesBySeverity(r.Issues, ov.Severity)
				r.Valid = issuesValid(r.Issues)
			}
			if ov.FailOn == "never" {
				if neverFail == nil {
					neverFail = make(map[string]struct{})
				}
				neverFail[r.Filename] = struct{}{}
			}
		}
	}
	return neverFail
}

// applySuppressToResult applies rules to a single result, appending to r.Suppressed
// (instead of replacing) to preserve suppression from earlier passes.
//
// Expiry is checked here as well as in suppress.ApplyAt: override rules do not
// go through that function, and an expired rule must not keep suppressing just
// because it was written under `overrides:` (#252).
func applySuppressToResult(r *validator.Result, rules []suppress.Rule) {
	now := time.Now()
	var active []validator.Issue
	for _, issue := range r.Issues {
		matched := false
		for _, rule := range rules {
			if rule.ExpiredAt(now) {
				continue
			}
			if rule.Matches(issue) {
				issue.SuppressReason = rule.Reason
				r.Suppressed = append(r.Suppressed, issue)
				matched = true
				break
			}
		}
		if !matched {
			active = append(active, issue)
		}
	}
	r.Issues = active
	r.Valid = issuesValid(r.Issues)
}

var overrideSeverityLevels = map[string]int{
	"information": 0,
	"warning":     1,
	"error":       2,
	"fatal":       3,
}

// filterIssuesBySeverity keeps only issues at or above minSeverity.
func filterIssuesBySeverity(issues []validator.Issue, minSeverity string) []validator.Issue {
	min := overrideSeverityLevels[strings.ToLower(minSeverity)]
	var out []validator.Issue
	for _, iss := range issues {
		if overrideSeverityLevels[iss.Severity] >= min {
			out = append(out, iss)
		}
	}
	return out
}

// issuesValid returns true when none of the issues are error or fatal severity.
func issuesValid(issues []validator.Issue) bool {
	for _, iss := range issues {
		if iss.Severity == "error" || iss.Severity == "fatal" {
			return false
		}
	}
	return true
}

// isFilenameGlob returns true when the profile-map key looks like a filename
// glob (contains /, *, ?, .) rather than a FHIR resource type name.
func isFilenameGlob(pattern string) bool {
	return strings.ContainsAny(pattern, "*/?.\\")
}

// peekResourceType reads the resourceType field from a JSON file without
// parsing the entire document.
func peekResourceType(filePath string) string {
	f, err := os.Open(filePath) //nolint:gosec // user-supplied path validated upstream
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	var v struct {
		ResourceType string `json:"resourceType"`
	}
	_ = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&v)
	return v.ResourceType
}

// fhirPeekBytes bounds how much of a file looksLikeFHIR reads. Both scanners
// stop as soon as they can answer, so this is not the point at which the
// answer changes — it only caps pathological input. A resource is recognised
// from its first top-level key, and a non-resource from the end of its first
// object, neither of which requires buffering the values in between.
//
// The bound is generous because the scan is streaming and costs constant
// memory, and because the files that run long are exactly the ones worth
// deciding: a resource answers on its first key, while a large non-resource
// pays a full walk — around 50 ms for the 4 MB .index.json of a big package —
// to save a JVM validation that costs far more. 64 MiB clears the largest
// JSON observed in a package cache (35 MB) with room to spare.
const fhirPeekBytes = 64 << 20 // 64 MiB

// fhirXMLNamespace is the namespace every FHIR XML resource is served in.
const fhirXMLNamespace = "http://hl7.org/fhir"

// looksLikeFHIR reports whether path is plausibly a FHIR resource. It backs
// --skip-non-fhir, which drops unrelated files (package.json, tsconfig.json,
// ...) before validation.
//
// It deliberately errs towards true: only a file that parses cleanly and
// demonstrably lacks the FHIR marker is rejected. Anything malformed,
// truncated or unreadable is kept, so a genuinely broken resource still
// reaches the validator and fails loudly instead of vanishing from the report.
//
// "Demonstrably lacks the marker" is decided by walking the top-level keys
// rather than decoding the document, because the two questions are not
// symmetric: a prefix is enough to recognise a resource, but ruling one out
// means reaching the end of the top-level object. Deciding it from a fixed
// prefix kept every non-resource larger than that prefix, .index.json in
// every FHIR package among them.
func looksLikeFHIR(filePath string) bool {
	f, err := os.Open(filePath) //nolint:gosec // path already resolved by the caller
	if err != nil {
		return true // unreadable — let the validator report it
	}
	defer func() { _ = f.Close() }()

	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".json":
		return jsonLooksLikeFHIR(io.LimitReader(f, fhirPeekBytes))
	case ".xml":
		dec := xml.NewDecoder(io.LimitReader(f, fhirPeekBytes))
		for {
			tok, err := dec.Token()
			if err != nil {
				return true
			}
			if se, ok := tok.(xml.StartElement); ok {
				return se.Name.Space == fhirXMLNamespace
			}
		}
	default:
		// Line-delimited exports (FHIR by definition) and formats fhirlint
		// cannot read, such as FHIR Mapping Language. Neither is something to
		// second-guess from the first bytes of the file.
		return true
	}
}

// jsonLooksLikeFHIR reports whether r holds a JSON object carrying a non-empty
// top-level resourceType. It walks the top-level keys and steps over their
// values without buffering them, so the answer does not depend on how large
// those values are — and a nested resourceType, as found in every entry of a
// package .index.json, is never mistaken for the marker.
func jsonLooksLikeFHIR(r io.Reader) bool {
	dec := json.NewDecoder(r)

	tok, err := dec.Token()
	if err != nil {
		return true // malformed or truncated — let the validator report it
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		// Valid JSON that is not an object (array, scalar, null). A FHIR
		// resource is always an object, so this is definitively not one.
		return false
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return true
		}
		if key, _ := keyTok.(string); key == "resourceType" {
			valTok, err := dec.Token()
			if err != nil {
				return true
			}
			rt, _ := valTok.(string)
			return rt != ""
		}
		if err := skipJSONValue(dec); err != nil {
			return true
		}
	}
	// A well-formed object whose top-level keys are exhausted without a
	// resourceType. Unlike a truncated read this is an answer, not a gap.
	return false
}

// skipJSONValue consumes exactly one value from dec, descending through nested
// objects and arrays so the decoder is left positioned on the next key.
func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if _, ok := tok.(json.Delim); !ok {
		return nil // scalar: already consumed
	}
	// An opening '{' or '[' — Token only ever yields those two as an opener
	// here, so walk to its matching close.
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

// filterFHIRPaths drops non-FHIR files when --skip-non-fhir is set and reports
// on stderr how many were dropped — skipping inputs silently would be the very
// blind spot this flag is meant to avoid.
// maxReportedMisses bounds the replay misses listed in an error. A recording
// that is badly out of date can miss on hundreds of codes, and a wall of them
// helps nobody decide what to do.
const maxReportedMisses = 10

// ensureNoUserFHIRSettings rejects a passthrough -fhir-settings while replaying.
//
// --tx-offline has to generate its own settings file to exempt the loopback
// replay server from the validator's SSRF protection, and the JAR takes a single
// -fhir-settings. Silently overriding the user's file would be worse than
// saying so.
func ensureNoUserFHIRSettings(extra []string) error {
	for _, a := range extra {
		name := a
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		if strings.EqualFold(strings.TrimLeft(name, "-"), "fhir-settings") {
			return fmt.Errorf("--tx-offline generates its own -fhir-settings to reach the local replay server, so it cannot be combined with --validator-arg %q", a)
		}
	}
	return nil
}

// warnValidatorVersionDrift points out that a recording was made with a
// different validator. Which terminology requests get made is a property of the
// validator — 6.10.0 changed how code systems are resolved — so a mismatch is
// the likeliest explanation for misses that otherwise look inexplicable.
func warnValidatorVersionDrift(w io.Writer, m *txreplay.Manifest, current string) {
	if m == nil || m.ValidatorVersion == "" || current == "" || m.ValidatorVersion == current {
		return
	}
	_, _ = fmt.Fprintf(w, "warn: recording was made with validator %s, this run uses %s — re-record if requests come up missing\n",
		m.ValidatorVersion, current)
}

// cacheKeyValidator is the validator identity in the result cache key. It is
// the version that will run, and for a --jar whose manifest names no version,
// the path: two unidentifiable JARs must not share entries, and a needless
// miss is the cheaper mistake.
func cacheKeyValidator(opts validator.Options) string {
	if v := validator.RunValidatorVersion(opts); v != "" {
		return v
	}
	if opts.JARPath != "" {
		return "jar:" + opts.JARPath
	}
	return ""
}

// warnBaselineIDDrift explains findings that missed the baseline only because
// the validator no longer states the message id they were recorded under.
// Under validator 7.0.x many terminology issues come from tx.fhir.de without an
// id or under another one (#449, #485); unexplained, that reads as new findings
// next to stale entries, which is exactly what a baseline should prevent.
func warnBaselineIDDrift(w io.Writer, drifted int) {
	if drifted == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "warn: %d finding(s) missed the baseline at a location where a baseline entry went unmatched — "+
		"their message id changed or is missing (under validator 7.0.x, terminology issues answered by tx.fhir.de arrive without one). "+
		"Review and run --generate-baseline, or pin --validator-version 6.10.4\n", drifted)
}

// warnExpansionParametersDrift reports a replay whose recording was made with
// different expansion parameters than this run uses.
//
// Not an error, because a replay miss already is one and this is the earlier,
// more specific explanation for it: a pinned code system version changes which
// terminology requests the validator makes, so a mismatch here is the likely
// reason the misses are about to appear. Saying it up front beats leaving the
// user to work out why a recording that was complete yesterday no longer is.
//
// A recording made before this field existed carries no fingerprint and is left
// alone, the same way the validator-version check treats one.
func warnExpansionParametersDrift(w io.Writer, m *txreplay.Manifest, path string) error {
	if m == nil || m.ExpansionParameters == "" {
		return nil
	}
	current, err := txreplay.Fingerprint(path)
	if err != nil {
		return err
	}
	if current == m.ExpansionParameters {
		return nil
	}
	if path == "" {
		_, _ = fmt.Fprintln(w, "warn: recording was made with --expansion-parameters, this run passes none — re-record, or pass the same file")
		return nil
	}
	_, _ = fmt.Fprintln(w, "warn: recording was made with different --expansion-parameters than this run — re-record if requests come up missing")
	return nil
}

// txMissError turns unreplayable terminology requests into an actionable error.
// It returns nil when there were none.
func txMissError(misses []txreplay.Miss, dir, arg string) error {
	if len(misses) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d terminology request(s) were not in the recording in %s/:\n", len(misses), dir)
	for i, m := range misses {
		if i == maxReportedMisses {
			fmt.Fprintf(&b, "  … and %d more\n", len(misses)-maxReportedMisses)
			break
		}
		fmt.Fprintf(&b, "  %s\n", m)
	}
	fmt.Fprintf(&b, "Re-record with: fhirlint tx warm %s", arg)
	return errors.New(b.String())
}

// sinceChanged holds the absolute paths --since resolved from git, or nil when
// the flag is not in use. sinceExcluded collects the FHIR files that were
// dropped because they did not change, so --check-references can still index
// them (see filterSincePaths).
var (
	sinceChanged  map[string]bool
	sinceExcluded []string
)

// filterSincePaths drops paths that are unchanged against --since.
//
// Dropped paths are remembered rather than forgotten: the reference graph spans
// the whole dataset, so --check-references over a changed subset alone would
// report every reference into the unchanged remainder as unresolved. The
// excluded files are indexed for reference resolution without being validated.
func filterSincePaths(paths []string) []string {
	if sinceChanged == nil {
		return paths
	}
	kept := make([]string, 0, len(paths))
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			// Only fails if the working directory is gone. Validate rather than
			// silently skip — too much work is recoverable, a missed error is not.
			kept = append(kept, p)
			continue
		}
		// The spelling git's paths have, so a symlink or a short name on the
		// way to the repository doesn't hide every file (#681).
		if sinceChanged[input.CanonicalPath(abs)] {
			kept = append(kept, p)
			continue
		}
		sinceExcluded = append(sinceExcluded, p)
	}
	if n := len(paths) - len(kept); n > 0 {
		fmt.Fprintf(os.Stderr, "Skipped %d unchanged file(s) (--since %s)\n", n, flagSince)
	}
	return kept
}

func filterFHIRPaths(paths []string) []string {
	if !flagSkipNonFHIR {
		return paths
	}
	kept := make([]string, 0, len(paths))
	for _, p := range paths {
		if looksLikeFHIR(p) {
			kept = append(kept, p)
		}
	}
	if n := len(paths) - len(kept); n > 0 {
		fmt.Fprintf(os.Stderr, "Skipped %d non-FHIR file(s) (--skip-non-fhir)\n", n)
	}
	return kept
}

// resolveProfilesForPath returns the extra profiles that should be applied to
// filePath based on the profile-map. Keys are matched as FHIR resource type
// names first, then as filename globs; conditional entries apply when their
// FHIRPath condition holds (#524).
func resolveProfilesForPath(filePath string, profileMap profileMapping) []string {
	var extra []string
	for _, a := range resolveProfileEntries(filePath, profileMap) {
		extra = append(extra, a.Profile)
	}
	return extra
}

// optsWithProfileMap returns opts with extra profiles from profileMap appended.
func optsWithProfileMap(opts validator.Options, filePath string, profileMap profileMapping) validator.Options {
	extra := resolveProfilesForPath(filePath, profileMap)
	if len(extra) == 0 {
		return opts
	}
	opts.Profiles = append(append([]string{}, opts.Profiles...), extra...)
	return opts
}

// loadRepoIgnoreFile reads the .fhirlintignore in the working directory, or
// skips it under --no-repo-config with a note when there is one (#499).
func loadRepoIgnoreFile() ([]string, error) {
	const name = ".fhirlintignore"
	if noRepoConfig() {
		if _, err := os.Lstat(name); err == nil {
			fmt.Fprintf(os.Stderr, "note: ignoring %s (--no-repo-config)\n", name)
		}
		return nil, nil
	}
	return loadIgnoreFile(name)
}

// loadIgnoreFile reads a gitignore-style ignore file and returns its patterns.
// It refuses one that is a symbolic link out of its directory (#500).
func loadIgnoreFile(filename string) ([]string, error) {
	f, err := os.Open(filename) //nolint:gosec // filename is a constant (".fhirlintignore")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !input.Inside(filepath.Dir(filename), filename) {
		_ = f.Close()
		return nil, fmt.Errorf("%s is a symbolic link that leads outside its directory", filename)
	}
	defer func() { _ = f.Close() }()
	var patterns []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns, sc.Err()
}

// validateURLs fetches all URLs, applies --extract/--ignore to each response, and validates
// them in a single JVM invocation.
//
// The downloads outlive the call: the results name them, and the rules and the
// reference check read them after validation (#695). The caller runs the
// returned cleanup when it is done with the results; on an error the downloads
// are already gone.
func validateURLs(urls []string, opts validator.Options, httpTimeout time.Duration) (_ []*validator.Result, _ func(), err error) {
	ins := make([]*input.Input, 0, len(urls))
	remove := func() {
		for _, in := range ins {
			in.Cleanup()
		}
	}
	defer func() {
		if err != nil {
			remove()
		}
	}()

	for _, u := range urls {
		in, err := input.Resolve("", u, httpTimeout)
		if err != nil {
			return nil, nil, err
		}
		ins = append(ins, in)
	}

	if flagExtract != "" || len(flagIgnore) > 0 {
		for _, in := range ins {
			if err := preprocessJSON(in); err != nil {
				return nil, nil, err
			}
		}
	}

	paths := make([]string, len(ins))
	for i, in := range ins {
		paths[i] = in.Path
	}

	results, err := runValidation(paths, opts)
	if err != nil {
		return nil, nil, err
	}

	for i, r := range results {
		if i < len(ins) {
			r.Label = ins[i].Label
		}
	}
	return results, remove, nil
}

// extractEachElements reads the input file, extracts the array at jsonPath, and writes
// each element to its own temp file. Returns one Input per element (caller must Cleanup).
func extractEachElements(in *input.Input, jsonPath string) ([]*input.Input, error) {
	data, err := os.ReadFile(in.Path)
	if err != nil {
		return nil, err
	}

	arr := gjson.Get(string(data), gjsonPath(jsonPath))
	if !arr.Exists() {
		return nil, fmt.Errorf("--extract-each: path %q not found in input", jsonPath)
	}
	if !arr.IsArray() {
		return nil, fmt.Errorf("--extract-each: path %q is not an array", jsonPath)
	}
	elements := arr.Array()
	if len(elements) == 0 {
		return nil, fmt.Errorf("--extract-each: array at %q is empty", jsonPath)
	}

	var ins []*input.Input
	for i, elem := range elements {
		label := fmt.Sprintf("%s[%d]", in.Label, i)
		if rt := elem.Get("resourceType"); rt.Exists() {
			if id := elem.Get("id"); id.Exists() {
				label = fmt.Sprintf("%s[%d] (%s/%s)", in.Label, i, rt.String(), id.String())
			}
		}

		f, ferr := os.CreateTemp("", "fhirlint-extract-*.json")
		if ferr != nil {
			for _, t := range ins {
				t.Cleanup()
			}
			return nil, fmt.Errorf("creating temp file for element %d: %w", i, ferr)
		}
		_, werr := f.WriteString(elem.Raw)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(f.Name())
			for _, t := range ins {
				t.Cleanup()
			}
			if werr != nil {
				return nil, werr
			}
			return nil, cerr
		}

		ins = append(ins, &input.Input{
			Source:   input.SourceFile,
			Path:     f.Name(),
			TempFile: f.Name(),
			Label:    label,
		})
	}
	return ins, nil
}

// extractEachAndValidate extracts array elements from in, validates them in one JVM call,
// and sets each result's label to the element label (filename[i] or filename[i] (Type/id)).
//
// The element files outlive the call, for the same reason as validateURLs':
// the caller runs the returned cleanup when it is done with the results (#695).
func extractEachAndValidate(in *input.Input, opts validator.Options) ([]*validator.Result, func(), error) {
	ins, err := extractEachElements(in, flagExtractEach)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		for _, t := range ins {
			t.Cleanup()
		}
	}

	paths := make([]string, len(ins))
	for i, t := range ins {
		paths[i] = t.Path
	}

	results, err := runValidation(paths, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	for i, r := range results {
		if i < len(ins) {
			r.Label = ins[i].Label
		}
	}
	return results, cleanup, nil
}

// timeNow is a variable so tests can override it.
var timeNow = func() time.Time { return time.Now().UTC() }

// onceWarner prints at most one warning, however many times it is called.
//
// A broken result cache fails identically for every file in the run, so
// reporting each one would bury the validation output under hundreds of copies
// of the same line — which is its own kind of unreadable.
type onceWarner struct {
	w    io.Writer
	sent bool
}

func (o *onceWarner) warn(format string, args ...interface{}) {
	if o.sent {
		return
	}
	o.sent = true
	_, _ = fmt.Fprintf(o.w, format, args...)
}

// cacheDirFromConfig records that --cache-dir came from fhirlint.yml rather
// than the command line, which makes it as untrusted as the repository (#498).
var cacheDirFromConfig bool

// checkCacheDir refuses a result cache the validated repository could have
// filled. An entry is looked up by a hash of the file and the options, which
// anyone can compute, so a cache inside the working directory or inside an
// input's directory lets the repository commit "valid, no issues" for files
// that are not (#498). That covers a cache-dir set in fhirlint.yml and the
// default under a HOME that points into the workspace, as it can in CI. A
// --cache-dir on the command line or FHIRLINT_CACHE_DIR is the caller's
// choice and is only checked for ownership.
func checkCacheDir(cacheDir string, untrusted bool, paths []string) error {
	if untrusted {
		roots := []string{"."}
		seen := map[string]bool{}
		for _, p := range paths {
			if d := filepath.Dir(p); !seen[d] {
				seen[d] = true
				roots = append(roots, d)
			}
		}
		for _, r := range roots {
			if input.Within(r, cacheDir) {
				return fmt.Errorf("the cache directory %s lies inside %s, which the validated files could fill; pass --cache-dir on the command line to use it anyway", absOrSame(cacheDir), absOrSame(r))
			}
		}
	}
	return resultcache.CheckDir(cacheDir)
}

func absOrSame(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// runWithCache validates the given paths, consulting the result cache when --cache is enabled.
// Cached results are used as-is; uncached paths are passed to the validator.
// Fresh results are written back to the cache for future runs.
func runWithCache(paths []string, opts validator.Options) ([]*validator.Result, error) {
	if !flagCache || len(paths) == 0 {
		return runValidation(paths, opts)
	}

	// --cache must never fail a run: it is an optimisation, and a validation
	// result does not depend on it. It must not fail *quietly* either — a cache
	// that cannot be written looks exactly like a cache that keeps missing, and
	// the user goes on paying full validation cost for a flag they asked for
	// (#316). One warning per run, not one per file.
	warn := onceWarner{w: os.Stderr}

	cacheDir := flagCacheDir
	if cacheDir == "" {
		dir, err := cache.ResultCacheDir()
		if err != nil {
			warn.warn("warn: --cache is set but the cache directory could not be resolved (%v) — running without it\n", err)
			return runValidation(paths, opts)
		}
		cacheDir = dir
	}
	// Untrusted: a cache-dir from fhirlint.yml, or the default under HOME.
	// --cache-dir and FHIRLINT_CACHE_DIR are the caller's own choice.
	untrusted := cacheDirFromConfig || (flagCacheDir == "" && strings.TrimSpace(os.Getenv(cache.DirEnvVar)) == "")
	if err := checkCacheDir(cacheDir, untrusted, paths); err != nil {
		warn.warn("warn: --cache is set but %v — running without it\n", err)
		return runValidation(paths, opts)
	}

	// The file-valued options go into the key as content fingerprints rather
	// than paths, so editing one invalidates the entry and moving it does not.
	expansionFingerprint, err := txreplay.Fingerprint(opts.ExpansionParameters)
	if err != nil {
		return nil, err
	}
	settingsFingerprint, err := txreplay.Fingerprint(opts.FHIRSettings)
	if err != nil {
		return nil, err
	}
	var poFingerprints []string
	for _, po := range opts.POFiles {
		fp, err := txreplay.Fingerprint(po)
		if err != nil {
			return nil, err
		}
		poFingerprints = append(poFingerprints, fp)
	}

	keyOpts := resultcache.KeyOpts{
		FhirlintVersion: fhirlintVersion(),
		// The version that will actually run, not the flag: an unset
		// --validator-version means "whatever is installed", which `fhirlint
		// update` changes without the command line changing (#417), and --jar
		// replaces both (#450).
		ValidatorVersion:    cacheKeyValidator(opts),
		Options:             opts,
		ExpansionParameters: expansionFingerprint,
		FHIRSettings:        settingsFingerprint,
		POFiles:             poFingerprints,
	}

	keys := make([]string, len(paths))
	cachedResults := make([]*validator.Result, len(paths))
	var uncachedPaths []string
	var uncachedIdx []int

	for i, p := range paths {
		key, err := resultcache.Key(p, keyOpts)
		if err != nil {
			uncachedPaths = append(uncachedPaths, p)
			uncachedIdx = append(uncachedIdx, i)
			continue
		}
		keys[i] = key
		entry, err := resultcache.Get(cacheDir, key)
		if err == nil {
			r := entry.Result
			r.Cached = true
			// The time of the run that filled the entry, not of this one:
			// --slowest would rank files by work this run did not do.
			r.DurationMs = 0
			cachedResults[i] = &r
		} else {
			// A missing entry is the normal case and says nothing. Anything else
			// — no permission, an unreadable directory — is worth one line.
			if !os.IsNotExist(err) {
				warn.warn("warn: --cache is set but the cache could not be read (%v) — validating without it\n", err)
			}
			uncachedPaths = append(uncachedPaths, p)
			uncachedIdx = append(uncachedIdx, i)
		}
	}

	var fresh []*validator.Result
	if len(uncachedPaths) > 0 {
		var err error
		fresh, err = runValidation(uncachedPaths, opts)
		if err != nil {
			return nil, err
		}
		for j, r := range fresh {
			i := uncachedIdx[j]
			// A crash or a file left unvalidated is not a verdict on the
			// content; caching it would replay it after the cause is gone.
			if keys[i] != "" && !r.Incomplete() {
				if err := resultcache.Put(cacheDir, keys[i], resultcache.Entry{
					CachedAt:        timeNow(),
					FhirlintVersion: keyOpts.FhirlintVersion,
					Result:          withoutDuration(*r),
				}); err != nil {
					warn.warn("warn: --cache is set but results could not be written to %s (%v) — the next run will revalidate\n",
						cacheDir, err)
				}
			}
		}
	}

	results := make([]*validator.Result, len(paths))
	freshIdx := 0
	for i := range paths {
		if cachedResults[i] != nil {
			results[i] = cachedResults[i]
		} else {
			results[i] = fresh[freshIdx]
			freshIdx++
		}
	}
	return results, nil
}

// bundleEntryJSON holds just enough of an entry to extract the resource.
type bundleEntryJSON struct {
	Resource json.RawMessage `json:"resource"`
}

type bundleJSON struct {
	ResourceType string            `json:"resourceType"`
	Entry        []bundleEntryJSON `json:"entry"`
}

// expandBundleEntries reads path, and if it is a FHIR Bundle, writes each
// entry.resource to a temp file. Returns nil when the file is not a Bundle or
// has no entries. Labels use "basename → entry[N] (ResourceType/id)" format.
// The caller must call Cleanup() on every returned Input.
func expandBundleEntries(path string) ([]*input.Input, error) {
	data, err := os.ReadFile(path) //nolint:gosec // validated upstream
	if err != nil {
		return nil, err
	}
	var b bundleJSON
	if err := json.Unmarshal(data, &b); err != nil || b.ResourceType != "Bundle" {
		return nil, nil
	}
	base := filepath.Base(path)
	var ins []*input.Input
	for i, entry := range b.Entry {
		if len(entry.Resource) == 0 || string(entry.Resource) == "null" {
			continue
		}
		var res struct {
			ResourceType string `json:"resourceType"`
			ID           string `json:"id"`
		}
		_ = json.Unmarshal(entry.Resource, &res)

		label := fmt.Sprintf("%s → entry[%d]", base, i)
		if res.ResourceType != "" {
			if res.ID != "" {
				label = fmt.Sprintf("%s → entry[%d] (%s/%s)", base, i, res.ResourceType, res.ID)
			} else {
				label = fmt.Sprintf("%s → entry[%d] (%s)", base, i, res.ResourceType)
			}
		}

		f, ferr := os.CreateTemp("", "fhirlint-entry-*.json")
		if ferr != nil {
			for _, t := range ins {
				t.Cleanup()
			}
			return nil, fmt.Errorf("entry %d: %w", i, ferr)
		}
		_, writeErr := f.Write(entry.Resource)
		closeErr := f.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(f.Name())
			for _, t := range ins {
				t.Cleanup()
			}
			if writeErr != nil {
				return nil, writeErr
			}
			return nil, closeErr
		}
		ins = append(ins, &input.Input{
			Source:   input.SourceFile,
			Path:     f.Name(),
			TempFile: f.Name(),
			Label:    label,
		})
	}
	return ins, nil
}

// preprocessedInput applies --extract and --ignore to path by writing the result
// to a temp file. Returns an Input pointing to the temp file on success.
// If no preprocessing flags are set, returns an Input wrapping the original path.
// The caller must call Cleanup() on the returned Input.
func preprocessedInput(path string) (*input.Input, error) {
	if flagExtract == "" && len(flagIgnore) == 0 {
		return &input.Input{Source: input.SourceFile, Path: path, Label: path}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // validated upstream
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(strings.TrimSpace(string(data)), "<") {
		return preprocessedXMLInput(path, data)
	}
	raw := string(data)
	if flagExtract != "" {
		p := gjsonPath(flagExtract)
		extracted := gjson.Get(raw, p)
		if !extracted.Exists() {
			return nil, fmt.Errorf("--extract: path %q not found in input", flagExtract)
		}
		raw = extracted.Raw
	}
	for _, ign := range flagIgnore {
		raw = deleteJSONPath(raw, gjsonPath(ign))
	}
	f, ferr := os.CreateTemp("", "fhirlint-dir-*.json")
	if ferr != nil {
		return nil, fmt.Errorf("creating temp file: %w", ferr)
	}
	_, writeErr := f.WriteString(raw)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(f.Name())
		return nil, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(f.Name())
		return nil, closeErr
	}
	return &input.Input{
		Source:   input.SourceFile,
		Path:     f.Name(),
		TempFile: f.Name(),
		Label:    path,
	}, nil
}

// preprocessedXMLInput applies --extract and/or --ignore to XML data and writes
// the result to a temp .xml file. The caller must call Cleanup() on the returned Input.
func preprocessedXMLInput(origPath string, data []byte) (*input.Input, error) {
	result := data
	var xmlErr error
	if flagExtract != "" {
		result, xmlErr = xmlExtract(result, flagExtract)
		if xmlErr != nil {
			return nil, xmlErr
		}
	}
	if len(flagIgnore) > 0 {
		paths := make([][]string, len(flagIgnore))
		for i, ign := range flagIgnore {
			paths[i] = xmlPathSegments(ign)
		}
		result, xmlErr = xmlDeletePaths(result, paths)
		if xmlErr != nil {
			return nil, fmt.Errorf("--ignore on XML: %w", xmlErr)
		}
	}
	f, ferr := os.CreateTemp("", "fhirlint-dir-*.xml")
	if ferr != nil {
		return nil, fmt.Errorf("creating temp file: %w", ferr)
	}
	_, writeErr := f.Write(result)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(f.Name())
		return nil, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(f.Name())
		return nil, closeErr
	}
	return &input.Input{
		Source:   input.SourceFile,
		Path:     f.Name(),
		TempFile: f.Name(),
		Label:    origPath,
	}, nil
}

// validateEntryInputs validates a set of bundle entry temp files, applying
// profile-map per resource type and overrides via the bundle's source path.
// Results get the entry label and bundlePath as Filename.
func validateEntryInputs(ins []*input.Input, bundlePath string, opts validator.Options, profileMap profileMapping, overrides []configOverride) ([]*validator.Result, error) {
	type group struct {
		paths  []string
		labels []string
		opts   validator.Options
	}
	groupMap := map[string]*group{}
	for _, in := range ins {
		g := optsWithProfileMap(opts, in.Path, profileMap) // resource-type based profile lookup
		g = mergeOverrideOpts(g, matchingOverrides(bundlePath, overrides))
		key := optsGroupKey(g)
		if _, ok := groupMap[key]; !ok {
			groupMap[key] = &group{opts: g}
		}
		groupMap[key].paths = append(groupMap[key].paths, in.Path)
		groupMap[key].labels = append(groupMap[key].labels, in.Label)
	}

	keys := make([]string, 0, len(groupMap))
	for k := range groupMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var results []*validator.Result
	for _, k := range keys {
		g := groupMap[k]
		rs, err := runWithCache(g.paths, g.opts)
		if err != nil {
			return nil, err
		}
		for i, r := range rs {
			r.Filename = bundlePath
			r.Label = g.labels[i]
		}
		results = append(results, rs...)
	}
	return results, nil
}

// validateNDJSON splits an NDJSON file into per-line temp files, optionally
// applies --extract / --ignore preprocessing, and validates them in a single JVM invocation.
func validateNDJSON(path string, opts validator.Options, profileMap profileMapping, overrides []configOverride) ([]*validator.Result, error) {
	ins, err := ndjson.Split(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, t := range ins {
			t.Cleanup()
		}
	}()

	if len(ins) == 0 {
		return nil, nil
	}

	if flagExtract != "" || len(flagIgnore) > 0 {
		for _, t := range ins {
			if err := preprocessJSON(t); err != nil {
				return nil, err
			}
		}
	}

	paths := make([]string, len(ins))
	for i, t := range ins {
		paths[i] = t.Path
	}

	fileOpts := optsWithProfileMap(opts, path, profileMap)
	fileOpts = mergeOverrideOpts(fileOpts, matchingOverrides(path, overrides))
	rs, err := runWithCache(paths, fileOpts)
	if err != nil {
		return nil, err
	}
	for i, r := range rs {
		r.Label = ins[i].Label
		r.Filename = path
	}
	return rs, nil
}

// validateDir finds all .json/.xml/.ndjson files and validates them.
// Files are grouped by their merged validator options (profile-map + overrides)
// and validated in one JVM invocation per group.
// NDJSON files are expanded into per-line resources before grouping.
func validateDir(dir string, opts validator.Options, excludePatterns []string, profileMap profileMapping, overrides []configOverride) ([]*validator.Result, error) {
	paths, err := collectFHIRPaths(&input.Input{Source: input.SourceDir, Path: dir}, excludePatterns)
	if err != nil {
		return nil, err
	}
	return validatePaths(paths, opts, profileMap, overrides)
}

// validatePaths validates an already-collected set of FHIR file paths, grouping
// them into as few JVM invocations as possible. It is shared by directory input
// and by multiple positional file arguments.
func validatePaths(paths []string, opts validator.Options, profileMap profileMapping, overrides []configOverride) ([]*validator.Result, error) {
	paths = filterSincePaths(filterFHIRPaths(paths))
	if len(paths) == 0 {
		return nil, nil
	}

	// Separate NDJSON files from regular files — they need per-line expansion.
	var regularPaths, ndjsonPaths []string
	for _, p := range paths {
		if ndjson.IsNDJSON(p) {
			ndjsonPaths = append(ndjsonPaths, p)
		} else {
			regularPaths = append(regularPaths, p)
		}
	}

	var allResults []*validator.Result

	// Validate NDJSON files.
	for _, p := range ndjsonPaths {
		rs, err := validateNDJSON(p, opts, profileMap, overrides)
		if err != nil {
			return nil, err
		}
		allResults = append(allResults, rs...)
	}

	if len(regularPaths) == 0 {
		return allResults, nil
	}

	// Apply --extract / --ignore: preprocess each file into a temp copy.
	// Files that fail (e.g. extract path not found) produce a synthetic error
	// result and are skipped from validation.
	tempPathToOrig := make(map[string]string)
	if flagExtract != "" || len(flagIgnore) > 0 {
		var preprocessedIns []*input.Input
		for _, p := range regularPaths {
			in, perr := preprocessedInput(p)
			if perr != nil {
				allResults = append(allResults, &validator.Result{
					Filename: p,
					Label:    p,
					Valid:    false,
					Issues: []validator.Issue{{
						Severity:  "error",
						Message:   perr.Error(),
						MessageID: "fhirlint-preprocess",
					}},
				})
				continue
			}
			preprocessedIns = append(preprocessedIns, in)
			if in.TempFile != "" {
				tempPathToOrig[in.Path] = p
			}
		}
		defer func() {
			for _, in := range preprocessedIns {
				in.Cleanup()
			}
		}()
		regularPaths = make([]string, len(preprocessedIns))
		for i, in := range preprocessedIns {
			regularPaths[i] = in.Path
		}
	}

	// origPath maps a (possibly temp) validation path back to the original file path.
	origPath := func(p string) string {
		if orig, ok := tempPathToOrig[p]; ok {
			return orig
		}
		return p
	}

	if len(regularPaths) == 0 {
		return allResults, nil
	}

	// Expand bundle entries when --bundle-entries is set.
	// Entry temp files are added to regularPaths so they go through the normal
	// grouping. entryMetaMap tracks their bundle path and display label.
	type entryMeta struct {
		bundlePath string
		label      string
	}
	entryMetaMap := make(map[string]entryMeta)
	if flagBundleEntries {
		var entryInputs []*input.Input
		for _, p := range regularPaths {
			ins, berr := expandBundleEntries(origPath(p))
			if berr != nil {
				return nil, berr
			}
			for _, in := range ins {
				entryMetaMap[in.Path] = entryMeta{bundlePath: origPath(p), label: in.Label}
				entryInputs = append(entryInputs, in)
			}
		}
		if len(entryInputs) > 0 {
			defer func() {
				for _, in := range entryInputs {
					in.Cleanup()
				}
			}()
			for _, in := range entryInputs {
				regularPaths = append(regularPaths, in.Path)
			}
		}
	}

	// remapResult fills r.Filename and r.Label from entryMetaMap or origPath.
	remapResult := func(r *validator.Result) {
		if meta, ok := entryMetaMap[r.Filename]; ok {
			r.Filename = meta.bundlePath
			r.Label = meta.label
		} else {
			r.Filename = origPath(r.Filename)
			r.Label = r.Filename
		}
	}

	// Fast path: no per-file option overrides — single JVM invocation.
	if len(profileMap) == 0 && !hasValidatorOverrides(overrides) && len(entryMetaMap) == 0 {
		results, err := runWithCache(regularPaths, opts)
		if err != nil {
			return nil, err
		}
		for _, r := range results {
			remapResult(r)
		}
		return append(allResults, results...), nil
	}

	// Group files by their merged validator options for minimal JVM invocations.
	// Entry files use their resource type for profile-map lookup; override lookup
	// uses the bundle path. Regular files use the original (pre-preprocessing) path.
	type group struct {
		paths []string
		opts  validator.Options
	}
	groupMap := map[string]*group{}
	for _, p := range regularPaths {
		var profileLookupPath, overrideLookupPath string
		if meta, ok := entryMetaMap[p]; ok {
			profileLookupPath = p // temp file — peekResourceType reads the entry resource
			overrideLookupPath = meta.bundlePath
		} else {
			profileLookupPath = origPath(p)
			overrideLookupPath = origPath(p)
		}
		g := opts
		extra := resolveProfilesForPath(profileLookupPath, profileMap)
		if len(extra) > 0 {
			g.Profiles = append(append([]string{}, g.Profiles...), extra...)
		}
		g = mergeOverrideOpts(g, matchingOverrides(overrideLookupPath, overrides))
		key := optsGroupKey(g)
		if _, ok := groupMap[key]; !ok {
			groupMap[key] = &group{opts: g}
		}
		groupMap[key].paths = append(groupMap[key].paths, p)
	}

	keys := make([]string, 0, len(groupMap))
	for k := range groupMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		g := groupMap[k]
		rs, rerr := runWithCache(g.paths, g.opts)
		if rerr != nil {
			return nil, rerr
		}
		for _, r := range rs {
			remapResult(r)
		}
		allResults = append(allResults, rs...)
	}
	return allResults, nil
}

// preprocessJSON applies --extract and --ignore to the input file in-place.
// writePreprocessed stores preprocessed content for in without destroying a
// user-supplied file.
//
// When in already owns a temp file (stdin, --url) it is rewritten in place —
// nothing of the user's is at stake there. Otherwise a temp copy is created and
// in is repointed at it, leaving the original file untouched. Writing straight
// back to in.Path used to silently overwrite the input (#257).
func writePreprocessed(in *input.Input, data []byte) error {
	if in.TempFile != "" {
		// in.Path is a temp file this process created, not user-controlled.
		return os.WriteFile(in.Path, data, 0600) //nolint:gosec // writing back to our own temp file
	}
	f, err := os.CreateTemp("", "fhirlint-preprocessed-*"+filepath.Ext(in.Path))
	if err != nil {
		return err
	}
	name := f.Name()
	if _, werr := f.Write(data); werr != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return werr
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(name)
		return cerr
	}
	in.Path = name
	in.TempFile = name
	return nil
}

func preprocessJSON(in *input.Input) error {
	data, err := os.ReadFile(in.Path)
	if err != nil {
		return err
	}

	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "<") {
		result := data
		var xmlErr error
		if flagExtract != "" {
			result, xmlErr = xmlExtract(result, flagExtract)
			if xmlErr != nil {
				return xmlErr
			}
		}
		if len(flagIgnore) > 0 {
			paths := make([][]string, len(flagIgnore))
			for i, ign := range flagIgnore {
				paths[i] = xmlPathSegments(ign)
			}
			result, xmlErr = xmlDeletePaths(result, paths)
			if xmlErr != nil {
				return fmt.Errorf("--ignore on XML: %w", xmlErr)
			}
		}
		if flagExtract != "" || len(flagIgnore) > 0 {
			return writePreprocessed(in, result)
		}
		return nil
	}

	raw := string(data)

	if flagExtract != "" {
		path := gjsonPath(flagExtract)
		extracted := gjson.Get(raw, path)
		if !extracted.Exists() {
			return fmt.Errorf("--extract: path %q not found in input", flagExtract)
		}
		raw = extracted.Raw
	}

	for _, ignore := range flagIgnore {
		raw = deleteJSONPath(raw, gjsonPath(ignore))
	}

	return writePreprocessed(in, []byte(raw))
}

// gjsonPath converts a simple JSONPath ($.foo.bar[0]) to gjson syntax (foo.bar.0).
func gjsonPath(p string) string {
	p = strings.TrimPrefix(p, "$.")
	p = strings.TrimPrefix(p, "$")
	p = strings.ReplaceAll(p, "[", ".")
	p = strings.ReplaceAll(p, "]", "")
	return p
}

// deleteJSONPath removes a key from a JSON document using gjson to locate it.
// This is a best-effort deletion for top-level and nested keys.
func deleteJSONPath(raw, path string) string {
	result := gjson.Get(raw, path)
	if !result.Exists() {
		return raw
	}
	// Use gjson result index to cut the key out of the raw JSON.
	// For complex nested deletion we rely on re-marshaling.
	var obj interface{}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return raw
	}
	deleteNestedKey(obj, strings.Split(path, "."))
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return string(out)
}

func deleteNestedKey(obj interface{}, parts []string) {
	if len(parts) == 0 {
		return
	}
	switch v := obj.(type) {
	case map[string]interface{}:
		if len(parts) == 1 {
			delete(v, parts[0])
			return
		}
		child, ok := v[parts[0]]
		if !ok {
			return
		}
		// $.name[0]: remove that element from the array the key holds.
		if arr, isArr := child.([]interface{}); isArr && len(parts) == 2 {
			if i, err := strconv.Atoi(parts[1]); err == nil {
				if i >= 0 && i < len(arr) {
					v[parts[0]] = append(arr[:i:i], arr[i+1:]...)
				}
				return
			}
		}
		deleteNestedKey(child, parts[1:])
	case []interface{}:
		// An index ($.name[0].family, as gjsonPath writes it: name.0.family)
		// follows that one element. Before #624 it was passed on to every
		// element as a key named "0", so an indexed --ignore removed nothing.
		// An index as the last part can't remove the element here, because
		// the slice belongs to the parent, so it is left for the parent case.
		if i, err := strconv.Atoi(parts[0]); err == nil {
			if i >= 0 && i < len(v) && len(parts) > 1 {
				deleteNestedKey(v[i], parts[1:])
			}
			return
		}
		// Without an index the path applies to every element.
		for _, item := range v {
			deleteNestedKey(item, parts)
		}
	}
}

func outputFile(ext string) string {
	if flagOutput == "" {
		return ""
	}
	// If --output has no extension matching the format, append it.
	if !strings.HasSuffix(flagOutput, "."+ext) && len(flagFormat) > 1 {
		return flagOutput + "." + ext
	}
	return flagOutput
}

// reportRuleOutcome prints the warnings a selector rule earns: expired, unused,
// or about to lapse. kind names the config section ("suppress",
// "severity-override") and label is how the rule is shown to the user.
func reportRuleOutcome(o suppress.Outcome, kind string, rule suppress.Rule, label string) {
	verb := "suppresses"
	if kind == "severity-override" {
		verb = "changes"
	}
	switch {
	case o.Expired:
		// Say this loudly: findings this rule used to hold down are back at their
		// reported severity, and without the reason a build failing again looks
		// arbitrary.
		fmt.Fprintf(os.Stderr, "warn: %s rule %q expired on %s and no longer %s anything\n",
			kind, label, rule.Expires.Format("2006-01-02"), verb)
	case o.Matches == 0:
		fmt.Fprintf(os.Stderr, "warn: %s rule %q matched 0 issues\n", kind, label)
	}
	if o.ExpiresSoon {
		fmt.Fprintf(os.Stderr, "warn: %s rule %q expires on %s\n",
			kind, label, rule.Expires.Format("2006-01-02"))
	}
}

// buildSeverityOverrides reads the `severity-override:` list from the config.
// There is no CLI flag: a re-levelling carries a reason and usually an expiry,
// which is config, not something you retype on every invocation.
func buildSeverityOverrides() ([]suppress.SeverityRule, error) {
	if !viper.IsSet("severity-override") {
		return nil, nil
	}
	raw, ok := viper.Get("severity-override").([]interface{})
	if !ok {
		return nil, fmt.Errorf("severity-override config must be a list")
	}
	var rules []suppress.SeverityRule
	for _, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf(
				"severity-override rule must be a map with a selector and a severity, got %T", item)
		}
		r, err := suppress.ParseSeverityMap(m)
		if err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	// Same policy as suppression, deliberately: a rule that stops an error
	// failing the build needs a recorded why just as much when it downgrades the
	// finding as when it hides it.
	return rules, checkSuppressReasons(suppress.Selectors(rules), "severity-override")
}

// buildSuppressRules merges --suppress CLI flags with suppress rules from fhirlint.yml.
// CLI flags take precedence: if any --suppress flag was given, config rules are ignored.
func buildSuppressRules(cmd *cobra.Command) ([]suppress.Rule, error) {
	var rules []suppress.Rule
	if cmd.Flags().Changed("suppress") {
		for _, s := range flagSuppress {
			r, err := suppress.ParseCLI(s)
			if err != nil {
				return nil, err
			}
			rules = append(rules, r)
		}
		return rules, checkSuppressReasons(rules, "--suppress")
	}
	if viper.IsSet("suppress") {
		parsed, err := parseSuppressFromConfig(viper.Get("suppress"))
		if err != nil {
			return nil, err
		}
		return parsed, checkSuppressReasons(parsed, "suppress")
	}
	return nil, nil
}

// checkSuppressReasons enforces require-suppress-reason. It is called for every
// source of suppression rules — CLI flags, the global config, and per-file
// overrides — because a policy that only covers one of them is trivially
// sidestepped by moving the rule somewhere else.
func checkSuppressReasons(rules []suppress.Rule, source string) error {
	if !flagRequireSuppressReason {
		return nil
	}
	missing := suppress.WithoutReason(rules)
	if len(missing) == 0 {
		return nil
	}
	raws := make([]string, len(missing))
	for i, r := range missing {
		raws[i] = strconv.Quote(r.Raw)
	}
	return fmt.Errorf(
		"require-suppress-reason is set, but %d %s rule(s) have no reason: %s",
		len(missing), source, strings.Join(raws, ", "))
}

// applyCustomChecks runs the custom FHIRPath rule engine and the built-in
// style/naming lint engine against each result's resource, merging findings as
// issues. Each resource is read once and shared by both engines. Both engines
// operate on JSON only; XML resources are skipped with a notice.
func applyCustomChecks(_ *cobra.Command, results []*validator.Result) error {
	ruleEngine, err := buildRuleEngine()
	if err != nil {
		return err
	}
	lintEngine, err := buildLintEngine()
	if err != nil {
		return err
	}
	if ruleEngine == nil && lintEngine == nil {
		return nil
	}
	skippedXML := 0
	for _, res := range results {
		if res.Filename == "" {
			continue
		}
		content, rerr := os.ReadFile(res.Filename) //nolint:gosec // path from resolved input
		if rerr != nil {
			continue // temp file already cleaned up, or unreadable — nothing to check
		}
		if isXMLContent(content) {
			skippedXML++
			continue
		}
		if ruleEngine != nil {
			ruleEngine.EvaluateResult(res, content)
		}
		if lintEngine != nil {
			lintEngine.EvaluateResult(res, content)
		}
	}
	if skippedXML > 0 {
		fmt.Fprintf(os.Stderr, "warn: custom rules/lint skipped %d XML resource(s) — they support JSON input only\n", skippedXML)
	}
	return nil
}

// runValidation validates paths using either a running validator server
// (--server) or a per-run JVM, returning results in input order. Both backends
// share the same signature so every call site dispatches transparently.
func runValidation(paths []string, opts validator.Options) ([]*validator.Result, error) {
	if flagServer != "" {
		return validator.RunMultipleViaServer(flagServer, paths, opts)
	}
	return validator.RunMultiple(paths, opts)
}

// applyReferenceCheck indexes every validated JSON resource and reports literal
// references that do not resolve within the set. It reads each file once, builds
// a shared index, then checks each resource. XML resources are skipped.
// applyReferenceCheck resolves every literal reference in the validated set.
//
// indexOnly names files that are part of the dataset but were not validated —
// currently the ones --since dropped as unchanged. They are added to the
// identity index but never checked themselves, so a changed resource pointing
// into the unchanged remainder resolves instead of being reported as dangling.
func applyReferenceCheck(results []*validator.Result, indexOnly []string) {
	type parsed struct {
		res *validator.Result
		raw []byte
	}
	docs := make([]parsed, 0, len(results))
	index := refcheck.NewIndex()
	skippedXML := 0
	for _, p := range indexOnly {
		content, err := os.ReadFile(p) //nolint:gosec // path from resolved input
		if err != nil || isXMLContent(content) {
			continue
		}
		index.Add(content)
	}
	for _, res := range results {
		if res.Filename == "" {
			continue
		}
		content, err := os.ReadFile(res.Filename) //nolint:gosec // path from resolved input
		if err != nil {
			continue // temp file already cleaned up, or unreadable
		}
		if isXMLContent(content) {
			skippedXML++
			continue
		}
		index.Add(content)
		docs = append(docs, parsed{res: res, raw: content})
	}
	for _, d := range docs {
		found, unresolved := refcheck.CheckWithRefs(d.raw, index)
		d.res.Issues = dropDuplicateBundleRefWarnings(d.res.Issues, unresolved)
		found = dropBundleNotRESTfulTheValidatorReported(found, d.res.Issues)
		if len(found) == 0 {
			continue
		}
		d.res.Issues = append(d.res.Issues, found...)
		for _, iss := range found {
			if iss.Severity == "error" || iss.Severity == "fatal" {
				d.res.Valid = false
			}
		}
	}
	if skippedXML > 0 {
		fmt.Fprintf(os.Stderr, "warn: reference check skipped %d XML resource(s) — it supports JSON input only\n", skippedXML)
	}
}

// bundleNotLocalMessageID is the validator's message for a urn: reference that
// no entry of the enclosing Bundle carries. It is the one reference message the
// validator emits by default — its own reference resolution sits behind
// -check-references, which defaults to off and which fhirlint does not pass.
const bundleNotLocalMessageID = "Bundle_BUNDLE_Not_Local"

// dropDuplicateBundleRefWarnings removes the validator's Bundle_BUNDLE_Not_Local
// warning for references that the reference check reports as unresolved in its
// own right.
//
// Both describe the same dangling reference, under two severities and two
// spellings of the path, and --group cannot fold them together because the
// messages differ. The reference check's version is the one to keep: it is an
// error rather than a warning, it says what was searched, and it spans the whole
// validated set rather than one Bundle (#436).
//
// That wider scope is also why this is matched per reference rather than applied
// to every Bundle_BUNDLE_Not_Local issue. A urn: that the validator cannot find
// in this Bundle may well resolve against another file in the run; the reference
// check then reports nothing, and the validator's warning is the only account of
// that and stays.
//
// Runs before suppression and before --redact, so a dropped row is not counted
// as suppressed and the message text is still intact to match against.
func dropDuplicateBundleRefWarnings(issues []validator.Issue, unresolved map[string]struct{}) []validator.Issue {
	if len(issues) == 0 || len(unresolved) == 0 {
		return issues
	}
	out := make([]validator.Issue, 0, len(issues))
	for _, iss := range issues {
		if iss.MessageID == bundleNotLocalMessageID && mentionsAnyRef(iss.Message, unresolved) {
			continue
		}
		out = append(out, iss)
	}
	return out
}

// bundleNotRESTfulMessageID is the validator's warning for a Type/id reference
// that matches a Bundle entry by type and id but cannot resolve, because the
// entry holding it has a fullUrl that is not RESTful. Validator 7.0.7 and later
// emit it for every FHIR version; 6.10.x only for R5 and later (#757).
const bundleNotRESTfulMessageID = "BUNDLE_BUNDLE_POSSIBLE_MATCH_NOT_RESTFUL"

// dropBundleNotRESTfulTheValidatorReported removes the reference check's
// ref:bundle-not-restful findings for references the validator already
// reported under BUNDLE_BUNDLE_POSSIBLE_MATCH_NOT_RESTFUL.
//
// The opposite way round from dropDuplicateBundleRefWarnings, on purpose. Here
// both say the same thing with the same severity and the same scope (one
// Bundle), and the validator's message has the id that suppressions and
// baselines written against 7.0.7 and later already use. The reference check's
// finding is what an older validator, which resolved these references for R4,
// does not report at all.
func dropBundleNotRESTfulTheValidatorReported(found, validatorIssues []validator.Issue) []validator.Issue {
	reported := map[string]struct{}{}
	for _, iss := range found {
		if ref, ok := refcheck.BundleNotRESTfulRef(iss); ok {
			reported[ref] = struct{}{}
		}
	}
	if len(reported) == 0 {
		return found
	}
	byValidator := map[string]struct{}{}
	for _, iss := range validatorIssues {
		if iss.MessageID != bundleNotRESTfulMessageID {
			continue
		}
		for ref := range reported {
			if strings.Contains(iss.Message, ref) {
				byValidator[ref] = struct{}{}
			}
		}
	}
	if len(byValidator) == 0 {
		return found
	}
	out := found[:0:0]
	for _, iss := range found {
		if ref, ok := refcheck.BundleNotRESTfulRef(iss); ok {
			if _, dup := byValidator[ref]; dup {
				continue
			}
		}
		out = append(out, iss)
	}
	return out
}

// mentionsAnyRef reports whether a validator message names one of the given
// references.
//
// Containment rather than a suffix match, because the reference is the message's
// {0} parameter and --locale changes everything around it. The message ID has
// already narrowed this to one message about one reference, so the remaining
// risk is a reference that is a substring of another unresolved one in the same
// resource — both are being dropped in that case anyway.
func mentionsAnyRef(message string, refs map[string]struct{}) bool {
	for ref := range refs {
		if ref != "" && strings.Contains(message, ref) {
			return true
		}
	}
	return false
}

// buildRuleEngine loads rules from --rules-file (precedence) or the rules:
// config key and compiles them. Returns nil when no rules are configured.
func buildRuleEngine() (*rules.Engine, error) {
	ruleset, err := loadRules()
	if err != nil {
		return nil, err
	}
	if len(ruleset) == 0 {
		return nil, nil
	}
	return rules.NewEngine(ruleset, rules.NewNativeEvaluator())
}

// loadRules reads rules from --rules-file if given, otherwise from the rules:
// config key.
func loadRules() ([]rules.Rule, error) {
	if flagRulesFile != "" {
		return loadRulesFromFile(flagRulesFile)
	}
	if viper.IsSet("rules") {
		return parseRulesFromConfig(viper.Get("rules"))
	}
	return nil, nil
}

// loadRulesFromFile parses a YAML file holding a rules: list (or a bare list of
// rule maps).
func loadRulesFromFile(pathArg string) ([]rules.Rule, error) {
	data, err := os.ReadFile(pathArg) //nolint:gosec // caller-supplied path
	if err != nil {
		return nil, fmt.Errorf("reading rules file %s: %w", pathArg, err)
	}
	// Accept both a document with a `rules:` key and a bare list of rule maps.
	var doc struct {
		Rules []map[string]interface{} `yaml:"rules"`
	}
	errDoc := yaml.Unmarshal(data, &doc)
	if errDoc == nil && len(doc.Rules) > 0 {
		return buildRuleList(pathArg, doc.Rules)
	}
	var list []map[string]interface{}
	errList := yaml.Unmarshal(data, &list)
	if errList == nil && len(list) > 0 {
		return buildRuleList(pathArg, list)
	}
	if errDoc != nil && errList != nil {
		return nil, fmt.Errorf("parsing rules file %s: %w", pathArg, errList)
	}
	return nil, fmt.Errorf("rules file %s contains no rules (expected a 'rules:' list or a bare list of rules)", pathArg)
}

// buildRuleList parses a slice of rule maps into rules, tagging errors with the
// source path.
func buildRuleList(pathArg string, maps []map[string]interface{}) ([]rules.Rule, error) {
	out := make([]rules.Rule, 0, len(maps))
	for _, m := range maps {
		r, perr := rules.ParseMap(m)
		if perr != nil {
			return nil, fmt.Errorf("%s: %w", pathArg, perr)
		}
		out = append(out, r)
	}
	return out, nil
}

// parseRulesFromConfig parses the rules: list from fhirlint.yml (viper form).
func parseRulesFromConfig(raw interface{}) ([]rules.Rule, error) {
	items, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("rules config must be a list")
	}
	var out []rules.Rule
	for _, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("each rule must be a map, got %T", item)
		}
		r, err := rules.ParseMap(m)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// buildLintEngine parses the lint: config key into a lint engine. Returns nil
// when no lint rules are configured.
func buildLintEngine() (*lint.Engine, error) {
	if !viper.IsSet("lint") {
		return nil, nil
	}
	cfg, err := lint.ParseConfig(viper.Get("lint"))
	if err != nil {
		return nil, fmt.Errorf("lint config: %w", err)
	}
	return lint.NewEngine(cfg)
}

// isXMLContent reports whether content looks like an XML document (first
// non-whitespace byte is '<').
func isXMLContent(content []byte) bool {
	for _, b := range content {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '<':
			return true
		default:
			return false
		}
	}
	return false
}

// parseSuppressFromConfig parses the suppress list from fhirlint.yml.
// Each entry can be a string ("messageId:dom-6") or a map ({messageId: dom-6, severity: warning}).
func parseSuppressFromConfig(raw interface{}) ([]suppress.Rule, error) {
	items, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("suppress config must be a list")
	}
	var rules []suppress.Rule
	for _, item := range items {
		switch v := item.(type) {
		case string:
			r, err := suppress.ParseCLI(v)
			if err != nil {
				return nil, err
			}
			rules = append(rules, r)
		case map[string]interface{}:
			r, err := suppress.ParseMap(v)
			if err != nil {
				return nil, err
			}
			rules = append(rules, r)
		default:
			return nil, fmt.Errorf("suppress rule must be a string or map, got %T", item)
		}
	}
	return rules, nil
}

func checkMaxWarnings(results []*validator.Result, neverFailPaths map[string]struct{}) error {
	if flagMaxWarnings < 0 {
		return nil
	}
	count := 0
	for _, r := range results {
		if _, skip := neverFailPaths[r.Filename]; skip {
			continue
		}
		for _, issue := range r.Issues {
			if issue.Severity == "warning" {
				count++
			}
		}
	}
	if count > flagMaxWarnings {
		fmt.Fprintf(os.Stderr, "warning count %d exceeds --max-warnings %d\n", count, flagMaxWarnings)
		return errValidationFailed
	}
	return nil
}

func checkExitCode(results []*validator.Result, neverFailPaths map[string]struct{}) error {
	if flagFailOn == "never" {
		return nil
	}
	threshold := map[string]int{"fatal": 3, "error": 2, "warning": 1, "information": 0}
	min, ok := threshold[flagFailOn]
	if !ok {
		return fmt.Errorf("unknown --fail-on value %q — use: error, warning, information, never", flagFailOn)
	}
	for _, r := range results {
		if _, skip := neverFailPaths[r.Filename]; skip {
			continue
		}
		for _, issue := range r.Issues {
			if threshold[issue.Severity] >= min {
				return errValidationFailed
			}
		}
	}
	return nil
}

// printPackageBaseline reports how far a run disagrees with what the packages
// said about themselves.
//
// Silent when no baseline covered anything, which is every run over a user's
// own project. The interesting number is New: a package's own examples failing
// in the way the publisher recorded is not information, and a count of 327
// errors that is entirely expected is worse than no count at all.
//
// Missing is reported too, and is not good news despite sounding like it. The
// package is a fixed artefact, so nothing in it got fixed between the
// publisher's build and this run — errors the publisher found and this run did
// not mean this run checked less: a missing dependency, a different terminology
// server, no CQL.
func printPackageBaseline(w io.Writer, rep *igbaseline.Report, enforced bool) {
	if rep == nil || rep.Covered == 0 {
		return
	}

	_, _ = fmt.Fprintf(w, "Package baseline: %d resource(s) checked against %s\n",
		rep.Covered, strings.Join(rep.Packages, ", "))

	switch {
	case rep.New == 0 && rep.Missing == 0:
		_, _ = fmt.Fprintf(w, "  agrees with the published build (%d expected failure(s))\n", rep.Expected)
	default:
		_, _ = fmt.Fprintf(w, "  %d expected, %d not in the published build, %d the build found and this run did not\n",
			rep.Expected, rep.New, rep.Missing)
	}
	if enforced && rep.Expected > 0 {
		_, _ = fmt.Fprintf(w, "  --package-baseline: %d expected failure(s) do not affect the exit code\n", rep.Expected)
	}
}

// codeSystemSizeLimitOpt turns the flag's int sentinel into the optional value
// the validator options carry. The flag needs a sentinel because a command line
// cannot express nil; the option needs a pointer because 0 is a real setting.
func codeSystemSizeLimitOpt(v int) *int {
	if v == validator.UnsetCodeSystemSizeLimit {
		return nil
	}
	return &v
}

// applyOffline settles what an offline run is allowed to do, and states the
// guarantee it actually gets.
//
// Terminology is the part that cannot be handled silently. Left alone, the
// validator would go to tx.fhir.org, so an offline run skips terminology unless
// a recording is being replayed. And a replay means a loopback HTTP server,
// which -no-http-access would block along with everything else — the JAR's
// PROHIBITED policy has no loopback exemption. So the two modes come with
// different guarantees, and the weaker one says so rather than implying a block
// that is not in place.
func applyOffline(opts *validator.Options, w io.Writer) error {
	if announceOffline(w, opts.TerminologyServer != "") && !opts.NoTerminologyServer {
		opts.NoTerminologyServer = true
	}
	cacheRoot, err := coverage.DefaultCacheRoot()
	if err != nil {
		return fmt.Errorf("--offline: cannot locate the FHIR package cache: %w", err)
	}
	return requireCachedIGs(cacheRoot, opts.IGs, opts.Profiles)
}

// applyOfflineServer is applyOffline for the long-lived validator server, which
// `serve` runs and `lsp` starts on the user's behalf. Same policy, different
// struct: the server's terminology settings are fixed for its lifetime, so the
// decision is made once here rather than per request.
func applyOfflineServer(cfg *validator.ServerConfig, w io.Writer) error {
	if announceOffline(w, cfg.TerminologyServer != "") && !cfg.NoTerminologyServer {
		cfg.NoTerminologyServer = true
	}
	cfg.Offline = true
	cacheRoot, err := coverage.DefaultCacheRoot()
	if err != nil {
		return fmt.Errorf("--offline: cannot locate the FHIR package cache: %w", err)
	}
	return requireCachedIGs(cacheRoot, cfg.IGs, cfg.Profiles)
}

// announceOffline states which guarantee an offline run actually gets and
// reports whether terminology has to be switched off to get it.
//
// Terminology is the part that cannot be handled silently. Left alone, the
// validator would go to tx.fhir.org. And a replay means a loopback HTTP server,
// which -no-http-access would block along with everything else — the JAR's
// PROHIBITED policy has no loopback exemption. So the two modes come with
// different guarantees, and the weaker one says so rather than implying a block
// that is not in place.
func announceOffline(w io.Writer, replaying bool) (skipTerminology bool) {
	if replaying {
		_, _ = fmt.Fprintln(w, "--offline: terminology is replayed from a local server, so the validator's own "+
			"network block cannot be used. fhirlint downloads nothing; the JAR could still follow a URL "+
			"if content asks it to. For a hard block, drop --tx-offline or isolate the network.")
		return false
	}
	_, _ = fmt.Fprintln(w, "--offline: terminology checks are skipped (no reachable server). "+
		"Record one with 'fhirlint tx warm' and replay it with --tx-offline to keep them.")
	return true
}

// requireCachedIGs fails an offline run whose IG packages are not in the local
// FHIR package cache. The JAR would otherwise reach for the registry and fail
// with its own message about a package it could not resolve, which reads like
// the package is wrong rather than like the cache is empty.
// The cache root is a parameter rather than resolved here: os.UserHomeDir reads
// a different variable per platform, so a test that fakes it through the
// environment passes on Linux and fails on Windows.
func requireCachedIGs(cacheRoot string, igs, profiles []string) error {
	for _, ref := range append(append([]string{}, igs...), profiles...) {
		name, version := iglock.ParseIGID(ref)
		if name == "" || version == "" {
			// Not a package reference: a canonical profile URL, or a local
			// file. Nothing to fetch, nothing to check.
			continue
		}
		dir := coverage.PackageDir(cacheRoot, name, version)
		if _, statErr := os.Stat(dir); statErr != nil {
			return &coverage.ErrPackageNotCached{ID: name + "#" + version, Dir: dir}
		}
	}
	return nil
}

// requireParsable rejects a flag that rewrites the input against a format
// fhirlint cannot read. The validator accepts FHIR Mapping Language; fhirlint
// only passes the path along, so there is nothing here to extract from or
// strip out of, and letting it reach the JSON parser would report the format
// as malformed JSON (#341).
func requireParsable(path, flag string) error {
	if input.IsParsable(path) {
		return nil
	}
	ft, _ := input.LookupFileType(path)
	return fmt.Errorf("%s cannot be used with %s input (%s): fhirlint passes it to the validator unchanged",
		flag, ft.Parser, ft.Ext)
}

// applyTerminologyAuth attaches terminology-server credentials to a run, by
// generating the fhir-settings.json the validator reads them from.
//
// Only an explicitly named server gets credentials. When no --terminology-server
// is given the validator talks to the public tx.fhir.org, and sending a token
// there because it happened to be in the environment would be a way to leak it.
//
// Replaying a recording skips this: there is no server to authenticate to, the
// recording was made with whatever credentials the recording run had, and the
// settings file is already spoken for.
func applyTerminologyAuth(opts *validator.Options, validatorArgs []string, w io.Writer) (func(), error) {
	noop := func() {}

	if opts.TerminologyServer == "" || opts.NoTerminologyServer || opts.FHIRSettings != "" {
		return noop, nil
	}
	creds, err := txauth.FromEnv()
	if err != nil {
		return noop, err
	}
	if creds.Empty() {
		return noop, nil
	}
	if strings.HasPrefix(opts.TerminologyServer, "http://") {
		return noop, fmt.Errorf(
			"refusing to send terminology credentials to %s over plain HTTP — use https, or unset %s/%s/%s",
			opts.TerminologyServer, txauth.TokenEnvVar, txauth.APIKeyEnvVar, txauth.BasicEnvVar)
	}
	if err := ensureNoUserFHIRSettings(validatorArgs); err != nil {
		return noop, err
	}

	path, cleanup, err := jarsettings.Write([]jarsettings.Server{{
		URL:                opts.TerminologyServer,
		AuthenticationType: string(creds.Mode),
		Token:              creds.Token,
		APIKey:             creds.APIKey,
		Username:           creds.Username,
		Password:           creds.Password,
	}})
	if err != nil {
		return noop, err
	}
	opts.FHIRSettings = path
	// Said out loud: a run that authenticates should never look like one that
	// did not, and the variable name is the thing to check when a server
	// rejects the credential.
	_, _ = fmt.Fprintf(w, "Authenticating to %s (%s)\n", opts.TerminologyServer, creds.Describe())
	return cleanup, nil
}

// applyInsecureTxExemption lets a run reach a plain-HTTP terminology server.
//
// Validator 6.10.0 refuses plain HTTP and private networks, so pointing
// --terminology-server at a local Blaze, HAPI or Ontoserver fails before any
// resource is read. --allow-insecure-tx used to only silence fhirlint's own
// warning about the same URL, which read like the way out and was not (#386).
// It now carries the exemption too: "I know this is HTTP and I want it anyway"
// is one intent, not two.
//
// Scoped to the named server. Nothing else in the run loses the protection.
func applyInsecureTxExemption(opts *validator.Options, validatorArgs []string, w io.Writer) (func(), error) {
	noop := func() {}

	if !opts.AllowInsecureTx || opts.NoTerminologyServer {
		return noop, nil
	}
	if !strings.HasPrefix(opts.TerminologyServer, "http://") {
		return noop, nil
	}
	// Replay and credentials each write their own settings file, and the
	// validator reads exactly one. Replay already exempts its own loopback
	// server; the credentials path refuses plain HTTP outright, so it never
	// reaches here with an http:// URL.
	if opts.FHIRSettings != "" {
		return noop, nil
	}
	if err := ensureNoUserFHIRSettings(validatorArgs); err != nil {
		return noop, err
	}

	entry, err := jarsettings.InsecureServer(opts.TerminologyServer)
	if err != nil {
		return noop, err
	}
	path, cleanup, err := jarsettings.Write([]jarsettings.Server{entry})
	if err != nil {
		return noop, err
	}
	opts.FHIRSettings = path
	// Said out loud: a run that weakens a security control, however narrowly,
	// should never look like one that did not.
	_, _ = fmt.Fprintf(w,
		"Exempting %s from the validator's SSRF protection (--allow-insecure-tx).\n",
		opts.TerminologyServer)
	return cleanup, nil
}

// withoutDuration is r as the result cache stores it: a replayed result says it
// took no validation time rather than repeating the time of an earlier run.
func withoutDuration(r validator.Result) validator.Result {
	r.DurationMs = 0
	return r
}

// restoreReplayURLs names, in every finding, the terminology server a replay
// stands for instead of the local replay server and its port (#663).
func restoreReplayURLs(results []*validator.Result, base string, m *txreplay.Manifest) {
	for _, r := range results {
		if r == nil {
			continue
		}
		for i := range r.Issues {
			r.Issues[i].Message = txreplay.RestoreURLs(r.Issues[i].Message, base, m)
		}
	}
}
