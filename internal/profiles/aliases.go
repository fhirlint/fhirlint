// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

package profiles

import (
	"fmt"
	"sort"
	"strings"
)

// Aliases maps short names to the FHIR package references they stand for.
//
// Most aliases are one package. Some cannot be: the MII Kerndatensatz has no
// umbrella package on the registry — it ships module by module — so `mii` only
// means anything as a set. That is why an alias expands to a list rather than
// to a single reference (#334).
//
// Versions are pinned to a sensible default (the registry's current release at
// the time of writing). Aliases are a convenience shortcut — pass the full
// name#version reference directly to target a different version.
//
// The pin follows dist-tags.latest, not the highest number the registry serves:
// publishing a tarball and blessing it are separate acts, and an alias should
// follow the blessing (#406, and the uk-core comment below).
//
// When dist-tags.latest is itself a pre-release, it is not a version to follow
// either. A ballot is a draft for comment and an alias is a default, so the pin
// stays on the last final the tag named, until upstream tags a final again
// (#435). `fhirlint audit` reports that state rather than calling such a pin
// outdated (#434).
var Aliases = map[string][]string{
	// German profiles
	"kbv-basis":   {"kbv.basis#1.10.0"},
	"kbv-patient": {"kbv.basis#1.10.0"},

	// DiGA profiles are published by the KBV as the MIO DiGA Toolkit, not by the
	// BfArM: there is no de.bfarm.diga package on any registry, and this alias
	// pointed at one until #335. kbv.mio.diga depends on kbv.basis 1.3.0, so a
	// run combining `diga` with `kbv-basis` loads two versions of kbv.basis.
	"diga": {"kbv.mio.diga#1.1.0"},

	// MII Kerndatensatz, module by module. The MII publishes no umbrella
	// package, so `mii` only means anything as a set (#334).
	//
	// person, fall, diagnose and prozedur are gone: they stop at 2025.0.1 and
	// their profiles moved wholesale into kerndatensatz.base for the 2026 train
	// ("Basismodule Person, Diagnose, Prozedur, Fall v2026+"). The ten profiles
	// in base are exactly the four modules' ten. The 2026 modules already
	// depend on base rather than on them, so the pins sit on one train — the
	// split documented here before #398 was a supersession mistaken for a
	// release-train difference.
	//
	// The packages they pull in do not, entirely (#794). mikrobiologie has no
	// 2026 final, and 2025.0.2 depends on laborbefund 2025.0.2, which brings
	// meta 2025.0.0 and IPS 1.1.0. mtb 2026.0.1 depends on patho 2026.0.0,
	// which depends on diagnose 2025.0.1 and so meta 2025.0.3. Both are
	// upstream's own dependencies. With and without mikrobiologie the findings
	// on laborbefund's and mikrobiologie's examples were identical, so it stays
	// in the set; offTrainMIIPins in the registry test records it.
	//
	// Versions follow dist-tags.latest, with the pre-release clause on Aliases
	// doing the work here: since September 2026 the twelve modules above tag a
	// 2027.0.0-ballot* version, so every pin below is the last final the tag
	// named rather than what the registry currently calls latest (#435).
	//
	// icu is the module to watch. The registry also serves the finals 2026.0.3
	// and 2027.0.0, neither tagged, under a 2027.0.0-ballot.3 tag — the two
	// halves of the rule biting at once. `fhirlint audit` lists them as
	// untagged-newer. Revisit when the MII tags a 2027 final; the ballot itself
	// is not the event.
	//
	// The 2027 train started arriving in December 2026, and not as a whole:
	// base, bildgebung, dokument, laborbefund, medikation, mikrobiologie and
	// studie tag a 2027 final, the other nine are still on 2026. None of the
	// pins below moves until all of them can, and the set and the module
	// aliases move together (TestMIISetTrain, #789). A 2027 module next to a
	// 2026 one loads two versions of meta and de.basisprofil.r4, and the
	// findings change.
	//
	// Five of the seven cannot load at all yet. kerndatensatz.base 2027.0.0
	// depends on kbv.all.terminology.allergyintolerance#1.0.0 and
	// bfarm.terminologien.icdo3#2019.0.0, which only the BfArM terminology
	// server (ZTS) distributes, behind download conditions; the validator stops
	// with "Unable to resolve package id". laborbefund, mikrobiologie,
	// bildgebung and dokument 2027 depend on base 2027. heldMIIReleases in the
	// registry test records this and fails once the packages are public.
	//
	// dokument, mtb, pros and seltene joined in #453. None of them is in the
	// registry catalog, which is why TestMIISetCoversTheCatalogedModules never
	// asked for them; they turned up in the IG set the MII's own validator
	// image loads (mii-fhir-validator 0.0.1-alpha.8). dokument, mtb and seltene
	// follow the same pre-release rule as the rest.
	//
	// pros is the exception, and the one place where the two registries
	// disagree about a tag: packages.fhir.org tags 2026.7.0, packages2.fhir.org
	// tags 2026.3.0 and does not list 2026.4.1 onwards at all. 2026.7.0 is the
	// MII's own latest, and the validator loads it through its fallback, so the
	// pin follows it; `fhirlint audit` reports it as ahead of packages2's tag
	// and names the registry it lives on (#451). pros also releases roughly
	// monthly, so expect it to fall behind faster than the yearly modules.
	"mii": {
		"de.medizininformatikinitiative.kerndatensatz.base#2026.0.1",
		"de.medizininformatikinitiative.kerndatensatz.laborbefund#2026.0.3",
		"de.medizininformatikinitiative.kerndatensatz.medikation#2026.0.1",
		"de.medizininformatikinitiative.kerndatensatz.icu#2026.0.2",
		"de.medizininformatikinitiative.kerndatensatz.onkologie#2026.0.3",
		"de.medizininformatikinitiative.kerndatensatz.biobank#2026.0.1",
		"de.medizininformatikinitiative.kerndatensatz.consent#2026.0.0",
		"de.medizininformatikinitiative.kerndatensatz.molgen#2026.0.4",
		"de.medizininformatikinitiative.kerndatensatz.patho#2026.0.2",
		"de.medizininformatikinitiative.kerndatensatz.studie#2026.0.2",
		"de.medizininformatikinitiative.kerndatensatz.mikrobiologie#2025.0.2",
		"de.medizininformatikinitiative.kerndatensatz.bildgebung#2026.0.0",
		"de.medizininformatikinitiative.kerndatensatz.dokument#2026.0.1",
		"de.medizininformatikinitiative.kerndatensatz.mtb#2026.0.1",
		"de.medizininformatikinitiative.kerndatensatz.pros#2026.7.0",
		"de.medizininformatikinitiative.kerndatensatz.seltene#2026.0.1",
	},
	// base carries Patient, Encounter, Condition, Procedure and Vitalstatus —
	// what mii-person, mii-fall, mii-diagnose and mii-prozedur used to name.
	"mii-base":          {"de.medizininformatikinitiative.kerndatensatz.base#2026.0.1"},
	"mii-laborbefund":   {"de.medizininformatikinitiative.kerndatensatz.laborbefund#2026.0.3"},
	"mii-medikation":    {"de.medizininformatikinitiative.kerndatensatz.medikation#2026.0.1"},
	"mii-icu":           {"de.medizininformatikinitiative.kerndatensatz.icu#2026.0.2"},
	"mii-onkologie":     {"de.medizininformatikinitiative.kerndatensatz.onkologie#2026.0.3"},
	"mii-biobank":       {"de.medizininformatikinitiative.kerndatensatz.biobank#2026.0.1"},
	"mii-consent":       {"de.medizininformatikinitiative.kerndatensatz.consent#2026.0.0"},
	"mii-molgen":        {"de.medizininformatikinitiative.kerndatensatz.molgen#2026.0.4"},
	"mii-patho":         {"de.medizininformatikinitiative.kerndatensatz.patho#2026.0.2"},
	"mii-studie":        {"de.medizininformatikinitiative.kerndatensatz.studie#2026.0.2"},
	"mii-mikrobiologie": {"de.medizininformatikinitiative.kerndatensatz.mikrobiologie#2025.0.2"},
	"mii-bildgebung":    {"de.medizininformatikinitiative.kerndatensatz.bildgebung#2026.0.0"},
	"mii-dokument":      {"de.medizininformatikinitiative.kerndatensatz.dokument#2026.0.1"},
	"mii-mtb":           {"de.medizininformatikinitiative.kerndatensatz.mtb#2026.0.1"},     // Molekulares Tumorboard
	"mii-pros":          {"de.medizininformatikinitiative.kerndatensatz.pros#2026.7.0"},    // Patient Reported Outcomes
	"mii-seltene":       {"de.medizininformatikinitiative.kerndatensatz.seltene#2026.0.1"}, // Seltene Erkrankungen

	// gematik ISiK — the interoperability profiles German hospitals implement.
	//
	// One package, not five. The per-module de.gematik.isik-* packages are
	// frozen at 4.0.x, which is ISiK Stufe 4; the spec tags in
	// gematik/spec-ISiK-Basismodul make the mapping explicit (v.5.0.0 is
	// "ISiK Stufe 5", v.6.0.0 is "ISiK Stufe 6"). From Stufe 5 on, everything
	// ships as de.gematik.isik, which at 6.0.0 carries 178 profiles across 39
	// resource types — the five modules held 131 between them — and adds the
	// ICU and laboratory content that never had its own published package.
	//
	// There are therefore no isik-<module> aliases any more: there is nothing
	// left to narrow a load to, and an alias that pretended otherwise would
	// resolve to the whole package anyway (#398).
	"isik": {"de.gematik.isik#6.0.0"},

	// International profiles
	"us-core": {"hl7.fhir.us.core#9.0.0"}, // US Core (HL7 US Realm)
	"ips":     {"hl7.fhir.uv.ips#2.0.1"},  // International Patient Summary
	"ipa":     {"hl7.fhir.uv.ipa#1.1.0"},  // International Patient Access
	// UK Core: the registry serves a 2.1.0, but dist-tags.latest is still 2.0.2 on
	// both packages.fhir.org and packages.simplifier.net, so 2.1.0 is not (yet)
	// the published current release. Pin the tag, not the highest number.
	"uk-core": {"fhir.r4.ukcore.stu2#2.0.2"}, // UK Core (NHS England, STU2)
}

// Resolve returns the package references an alias stands for. Anything that is
// not a known alias passes through unchanged as a single element, so a full
// name#version reference or a canonical URL works wherever an alias does.
//
// The returned slice is a copy: callers append to their own result lists, and
// handing out the table's backing array would let one of them corrupt it.
func Resolve(alias string) []string {
	resolved, ok := Aliases[alias]
	if !ok {
		return []string{alias}
	}
	out := make([]string, len(resolved))
	copy(out, resolved)
	return out
}

// ResolveAll resolves every value in a list, flattening aliases that stand for
// several packages. This is what every caller that accepts repeated --profile
// or --ig values wants.
func ResolveAll(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, Resolve(v)...)
	}
	return out
}

// Expands reports whether an alias stands for more than one package. Callers
// that can only handle a single package use it to reject the alias with a
// message naming what it expands to, rather than silently taking the first.
func Expands(alias string) bool {
	return len(Aliases[alias]) > 1
}

func List() {
	fmt.Println("Built-in profile aliases:")
	fmt.Println()
	aliases := make([]string, 0, len(Aliases))
	for alias := range Aliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	const indent = "  "
	// Derived, not fixed: a hardcoded width silently breaks the arrow column as
	// soon as an alias outgrows it, which isik-dokumentenaustausch did (#368).
	width := 0
	for _, alias := range aliases {
		width = max(width, len(alias))
	}

	for _, alias := range aliases {
		pkgs := Aliases[alias]
		fmt.Printf("%s%-*s → %s\n", indent, width, alias, pkgs[0])
		// A multi-package alias lists the rest under the first, aligned with it,
		// so the arrow column still reads as one entry per line.
		for _, pkg := range pkgs[1:] {
			fmt.Printf("%s%s   %s\n", indent, strings.Repeat(" ", width), pkg)
		}
	}
}
