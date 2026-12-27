// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

// Command goreleaserwatch reports whether the GoReleaser that builds fhirlint's
// releases is behind the newest GoReleaser release (#788).
//
//	goreleaserwatch [-workflow .github/workflows/release.yml] [-api https://api.github.com]
//
// The version is pinned exactly, as GORELEASER_VERSION in release.yml and
// reproducible-build.yml, because the smoke-tested build, the published one
// and the reproducibility rebuild must come from the same GoReleaser to be the
// same bytes (#549). Dependabot does not read env values, so the pin fell four
// security releases behind unnoticed (v2.20.2, while v2.20.3–v2.20.6 fixed
// secrets leaking into logs). TestGoReleaserPinsMatch (internal/workflows)
// keeps the two files on the same version; this reads one of them.
//
// It prints Markdown: the newer releases and the advisory lines of their notes.
// Exit codes: 0 current, 3 behind, anything else the check itself failed, the
// same convention as jrewatch and duration-watch.sh (#736).
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const exitBehind = 3

func main() {
	workflow := flag.String("workflow", ".github/workflows/release.yml", "workflow whose GORELEASER_VERSION is checked")
	api := flag.String("api", "https://api.github.com", "GitHub API base URL")
	flag.Parse()

	w := &watcher{
		client: &http.Client{Timeout: 30 * time.Second},
		api:    strings.TrimRight(*api, "/"),
		token:  os.Getenv("GH_TOKEN"),
	}
	behind, err := w.run(os.Stdout, *workflow)
	if err != nil {
		fmt.Fprintln(os.Stderr, "goreleaserwatch:", err)
		os.Exit(1)
	}
	if behind {
		os.Exit(exitBehind)
	}
}

type watcher struct {
	client *http.Client
	api    string
	token  string
}

type release struct {
	Tag        string `json:"tag_name"`
	URL        string `json:"html_url"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	version    version
}

// run prints the report and reports whether the pin is behind.
func (w *watcher) run(out io.Writer, workflow string) (bool, error) {
	pinText, err := pinnedVersion(workflow)
	if err != nil {
		return false, err
	}
	pin, err := parseVersion(pinText)
	if err != nil {
		return false, fmt.Errorf("%s: GORELEASER_VERSION: %w", workflow, err)
	}
	releases, err := w.releases()
	if err != nil {
		return false, err
	}
	var newer []release
	for _, r := range releases {
		if pin.less(r.version) {
			newer = append(newer, r)
		}
	}
	if len(newer) == 0 {
		_, err = fmt.Fprintf(out, "GoReleaser `%s` in `%s` is the newest release.\n", pinText, workflow)
		return false, err
	}
	sort.Slice(newer, func(i, j int) bool { return newer[i].version.less(newer[j].version) })

	var b strings.Builder
	fmt.Fprintf(&b, "GoReleaser `%s` in `%s` is behind `%s`.\n\n", pinText, workflow, newer[len(newer)-1].Tag)
	b.WriteString("| Release | Security advisories in its notes |\n|---|---|\n")
	for _, r := range newer {
		adv := advisories(r.Body)
		cell := "none"
		if len(adv) > 0 {
			cell = strings.Join(adv, ", ")
		}
		fmt.Fprintf(&b, "| [%s](%s) | %s |\n", r.Tag, r.URL, cell)
	}
	if len(newer) == len(releases) {
		b.WriteString("\nThe pin is older than every release listed, so there may be more.\n")
	}
	_, err = io.WriteString(out, b.String())
	return true, err
}

var pinRe = regexp.MustCompile(`^\s*GORELEASER_VERSION:\s*["']?([^"'\s#]+)`)

func pinnedVersion(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a workflow path from the command line
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := pinRe.FindStringSubmatch(sc.Text()); m != nil {
			return m[1], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s sets no GORELEASER_VERSION", path)
}

type version [3]int

var versionRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// parseVersion accepts exact releases only: a range or "latest" would defeat
// the point of the pin, and a pre-release is not something to move to.
func parseVersion(s string) (version, error) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return version{}, fmt.Errorf("%q is not an exact vMAJOR.MINOR.PATCH version", s)
	}
	var v version
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return version{}, err
		}
		v[i] = n
	}
	return v, nil
}

func (v version) less(o version) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

// releases returns the newest published releases, pre-releases and tags that
// are not plain versions left out.
func (w *watcher) releases() ([]release, error) {
	req, err := http.NewRequest(http.MethodGet, w.api+"/repos/goreleaser/goreleaser/releases?per_page=50", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if w.token != "" {
		req.Header.Set("Authorization", "Bearer "+w.token)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", req.URL, resp.Status)
	}
	var all []release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&all); err != nil {
		return nil, fmt.Errorf("%s: %w", req.URL, err)
	}
	var out []release
	for _, r := range all {
		if r.Draft || r.Prerelease {
			continue
		}
		v, err := parseVersion(r.Tag)
		if err != nil {
			continue
		}
		r.version = v
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, errors.New("the GitHub API listed no GoReleaser release")
	}
	return out, nil
}

var ghsaRe = regexp.MustCompile(`GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}`)

// advisories returns the GHSA IDs a release's notes mention, each once.
func advisories(body string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ghsaRe.FindAllString(body, -1) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
