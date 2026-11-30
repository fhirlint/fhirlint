// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	oldDigest = "sha256:e1898fd6a11fc965a994d8ace186fd3585aeb636cf8f05f47a723fcfee0b0918"
	newDigest = "sha256:69c2a26e9894016e274c880fa542956d005b3755f84db765145185e87405bd89"
)

// fakeRegistry serves an index → amd64 manifest → config chain for each
// reference, behind a Bearer challenge like Docker Hub and ghcr.io.
type fakeRegistry struct {
	javaVersion map[string]string // "repo@reference" → JAVA_VERSION
}

func (f *fakeRegistry) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	var srv string
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "t-" + r.URL.Query().Get("scope")})
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if srv == "" {
			srv = "http://" + r.Host
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="fake",scope="x"`, srv))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v2/")
		if i := strings.Index(path, "/manifests/"); i >= 0 {
			repo, reference := path[:i], path[i+len("/manifests/"):]
			if strings.HasPrefix(reference, "amd64-") {
				_ = json.NewEncoder(w).Encode(map[string]any{"config": map[string]string{"digest": "cfg-" + strings.TrimPrefix(reference, "amd64-")}})
				return
			}
			if _, ok := f.javaVersion[repo+"@"+reference]; !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"manifests": []map[string]any{
				{"digest": "arm64-x", "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
				{"digest": "amd64-" + repo + "@" + reference, "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
			}})
			return
		}
		if i := strings.Index(path, "/blobs/cfg-"); i >= 0 {
			key := path[i+len("/blobs/cfg-"):]
			_ = json.NewEncoder(w).Encode(map[string]any{"config": map[string]any{"Env": []string{"PATH=/x", "JAVA_VERSION=" + f.javaVersion[key]}}})
			return
		}
		t.Errorf("unexpected registry request %s", r.URL.Path)
		http.NotFound(w, r)
	})
	return mux
}

func adoptiumServer(t *testing.T, releases ...string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/assets/latest/25/hotspot" || r.URL.Query().Get("os") != "alpine-linux" || r.URL.Query().Get("image_type") != "jre" {
			http.NotFound(w, r)
			return
		}
		var out []map[string]string
		for _, rel := range releases {
			out = append(out, map[string]string{"release_name": rel})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dockerfile(t *testing.T, digest string) string {
	p := filepath.Join(t.TempDir(), "Dockerfile")
	body := "FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder\n" +
		"FROM eclipse-temurin:25-jre-alpine@" + digest + " AS jar-downloader\n" +
		"FROM eclipse-temurin:25-jre-alpine@" + digest + " AS runtime\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func check(t *testing.T, reg *fakeRegistry, adoptium *httptest.Server, df, image string) (string, bool, error) {
	t.Helper()
	srv := httptest.NewServer(reg.handler(t))
	t.Cleanup(srv.Close)
	w := &watcher{client: srv.Client(), adoptium: adoptium.URL, registryBase: func(string) string { return srv.URL }}
	var out bytes.Buffer
	behind, err := w.run(&out, df, image)
	return out.String(), behind, err
}

func TestCurrent(t *testing.T) {
	reg := &fakeRegistry{javaVersion: map[string]string{
		"library/eclipse-temurin@" + newDigest: "jdk-25.0.5.1+2",
		"fhirlint/fhirlint@latest":             "jdk-25.0.5.1+2",
	}}
	out, behind, err := check(t, reg, adoptiumServer(t, "jdk-25.0.5.1+2"), dockerfile(t, newDigest), "ghcr.io/fhirlint/fhirlint:latest")
	if err != nil || behind {
		t.Fatalf("behind=%v err=%v\n%s", behind, err, out)
	}
	if strings.Count(out, "| current |") != 3 {
		t.Errorf("want both stages and the image current:\n%s", out)
	}
}

// The state v1.18.0 shipped in (#742): Temurin had 25.0.5.1 and the tag
// carried it, the pin and the published image were still on 25.0.5.
func TestBehind_TagHasTheFix(t *testing.T) {
	reg := &fakeRegistry{javaVersion: map[string]string{
		"library/eclipse-temurin@" + oldDigest:   "jdk-25.0.5+8",
		"library/eclipse-temurin@25-jre-alpine": "jdk-25.0.5.1+2",
		"fhirlint/fhirlint@1.18.0":              "jdk-25.0.5+8",
	}}
	out, behind, err := check(t, reg, adoptiumServer(t, "jdk-25.0.5.1+2"), dockerfile(t, oldDigest), "ghcr.io/fhirlint/fhirlint:1.18.0")
	if err != nil || !behind {
		t.Fatalf("behind=%v err=%v\n%s", behind, err, out)
	}
	for _, want := range []string{"bump the digest, `25-jre-alpine` has 25.0.5.1+2", "release once the Dockerfile pins the newest"} {
		if !strings.Contains(out, want) {
			t.Errorf("want %q in\n%s", want, out)
		}
	}
}

// Adoptium is a day or so ahead of Docker Hub: say so instead of asking for
// a bump that cannot be made yet.
func TestBehind_TagNotYetRebuilt(t *testing.T) {
	reg := &fakeRegistry{javaVersion: map[string]string{
		"library/eclipse-temurin@" + oldDigest:   "jdk-25.0.5+8",
		"library/eclipse-temurin@25-jre-alpine": "jdk-25.0.5+8",
	}}
	out, behind, err := check(t, reg, adoptiumServer(t, "jdk-25.0.5.1+2"), dockerfile(t, oldDigest), "")
	if err != nil || !behind {
		t.Fatalf("behind=%v err=%v\n%s", behind, err, out)
	}
	if !strings.Contains(out, "on Docker Hub still has 25.0.5+8, bump once it has 25.0.5.1+2") {
		t.Errorf("want the Docker Hub lag named:\n%s", out)
	}
}

// The pin is current but no release went out yet.
func TestBehind_OnlyThePublishedImage(t *testing.T) {
	reg := &fakeRegistry{javaVersion: map[string]string{
		"library/eclipse-temurin@" + newDigest: "jdk-25.0.5.1+2",
		"fhirlint/fhirlint@latest":             "jdk-25.0.5+8",
	}}
	out, behind, err := check(t, reg, adoptiumServer(t, "jdk-25.0.5.1+2"), dockerfile(t, newDigest), "ghcr.io/fhirlint/fhirlint:latest")
	if err != nil || !behind {
		t.Fatalf("behind=%v err=%v\n%s", behind, err, out)
	}
	if !strings.Contains(out, "the Dockerfile pins the newest, release") {
		t.Errorf("want a release asked for:\n%s", out)
	}
}

// A failed lookup is an error, never "current" and never "behind".
func TestLookupFailureIsAnError(t *testing.T) {
	reg := &fakeRegistry{javaVersion: map[string]string{}}
	_, behind, err := check(t, reg, adoptiumServer(t, "jdk-25.0.5.1+2"), dockerfile(t, newDigest), "")
	if err == nil || behind {
		t.Fatalf("behind=%v err=%v, want an error", behind, err)
	}
	empty := adoptiumServer(t)
	reg = &fakeRegistry{javaVersion: map[string]string{"library/eclipse-temurin@" + newDigest: "jdk-25.0.5.1+2"}}
	if _, _, err := check(t, reg, empty, dockerfile(t, newDigest), ""); err == nil {
		t.Fatal("want an error when Adoptium lists no release")
	}
}

func TestDockerfileWithoutTemurinIsAnError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(p, []byte("FROM alpine:3.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &watcher{client: http.DefaultClient}
	if _, err := w.run(&bytes.Buffer{}, p, ""); err == nil {
		t.Fatal("want an error: the check would silently pass")
	}
}

func TestJavaVersionOrder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		less bool
	}{
		{"jdk-25.0.5+8", "jdk-25.0.5.1+2", true}, // the #742 case: a fourth component
		{"jdk-25.0.5.1+2", "jdk-25.0.5+8", false},
		{"25.0.5+8", "25.0.5+9", true},
		{"25.0.5+9", "25.0.5+9", false},
		{"jdk-21.0.13.1+1", "jdk-25.0.1+8", true},
		{"jdk-25.0.10+3", "jdk-25.0.9+1", false}, // numeric, not lexical
	} {
		a, err := parseJavaVersion(c.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := parseJavaVersion(c.b)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.less(b); got != c.less {
			t.Errorf("%s < %s = %v, want %v", c.a, c.b, got, c.less)
		}
	}
}
