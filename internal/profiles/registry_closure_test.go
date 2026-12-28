// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

//go:build registry

package profiles_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fhirlint/fhirlint/internal/igaudit"
	"github.com/fhirlint/fhirlint/internal/registry"
)

// closureTimeout bounds the whole walk. A run over the alias table reads about
// ninety package manifests and took 40 seconds on 2026-12-28.
const closureTimeout = 4 * time.Minute

// closureWorkers is how many manifests are fetched at once. packages.fhir.org
// answers 429 to a burst, and the walk is not worth a rate limit.
const closureWorkers = 4

// maxTarballBytes bounds how much of one tarball is read while looking for its
// manifest. package/package.json is usually the first entry, so the walk
// rarely reads more than a few kilobytes of any tarball.
const maxTarballBytes = 256 << 20

// TestAliasDependenciesResolve walks the dependency closure of every alias and
// fails on a dependency no public registry serves (#796).
//
// TestAliasesResolve checks the pinned packages only. That is how
// kerndatensatz.base#2027.0.0 would have passed while the validator cannot load
// it: two of its dependencies are distributed by the BfArM ZTS only (#789).
//
// The closure is the one the validator builds. A range such as "2026.0.x"
// resolves as PackageClient.getLatestVersion does in org.hl7.fhir.core 7.0.11:
// the highest final release that matches, asked of each registry in the
// validator's order, and the first registry with a match wins. A pre-release
// never matches a range, because VersionUtilities.versionMatches requires the
// release label to match too.
//
// What fails: a dependency, exact or a range, that no registry serves. What
// is only logged: a pre-release or a deprecated package in the closure, which
// loads fine; a dependency that could not be checked because a registry did
// not answer, which says nothing about the package.
func TestAliasDependenciesResolve(t *testing.T) {
	ids, byID := aliasIndex()
	ctx, cancel := context.WithTimeout(context.Background(), closureTimeout)
	defer cancel()

	w := &closureWalk{client: &http.Client{Timeout: 30 * time.Second}}
	w.run(ctx, ids)

	if w.checked == 0 && len(w.unchecked) > 0 {
		t.Skipf("registry unreachable: none of the %d packages could be read", len(w.unchecked))
	}
	for _, u := range w.unchecked {
		t.Logf("could not check %s: %s", u.path, u.err)
	}
	for _, m := range w.missing {
		t.Errorf("alias %s: %s: %s", named(byID, m.root), m.path, m.why)
	}
	for _, p := range w.prereleases {
		t.Logf("pre-release in the closure: %s", p)
	}

	// Deprecation is on the packument, which igaudit already reads.
	closure := slices.Sorted(maps.Keys(w.seen))
	report := igaudit.Audit(ctx, igaudit.NewClient(), closure)
	for _, p := range report.Packages {
		if p.Deprecated {
			note := p.DeprecationNote
			if note == "" {
				note = "no reason given"
			}
			t.Logf("deprecated in the closure: %s (%s), reached via %s", p.ID, note, w.via(p.ID))
		}
	}
	t.Logf("%d aliases, %d packages in the closure", len(ids), len(closure))
}

// closureWalk is the state of one walk. seen holds every resolved name#version,
// with the path that first reached it.
type closureWalk struct {
	client *http.Client

	mu          sync.Mutex
	seen        map[string]string
	root        map[string]string
	checked     int
	missing     []closureMissing
	unchecked   []closureUnchecked
	prereleases []string
}

type closureMissing struct{ root, path, why string }

type closureUnchecked struct{ path, err string }

func (w *closureWalk) via(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[id]
}

// run walks breadth first, one level at a time, closureWorkers at once.
func (w *closureWalk) run(ctx context.Context, roots []string) {
	w.seen = map[string]string{}
	w.root = map[string]string{}
	for _, id := range roots {
		w.seen[id] = id
		w.root[id] = id
	}
	level := roots
	for len(level) > 0 {
		found := make([][]string, len(level))
		var wg sync.WaitGroup
		sem := make(chan struct{}, closureWorkers)
		for i, id := range level {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				found[i] = w.visit(ctx, id)
			}()
		}
		wg.Wait()
		level = slices.Concat(found...)
	}
}

// resolvedDep is one dependency of a package, resolved to a version, or the
// reason it could not be.
type resolvedDep struct {
	path, id  string
	missing   string
	unchecked string
}

// visit reads one package's manifest, resolves its dependencies and records
// the outcome. It returns the dependencies not seen before. Called
// concurrently: the network work runs unlocked, the bookkeeping under w.mu.
func (w *closureWalk) visit(ctx context.Context, id string) []string {
	w.mu.Lock()
	path, root := w.seen[id], w.root[id]
	w.mu.Unlock()

	name, version, _ := strings.Cut(id, "#")
	deps, err := readManifest(ctx, w.client, name, version)
	var resolved []resolvedDep
	if err == nil {
		for _, depName := range slices.Sorted(maps.Keys(deps)) {
			if corePackages[depName] {
				continue
			}
			resolved = append(resolved, resolveDep(ctx, w.client, path, depName, deps[depName]))
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case errors.Is(err, registry.ErrNotFound):
		w.missing = append(w.missing, closureMissing{root, path, "no public registry serves this package"})
		return nil
	case err != nil:
		w.unchecked = append(w.unchecked, closureUnchecked{path, err.Error()})
		return nil
	}
	w.checked++

	var fresh []string
	for _, d := range resolved {
		switch {
		case d.missing != "":
			w.missing = append(w.missing, closureMissing{root, d.path, d.missing})
			continue
		case d.unchecked != "":
			w.unchecked = append(w.unchecked, closureUnchecked{d.path, d.unchecked})
			continue
		}
		if _, ok := w.seen[d.id]; ok {
			continue
		}
		w.seen[d.id] = d.path
		w.root[d.id] = root
		if _, v, _ := strings.Cut(d.id, "#"); strings.Contains(v, "-") {
			w.prereleases = append(w.prereleases, d.path)
		}
		fresh = append(fresh, d.id)
	}
	return fresh
}

// corePackages are the dependencies IgLoader never loads: it skips any id
// VersionUtilities.isCorePackage names (org.hl7.fhir.core 7.0.11) and takes
// the core definitions from -version instead. Walking them would report
// hl7.fhir.r4.core#4.0.0, which subscriptions-backport.r4 1.1.0 names and no
// registry serves, though no user ever needs it.
var corePackages = map[string]bool{
	"hl7.fhir.core": true, "hl7.fhir.r2.core": true, "hl7.fhir.r2b.core": true, "hl7.fhir.r3.core": true,
	"hl7.fhir.r4.core": true, "hl7.fhir.r4b.core": true, "hl7.fhir.r5.core": true, "hl7.fhir.r6.core": true,
}

// resolveDep turns one manifest entry into the name#version the validator
// would load.
func resolveDep(ctx context.Context, client *http.Client, parent, name, constraint string) resolvedDep {
	d := resolvedDep{path: parent + " → " + name + "#" + constraint}
	switch {
	case constraint == "" || constraint == "current" || constraint == "dev" || strings.HasPrefix(constraint, "current$"):
		// A CI build: what it resolves to is not on a registry at all.
		d.unchecked = "a CI-build version, not on any registry"
	case hasWildcard(constraint):
		v, err := resolveRange(ctx, client, name, constraint)
		switch {
		case errors.Is(err, registry.ErrNotFound):
			d.missing = "no public registry serves this package"
		case err != nil:
			d.unchecked = err.Error()
		case v == "":
			d.missing = "no final release matches the range"
		default:
			d.id = name + "#" + v
			d.path += " (" + v + ")"
		}
	default:
		d.id = name + "#" + constraint
	}
	return d
}

// readManifest streams a package's tarball from the first registry that has
// it, as the validator downloads it, and returns the dependencies in
// package/package.json. It stops reading at that entry.
func readManifest(ctx context.Context, client *http.Client, name, version string) (map[string]string, error) {
	resp, from, err := registry.Get(ctx, client, registry.Default(), name+"/"+version, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	gz, err := gzip.NewReader(io.LimitReader(resp.Body, maxTarballBytes))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", registry.Host(from), err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s: the tarball has no package/package.json", registry.Host(from))
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", registry.Host(from), err)
		}
		if hdr.Name != "package/package.json" {
			continue
		}
		var m struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if err := json.NewDecoder(tr).Decode(&m); err != nil {
			return nil, fmt.Errorf("%s: package/package.json: %w", registry.Host(from), err)
		}
		return m.Dependencies, nil
	}
}

// hasWildcard reports whether a dependency constraint is a range the
// validator resolves against the registry ("2026.0.x", "1.5.*").
func hasWildcard(constraint string) bool {
	for part := range strings.SplitSeq(constraint, ".") {
		if part == "x" || part == "X" || part == "*" {
			return true
		}
	}
	return false
}

// resolveRange picks what the validator would load for a range: each registry
// in turn, the first with a matching final release wins, and within it the
// highest. "" with a nil error means the package exists but nothing matches.
func resolveRange(ctx context.Context, client *http.Client, name, constraint string) (string, error) {
	var failure error
	found := false
	for _, base := range registry.Default() {
		resp, _, err := registry.Get(ctx, client, []string{base}, name, "application/json")
		if errors.Is(err, registry.ErrNotFound) {
			continue
		}
		if err != nil {
			failure = err
			continue
		}
		var doc struct {
			Versions map[string]json.RawMessage `json:"versions"`
		}
		err = json.NewDecoder(resp.Body).Decode(&doc)
		_ = resp.Body.Close()
		if err != nil {
			failure = fmt.Errorf("%s: %w", registry.Host(base), err)
			continue
		}
		found = true
		best := ""
		for v := range doc.Versions {
			if !rangeMatches(constraint, v) {
				continue
			}
			if cmp, ok := igaudit.CompareVersions(v, best); best == "" || (ok && cmp > 0) {
				best = v
			}
		}
		if best != "" {
			return best, nil
		}
	}
	if found {
		return "", nil
	}
	if failure != nil {
		return "", failure
	}
	return "", registry.ErrNotFound
}

// rangeMatches is VersionUtilities.versionMatches for the ranges package
// manifests use: the same number of parts, each equal or a wildcard, and a
// candidate with neither a release label nor build metadata.
func rangeMatches(constraint, candidate string) bool {
	if strings.ContainsAny(candidate, "-+") {
		return false
	}
	want := strings.Split(constraint, ".")
	got := strings.Split(candidate, ".")
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		switch want[i] {
		case "x", "X", "*":
			if got[i] == "" {
				return false
			}
		default:
			if want[i] != got[i] {
				return false
			}
		}
	}
	return true
}

// TestRangeMatches pins rangeMatches to VersionUtilities.versionMatches on the
// cases the alias closure has: a final matches, a pre-release and a build do
// not, and the number of parts must agree.
func TestRangeMatches(t *testing.T) {
	for _, c := range []struct {
		constraint, candidate string
		want                  bool
	}{
		{"2026.0.x", "2026.0.3", true},
		{"2026.0.x", "2026.0.10", true},
		{"2026.0.x", "2026.1.0", false},
		{"2026.0.x", "2026.0.0-ballot", false},
		{"2026.0.x", "2026.0.1+build", false},
		{"1.5.x", "1.5", false},
		{"1.x", "1.5.0", false},
		{"1.*.*", "1.5.0", true},
		{"1.5.X", "1.5.2", true},
	} {
		if got := rangeMatches(c.constraint, c.candidate); got != c.want {
			t.Errorf("rangeMatches(%q, %q) = %v, want %v", c.constraint, c.candidate, got, c.want)
		}
	}
	for c, want := range map[string]bool{"2026.0.x": true, "1.5.*": true, "1.5.0": false, "current": false, "6.0.0-ballot": false} {
		if got := hasWildcard(c); got != want {
			t.Errorf("hasWildcard(%q) = %v, want %v", c, got, want)
		}
	}
}
