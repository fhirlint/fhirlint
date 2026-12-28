// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

//go:build registry

// This file checks the built-in alias table against the live FHIR package
// registry. It is behind a build tag because the rest of the suite is offline
// by design — `go test ./...` must not depend on a community-run registry
// being up. Run it by hand when touching a pin:
//
//	go test -tags registry -v ./internal/profiles/
//
// CI runs it weekly (.github/workflows/alias-monitor.yml), which is what turns
// a rotting pin into an issue instead of into a user's bug report (#336).
package profiles_test

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"fmt"
	"github.com/fhirlint/fhirlint/internal/igaudit"
	"github.com/fhirlint/fhirlint/internal/profiles"
	"github.com/fhirlint/fhirlint/internal/registry"
	"net/http"
	"strconv"
)

// auditTimeout bounds the whole sweep. igaudit gives each request five seconds
// and runs four at a time, so this is generous for a table of this size.
const auditTimeout = 60 * time.Second

// aliasIndex returns every distinct package reference in the alias table, and a
// reverse index from reference to the aliases naming it. Findings are reported
// per alias: "kbv.basis#1.5.0 is outdated" is only actionable once you know
// which alias to edit, and two aliases can share one package.
func aliasIndex() (ids []string, byID map[string][]string) {
	byID = map[string][]string{}
	for alias, pkgs := range profiles.Aliases {
		for _, pkg := range pkgs {
			byID[pkg] = append(byID[pkg], alias)
		}
	}
	for id, aliases := range byID {
		sort.Strings(aliases)
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, byID
}

// auditAliases runs the registry audit once for a test. A registry that cannot
// be reached at all skips rather than fails: an outage is not evidence about
// any pin, and a monitor that cries wolf during downtime gets muted.
func auditAliases(t *testing.T) ([]igaudit.PackageReport, map[string][]string) {
	t.Helper()

	ids, byID := aliasIndex()
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()

	report := igaudit.Audit(ctx, igaudit.NewClient(), ids)
	if report.Errors() == len(report.Packages) {
		t.Skipf("registry unreachable: none of the %d alias packages could be checked", len(ids))
	}
	for _, p := range report.Packages {
		if p.Error != "" {
			t.Logf("could not check %s (%s): %s", p.ID, named(byID, p.ID), p.Error)
		}
	}
	return report.Packages, byID
}

func named(byID map[string][]string, id string) string {
	return strings.Join(byID[id], ", ")
}

// TestAliasesResolve is the one that matters: a pin the registry does not serve
// cannot work for anyone with a cold package cache, whatever else is true of
// it. Deprecation counts here too — it is upstream saying the package is not
// the thing to point new users at.
func TestAliasesResolve(t *testing.T) {
	packages, byID := auditAliases(t)

	for _, p := range packages {
		switch {
		case p.NotFound:
			t.Errorf("alias %s → %s: the registry has no such package", named(byID, p.ID), p.ID)
		case p.VersionMissing:
			t.Errorf("alias %s → %s: the package exists, but the registry has no such version", named(byID, p.ID), p.ID)
		case p.Deprecated:
			note := p.DeprecationNote
			if note == "" {
				note = "no reason given"
			}
			t.Errorf("alias %s → %s: deprecated upstream (%s)", named(byID, p.ID), p.ID, note)
		}
	}
}

// TestAliasesUpToDate is the softer signal, kept separate so the monitor can
// tell "nobody can use this alias" apart from "there is a newer release". A
// stale pin is a decision to revisit, not a breakage: IG pins are deliberate.
func TestAliasesUpToDate(t *testing.T) {
	packages, byID := auditAliases(t)

	for _, p := range packages {
		switch {
		case p.Outdated && heldMIIReleases[p.Name+"#"+p.Latest] != nil:
			t.Logf("alias %s → %s: registry latest %s is held back, it depends on %s, which no public registry serves (TestMIIHoldsStillApply)",
				named(byID, p.ID), p.ID, p.Latest, strings.Join(heldMIIReleases[p.Name+"#"+p.Latest], " and "))
		case p.Outdated && strings.HasPrefix(p.Name, miiModulePrefix) && nextMIITrain(p):
			// The MII aliases move train by train, the set and the module
			// aliases together, not module by module (TestMIISetTrain, #789).
			t.Logf("alias %s → %s: registry latest %s is on a newer train; the MII aliases wait for the whole train (TestMIISetTrain)",
				named(byID, p.ID), p.ID, p.Latest)
		case p.Outdated:
			t.Errorf("alias %s → %s: registry latest is %s", named(byID, p.ID), p.ID, p.Latest)
		case p.Differs:
			// FHIR IG versions are not reliably semver, so igaudit reports the
			// ones it could not order rather than guessing which is newer.
			t.Errorf("alias %s → %s: registry latest is %s, and the two could not be ordered — check by hand",
				named(byID, p.ID), p.ID, p.Latest)
		case p.Ahead && p.PinRegistry != "":
			// The tag is the first registry's, and that registry does not list
			// the pin at all — kerndatensatz.pros on packages2.fhir.org (#451,
			// #453). Not a pre-release; a lagging mirror.
			t.Logf("alias %s → %s is ahead of %s's latest (%s) because only %s lists it",
				named(byID, p.ID), p.ID, registry.Host(p.Registry), p.Latest, registry.Host(p.PinRegistry))
		case p.Ahead:
			t.Logf("alias %s → %s is ahead of the registry's latest (%s), which is normal for a pre-release pin",
				named(byID, p.ID), p.ID, p.Latest)
		case p.LatestIsPreRelease:
			// Logged, never failed, for the same reason as Ahead: the pin is on
			// a final and upstream is mid-ballot, so there is no release to move
			// to. Failing here would leave the monitor red for the length of a
			// ballot round — the whole MII set, as of 2026-09 (#434).
			t.Logf("alias %s → %s: the registry's latest (%s) is a pre-release, so the pin stays on the last final",
				named(byID, p.ID), p.ID, p.Latest)
		}

		// Logged, never failed. Upstream publishing a release without tagging it
		// is upstream's business, and the pin follows the tag on purpose — a
		// t.Errorf here would leave the weekly monitor permanently red for
		// something nobody should act on. It is worth reading, though: it is the
		// only signal that a pin matching latest is not the same as a pin on the
		// newest release (#406).
		if len(p.UntaggedNewer) > 0 {
			t.Logf("alias %s → %s: the registry also serves %s, which upstream has not tagged latest",
				named(byID, p.ID), p.ID, strings.Join(p.UntaggedNewer, ", "))
		}
	}
}

// miiModulePrefix is how every MII Kerndatensatz module is named on the registry.
const miiModulePrefix = "de.medizininformatikinitiative.kerndatensatz."

// TestMIISetCoversTheCatalogedModules catches the `mii` alias drifting behind
// the Kerndatensatz, as far as anything can.
//
// The alias sat at six modules while fifteen were published, and nobody noticed
// until another project's IG list happened to be read (#387).
//
// **This guard is partial, and knowing why matters more than the test itself.**
// packages.fhir.org's /catalog lists only 7 of the 15 modules that actually
// resolve: the six that predate #387, plus meta. The other nine serve a
// packument and a tarball but are absent from the catalog. So a genuinely new
// module will be caught only if the catalog learns about it, which today it
// does not do reliably.
//
// The MII's GitHub org is not a usable substitute: its repository names do not
// map onto package names (kerndatensatzmodul-intensivmedizin is icu,
// -GenetischeTests is molgen, -labor is laborbefund), and two of its repos
// publish no package at all.
//
// What this test still gives is a one-directional guarantee: anything the
// catalog does name must be aliased. It cannot go quiet about a module it
// cannot see, so it produces no false confidence, only incomplete cover.
// Adding a new module stays a manual step.
//
// meta is excluded on purpose: it is a shared dependency the modules pull in
// themselves, not a module anyone validates against. So are the modules
// kerndatensatz.base replaced: a registry serves a superseded package forever,
// so "everything catalogued must be aliased" would demand we pin them again.
// This test failed exactly that way when #398 removed them, which is the
// clearest evidence that the exclusion has to be explicit rather than inferred.
func TestMIISetCoversTheCatalogedModules(t *testing.T) {
	published, err := publishedMIIModules()
	if err != nil {
		t.Skipf("cannot list the registry's MII modules: %v", err)
	}
	if len(published) == 0 {
		t.Skip("registry catalog returned no MII modules, which looks like an outage")
	}
	t.Logf("catalog lists %d MII module(s); the alias carries %d",
		len(published), len(profiles.Resolve("mii")))

	aliased := map[string]bool{}
	for _, pkg := range profiles.Resolve("mii") {
		name, _, _ := strings.Cut(pkg, "#")
		aliased[name] = true
	}

	var missing []string
	for _, name := range published {
		if name == miiModulePrefix+"meta" || supersededMIIModules[name] {
			continue
		}
		if !aliased[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("the registry catalog names %d MII module(s) the `mii` alias does not load:\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
}

// publishedMIIModules asks the registry which Kerndatensatz modules exist.
func publishedMIIModules() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://packages.fhir.org/catalog?name="+miiModulePrefix, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry catalog returned HTTP %d", resp.StatusCode)
	}

	var entries []struct {
		Name string `json:"Name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name, miiModulePrefix) {
			out = append(out, e.Name)
		}
	}
	return out, nil
}

// miiTrain is the release train of an MII version: the year it starts with,
// 2026 for 2026.0.3. The MII releases the Kerndatensatz yearly, and within a
// train the modules depend on each other's 2026.0.x; across trains they don't
// (#789).
func miiTrain(version string) (int, bool) {
	year, _, ok := strings.Cut(version, ".")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(year)
	if err != nil || n < 2000 {
		return 0, false
	}
	return n, true
}

// nextMIITrain reports whether the registry's latest final is on a newer train
// than the pin, rather than a newer release of the same train.
func nextMIITrain(p igaudit.PackageReport) bool {
	pin, ok1 := miiTrain(p.Version)
	latest, ok2 := miiTrain(p.Latest)
	return ok1 && ok2 && latest > pin
}

// TestMIISetTrain keeps the MII aliases on one release train (#789).
//
// The modules do not move to a new train together. In December 2026 seven of
// them had a 2027 final while the rest were still on 2026, pinning
// kerndatensatz.base and .meta 2026.0.x and de.basisprofil.r4 1.5.x; the 2027
// finals need base and meta 2027 and basisprofil 1.6.0. Moving the module
// aliases one by one would make `--profile mii-base --profile mii-medikation`
// load both trains: two versions of meta and basisprofil, with the same
// canonical URLs. That is measurable: medikation 2027 together with
// onkologie 2026 reported two warnings on medikation's own examples that
// medikation 2027 alone does not ("Resolved system http://fhir.de/CodeSystem/ask,
// but the definition doesn't include any codes").
//
// So the set and the module aliases stay on the train of the set's
// kerndatensatz.base pin until every module has a final on a newer one that
// loads, and move together then. TestAliases_ModuleAliasesMatchAggregate keeps
// them equal. This fails when that day comes, and logs the modules still
// waiting until then. A module that never gets a final on the new train keeps
// the aliases where they are; that is a decision to take by hand, by dropping
// it from the set or staying behind.
//
// The limit: with dist-tags.latest on the new train, a later patch on the old
// one (a 2026.0.4 after 2027.0.0) is not seen here.
func TestMIISetTrain(t *testing.T) {
	set := profiles.Resolve("mii")
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	report := igaudit.Audit(ctx, igaudit.NewClient(), set)
	if report.Errors() == len(report.Packages) {
		t.Skipf("registry unreachable: none of the %d mii packages could be checked", len(set))
	}

	setTrain := 0
	for _, p := range report.Packages {
		if p.Name == miiModulePrefix+"base" {
			setTrain, _ = miiTrain(p.Version)
		}
	}
	if setTrain == 0 {
		t.Fatal("the mii set pins no kerndatensatz.base with a train version")
	}

	// The newest train each module has a tagged final on. A pre-release tag
	// says nothing about finals, so the pin's own train stands for it, and so
	// does a held release, which nobody can load.
	next := 0
	var moved, waiting, off []string
	for _, p := range report.Packages {
		if p.Error != "" {
			t.Errorf("could not check %s: %s", p.ID, p.Error)
			continue
		}
		pin, ok := miiTrain(p.Version)
		if !ok {
			t.Errorf("%s: %q is not a train version", p.ID, p.Version)
			continue
		}
		if pin != setTrain {
			off = append(off, p.ID)
		}
		have := pin
		held := heldMIIReleases[p.Name+"#"+p.Latest] != nil
		if latest, ok := miiTrain(p.Latest); ok && !p.LatestIsPreRelease && !held && latest > have {
			have = latest
		}
		if next == 0 || have < next {
			next = have
		}
		switch {
		case have > setTrain:
			moved = append(moved, fmt.Sprintf("%s (%s)", strings.TrimPrefix(p.Name, miiModulePrefix), p.Latest))
		case held:
			waiting = append(waiting, strings.TrimPrefix(p.Name, miiModulePrefix)+" (held)")
		default:
			waiting = append(waiting, strings.TrimPrefix(p.Name, miiModulePrefix))
		}
	}
	for _, id := range off {
		if why := offTrainMIIPins[id]; why != "" {
			t.Logf("%s is pinned off the set's %d train on purpose: %s", id, setTrain, why)
		} else {
			t.Errorf("%s is pinned off the set's %d train: move it onto the train, or record why in offTrainMIIPins (#794)", id, setTrain)
		}
	}
	if next > setTrain {
		t.Errorf("every module in the mii set has a final on the %d train or later; move the set from %d", next, setTrain)
		return
	}
	if len(moved) > 0 {
		t.Logf("the mii set stays on %d: %d module(s) have a newer train (%s), %d have not (%s)",
			setTrain, len(moved), strings.Join(moved, ", "), len(waiting), strings.Join(waiting, ", "))
	}
}

// offTrainMIIPins are set members deliberately pinned to another train than
// the set's, with the reason. Keyed by the exact pin, so bumping it drops the
// exception (#794).
var offTrainMIIPins = map[string]string{
	miiModulePrefix + "mikrobiologie#2025.0.2": "its last final before 2027; there is no 2026 final. " +
		"It brings laborbefund 2025.0.2, meta 2025.0.0 and IPS 1.1.0 into the set next to laborbefund 2026.0.3, " +
		"which changed none of the findings on laborbefund's and mikrobiologie's own examples (validator 7.0.11, December 2026)",
}

// ztsOnly are packages the MII 2027 train depends on that only the BfArM
// Zentraler Terminologieserver distributes, behind accepted download
// conditions and without the right to redistribute. kerndatensatz.base
// 2027.0.0 lists both ("Only on the BfArM ZTS; installed in CI by
// .github/actions/zts-packages", its sushi-config.yaml). The validator looks
// for them on packages2.fhir.org and packages.fhir.org, finds neither, and
// stops: "Unable to resolve package id kbv.all.terminology.allergyintolerance#1.0.0"
// (#789).
var ztsOnly = []string{
	"kbv.all.terminology.allergyintolerance#1.0.0",
	"bfarm.terminologien.icdo3#2019.0.0",
}

// heldMIIReleases are the latest finals an alias deliberately does not move
// to, with what blocks them. An alias that cannot load on a cold package cache
// is worse than one a train behind, and a held release cannot count toward
// moving the train (TestMIISetTrain).
//
// The hold names one release, so it expires by itself: a newer final, say a
// base 2027.0.1 that drops the ZTS dependencies, is reported as outdated
// again. TestMIIHoldsStillApply fails once a public registry serves the
// blocking packages.
var heldMIIReleases = map[string][]string{
	miiModulePrefix + "base#2027.0.0": ztsOnly,
	// The other four depend on base 2027.0.0.
	miiModulePrefix + "laborbefund#2027.0.1":   ztsOnly,
	miiModulePrefix + "mikrobiologie#2027.0.0": ztsOnly,
	miiModulePrefix + "bildgebung#2027.0.0":    ztsOnly,
	miiModulePrefix + "dokument#2027.0.1":      ztsOnly,
}

// TestMIIHoldsStillApply fails when a package that holds an alias back is
// served after all, so the hold is lifted rather than forgotten.
func TestMIIHoldsStillApply(t *testing.T) {
	blockers := map[string]bool{}
	for _, pkgs := range heldMIIReleases {
		for _, pkg := range pkgs {
			blockers[pkg] = true
		}
	}
	ids := slices.Sorted(maps.Keys(blockers))
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	report := igaudit.Audit(ctx, igaudit.NewClient(), ids)
	for _, p := range report.Packages {
		switch {
		case p.NotFound:
			t.Logf("%s: still on no public registry, the holds stand", p.ID)
		case p.Error != "":
			t.Logf("could not check %s: %s", p.ID, p.Error)
		default:
			t.Errorf("%s is now on a public registry: lift the holds in heldMIIReleases that name it, and validate the held releases before bumping", p.ID)
		}
	}
}

// supersededMIIModules are packages upstream replaced. They stay in the
// registry and in its catalog, so the coverage test has to be told.
//
// Adding to this list is a deliberate step, the same as adding a module. That
// is the point: nothing here can be derived, and pretending otherwise is what
// let the `mii` alias carry four superseded pins into v1.12.0 (#398).
var supersededMIIModules = map[string]bool{
	// Replaced by kerndatensatz.base 2026.0.1, "Basismodule Person, Diagnose,
	// Prozedur, Fall v2026+". Its ten profiles are exactly these four modules'.
	miiModulePrefix + "person":   true,
	miiModulePrefix + "fall":     true,
	miiModulePrefix + "diagnose": true,
	miiModulePrefix + "prozedur": true,
}

// TestNoAliasIsSupersededByAShorterPackage looks for the shape that hid the
// ISiK problem: a package family consolidated under a shorter name.
//
// de.gematik.isik-basismodul sat at 4.0.3 while de.gematik.isik was at 6.0.0,
// and every existing check passed because each package was at its own latest
// (#398). Probing the prefix catches that without needing a catalog, which is
// incomplete, or publication dates, which no registry endpoint carries.
//
// It reports rather than decides. A shorter name is not proof of supersession —
// hl7.fhir.us.core and hl7.fhir.uv.ips have shorter relatives that are
// unrelated — so this fails loudly enough to be looked at and no further.
func TestNoAliasIsSupersededByAShorterPackage(t *testing.T) {
	ids, byID := aliasIndex()
	seen := map[string]bool{}

	for _, id := range ids {
		name, version, ok := strings.Cut(id, "#")
		if !ok {
			continue
		}
		// Only the "-module" form, which is how both consolidations were named.
		idx := strings.LastIndex(name, "-")
		if idx < 0 {
			continue
		}
		parent := name[:idx]
		if seen[parent] {
			continue
		}
		seen[parent] = true

		latest, err := latestVersionOf(parent)
		if err != nil || latest == "" {
			continue // no such package, which is the normal case
		}
		if cmp, comparable := igaudit.CompareVersions(latest, version); comparable && cmp > 0 {
			t.Errorf("%s (%s) may be superseded: %s exists at %s\n"+
				"  check whether the family was consolidated before assuming the pin is current",
				name, named(byID, id), parent, latest)
		}
	}
}

// latestVersionOf returns a package's dist-tags.latest, or "" when the registry
// does not serve it.
func latestVersionOf(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://packages.fhir.org/"+name, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", nil
	}
	var doc struct {
		DistTags struct {
			Latest string `json:"latest"`
		} `json:"dist-tags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", nil
	}
	return doc.DistTags.Latest, nil
}
