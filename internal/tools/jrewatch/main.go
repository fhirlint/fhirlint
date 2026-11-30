// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

// Command jrewatch reports whether the JRE in fhirlint's Docker image is behind
// the newest Temurin release of its feature version (#747).
//
//	jrewatch [-dockerfile Dockerfile] [-image ghcr.io/fhirlint/fhirlint:latest]
//
// Trivy, the image's vulnerability gate, does not see the JRE at all: Temurin
// is a tarball under /opt/java, not an apk package, so a JDK CVE passes it
// (#742, CVE-2026-114938). Dependabot comes a week late by design (its
// cooldown). This reads the version instead and compares it with Adoptium's.
//
// It checks two things, because they need different actions:
//   - every eclipse-temurin base the Dockerfile pins: behind means bump the
//     digest, once the Docker Hub tag carries the release;
//   - the published image: behind, with the pin already current, means a
//     release is due.
//
// The version comes from the image config's JAVA_VERSION, which the Temurin
// images set and fhirlint's image inherits, read from the registry without
// pulling anything.
//
// It prints a Markdown table. Exit codes: 0 everything current, 3 something
// behind, anything else the check itself failed and the table is incomplete,
// the same convention as duration-watch.sh (#736).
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
	"strconv"
	"strings"
	"time"
)

const exitBehind = 3

func main() {
	dockerfile := flag.String("dockerfile", "Dockerfile", "Dockerfile whose eclipse-temurin bases are checked")
	image := flag.String("image", "ghcr.io/fhirlint/fhirlint:latest", "published image to check, empty to skip")
	adoptium := flag.String("adoptium", "https://api.adoptium.net", "Adoptium API base URL")
	flag.Parse()

	w := &watcher{
		client:   &http.Client{Timeout: 30 * time.Second},
		adoptium: strings.TrimRight(*adoptium, "/"),
	}
	behind, err := w.run(os.Stdout, *dockerfile, *image)
	if err != nil {
		fmt.Fprintln(os.Stderr, "jrewatch:", err)
		os.Exit(1)
	}
	if behind {
		os.Exit(exitBehind)
	}
}

type watcher struct {
	client   *http.Client
	adoptium string
	// registryBase overrides https://<host> in tests.
	registryBase func(host string) string
}

// run prints the table and reports whether anything is behind.
func (w *watcher) run(out io.Writer, dockerfile, image string) (bool, error) {
	bases, err := temurinBases(dockerfile)
	if err != nil {
		return false, err
	}
	if len(bases) == 0 {
		return false, fmt.Errorf("%s pins no eclipse-temurin image by digest", dockerfile)
	}

	latest := map[int]javaVersion{}
	latestFor := func(feature int) (javaVersion, error) {
		if v, ok := latest[feature]; ok {
			return v, nil
		}
		v, err := w.adoptiumLatest(feature)
		if err == nil {
			latest[feature] = v
		}
		return v, err
	}

	var rows []string
	behind := false
	pinsCurrent := true
	for _, b := range bases {
		want, err := latestFor(b.feature)
		if err != nil {
			return false, err
		}
		pinned, err := w.imageJavaVersion(ref{host: "registry-1.docker.io", repo: "library/eclipse-temurin", reference: b.digest})
		if err != nil {
			return false, fmt.Errorf("eclipse-temurin@%s: %w", short(b.digest), err)
		}
		status := "current"
		if pinned.less(want) {
			behind, pinsCurrent = true, false
			tagged, err := w.imageJavaVersion(ref{host: "registry-1.docker.io", repo: "library/eclipse-temurin", reference: b.tag})
			switch {
			case err != nil:
				return false, fmt.Errorf("eclipse-temurin:%s: %w", b.tag, err)
			case tagged.less(want):
				status = fmt.Sprintf("**behind**: `%s` on Docker Hub still has %s, bump once it has %s", b.tag, tagged, want)
			default:
				status = fmt.Sprintf("**behind**: bump the digest, `%s` has %s", b.tag, tagged)
			}
		}
		rows = append(rows, fmt.Sprintf("| `Dockerfile` %s (`%s@%s`) | %s | %s | %s |", b.stage, b.tag, short(b.digest), pinned, want, status))
	}

	if image != "" {
		r, err := parseRef(image)
		if err != nil {
			return false, err
		}
		got, err := w.imageJavaVersion(r)
		if err != nil {
			return false, fmt.Errorf("%s: %w", image, err)
		}
		want, err := latestFor(got.feature())
		if err != nil {
			return false, err
		}
		status := "current"
		if got.less(want) {
			behind = true
			status = "**behind**: the Dockerfile pins the newest, release"
			if !pinsCurrent {
				status = "**behind**: release once the Dockerfile pins the newest"
			}
		}
		rows = append(rows, fmt.Sprintf("| `%s` | %s | %s | %s |", image, got, want, status))
	}

	table := "| Image | JRE | Newest Temurin | |\n|---|---|---|---|\n" + strings.Join(rows, "\n") + "\n"
	if _, err := io.WriteString(out, table); err != nil {
		return false, err
	}
	return behind, nil
}

func short(digest string) string {
	d := strings.TrimPrefix(digest, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return "sha256:" + d
}

// base is one `FROM eclipse-temurin:<tag>@<digest> AS <stage>` line.
type base struct {
	tag, digest, stage string
	feature            int
}

var fromRe = regexp.MustCompile(`(?i)^FROM\s+(?:docker\.io/)?(?:library/)?eclipse-temurin:(\d+)([^@\s]*)@(sha256:[0-9a-f]{64})(?:\s+AS\s+(\S+))?`)

func temurinBases(path string) ([]base, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the tool's own argument
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []base
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := fromRe.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		feature, _ := strconv.Atoi(m[1])
		stage := m[4]
		if stage == "" {
			stage = "stage"
		}
		out = append(out, base{tag: m[1] + m[2], digest: m[3], stage: stage, feature: feature})
	}
	return out, sc.Err()
}

// javaVersion is a JDK version such as 25.0.5.1+2: the numeric components,
// then the build.
type javaVersion struct {
	nums  []int
	build int
	text  string
}

var javaVersionRe = regexp.MustCompile(`^(?:jdk-?)?(\d+(?:\.\d+)*)(?:\+(\d+))?`)

func parseJavaVersion(s string) (javaVersion, error) {
	m := javaVersionRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return javaVersion{}, fmt.Errorf("not a Java version: %q", s)
	}
	v := javaVersion{text: m[1]}
	for _, p := range strings.Split(m[1], ".") {
		n, _ := strconv.Atoi(p)
		v.nums = append(v.nums, n)
	}
	if m[2] != "" {
		v.build, _ = strconv.Atoi(m[2])
		v.text += "+" + m[2]
	}
	return v, nil
}

func (v javaVersion) String() string { return v.text }

func (v javaVersion) feature() int {
	if len(v.nums) == 0 {
		return 0
	}
	return v.nums[0]
}

// less compares the numeric components, a missing one counting as 0 (25.0.5 <
// 25.0.5.1), then the build.
func (v javaVersion) less(o javaVersion) bool {
	for i := 0; i < len(v.nums) || i < len(o.nums); i++ {
		a, b := 0, 0
		if i < len(v.nums) {
			a = v.nums[i]
		}
		if i < len(o.nums) {
			b = o.nums[i]
		}
		if a != b {
			return a < b
		}
	}
	return v.build < o.build
}

// adoptiumLatest is the newest GA Temurin JRE for Alpine on x64 of a feature
// version, the build the eclipse-temurin:<n>-jre-alpine images are made of.
func (w *watcher) adoptiumLatest(feature int) (javaVersion, error) {
	url := fmt.Sprintf("%s/v3/assets/latest/%d/hotspot?architecture=x64&image_type=jre&os=alpine-linux&vendor=eclipse", w.adoptium, feature)
	body, err := w.get(url, nil)
	if err != nil {
		return javaVersion{}, fmt.Errorf("adoptium: %w", err)
	}
	var assets []struct {
		ReleaseName string `json:"release_name"`
	}
	if err := json.Unmarshal(body, &assets); err != nil {
		return javaVersion{}, fmt.Errorf("adoptium: %w", err)
	}
	var best javaVersion
	found := false
	for _, a := range assets {
		v, err := parseJavaVersion(a.ReleaseName)
		if err != nil {
			continue
		}
		if !found || best.less(v) {
			best, found = v, true
		}
	}
	if !found {
		return javaVersion{}, fmt.Errorf("adoptium lists no Temurin %d JRE for alpine-linux x64", feature)
	}
	return best, nil
}

// ref is an image in a registry: a tag or a digest.
type ref struct{ host, repo, reference string }

func parseRef(s string) (ref, error) {
	host, rest, ok := strings.Cut(s, "/")
	if !ok || !strings.ContainsAny(host, ".:") {
		return ref{}, fmt.Errorf("image %q: name the registry, e.g. ghcr.io/owner/name:tag", s)
	}
	if repo, digest, ok := strings.Cut(rest, "@"); ok {
		return ref{host, repo, digest}, nil
	}
	repo, tag := rest, "latest"
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		repo, tag = rest[:i], rest[i+1:]
	}
	return ref{host, repo, tag}, nil
}

const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// imageJavaVersion reads JAVA_VERSION from the linux/amd64 image config.
func (w *watcher) imageJavaVersion(r ref) (javaVersion, error) {
	base := "https://" + r.host
	if w.registryBase != nil {
		base = w.registryBase(r.host)
	}
	token, err := w.token(base, r)
	if err != nil {
		return javaVersion{}, err
	}
	auth := map[string]string{"Accept": manifestAccept}
	if token != "" {
		auth["Authorization"] = "Bearer " + token
	}
	body, err := w.get(fmt.Sprintf("%s/v2/%s/manifests/%s", base, r.repo, r.reference), auth)
	if err != nil {
		return javaVersion{}, err
	}
	var m struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return javaVersion{}, err
	}
	if len(m.Manifests) > 0 {
		digest := ""
		for _, d := range m.Manifests {
			if d.Platform.OS == "linux" && d.Platform.Architecture == "amd64" {
				digest = d.Digest
				break
			}
		}
		if digest == "" {
			return javaVersion{}, errors.New("no linux/amd64 image in the index")
		}
		if body, err = w.get(fmt.Sprintf("%s/v2/%s/manifests/%s", base, r.repo, digest), auth); err != nil {
			return javaVersion{}, err
		}
		if err := json.Unmarshal(body, &m); err != nil {
			return javaVersion{}, err
		}
	}
	if m.Config.Digest == "" {
		return javaVersion{}, errors.New("manifest has no config")
	}
	body, err = w.get(fmt.Sprintf("%s/v2/%s/blobs/%s", base, r.repo, m.Config.Digest), auth)
	if err != nil {
		return javaVersion{}, err
	}
	var cfg struct {
		Config struct {
			Env []string `json:"Env"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return javaVersion{}, err
	}
	for _, e := range cfg.Config.Env {
		if v, ok := strings.CutPrefix(e, "JAVA_VERSION="); ok {
			return parseJavaVersion(v)
		}
	}
	return javaVersion{}, errors.New("image config sets no JAVA_VERSION")
}

var challengeParamRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token gets an anonymous pull token by following the registry's Bearer
// challenge; a registry that does not ask for one gets no token.
func (w *watcher) token(base string, r ref) (string, error) {
	resp, err := w.client.Get(base + "/v2/") //nolint:noctx // a one-shot CLI with a client timeout
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		return "", nil
	}
	params := map[string]string{}
	for _, m := range challengeParamRe.FindAllStringSubmatch(resp.Header.Get("WWW-Authenticate"), -1) {
		params[m[1]] = m[2]
	}
	if params["realm"] == "" {
		return "", fmt.Errorf("%s: unauthorised without a Bearer realm", base)
	}
	url := fmt.Sprintf("%s?service=%s&scope=repository:%s:pull", params["realm"], params["service"], r.repo)
	body, err := w.get(url, nil)
	if err != nil {
		return "", err
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return "", err
	}
	if t.Token != "" {
		return t.Token, nil
	}
	return t.AccessToken, nil
}

func (w *watcher) get(url string, header map[string]string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx // a one-shot CLI with a client timeout
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := w.client.Do(req) //nolint:gosec // the URLs are the registries and Adoptium, or the tool's own flags
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return body, nil
}
