// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeWorkflow(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "release.yml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const workflowPinned = `name: Release
env:
  # Exact, not a range (#549).
  GORELEASER_VERSION: v2.20.2
jobs: {}
`

// fakeGitHub serves the releases list and checks the token is passed on.
func fakeGitHub(t *testing.T, releases []map[string]any) *watcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/goreleaser/goreleaser/releases" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q, want the token", got)
		}
		_ = json.NewEncoder(w).Encode(releases)
	}))
	t.Cleanup(srv.Close)
	return &watcher{client: srv.Client(), api: srv.URL, token: "tok"}
}

func rel(tag, body string) map[string]any {
	return map[string]any{"tag_name": tag, "html_url": "https://example.test/" + tag, "body": body}
}

func TestBehindListsNewerReleasesWithAdvisories(t *testing.T) {
	w := fakeGitHub(t, []map[string]any{
		rel("v2.20.7", "* fix(archive): add binaries in a stable order"),
		{"tag_name": "v2.21.0-rc1", "prerelease": true, "body": "GHSA-2222-3333-4444"},
		rel("v2.20.6", "* sec: redact fine-grained GitHub PATs [GHSA-5gw7-cgm7-rvfg](https://x) GHSA-5gw7-cgm7-rvfg"),
		rel("v2.20.3", "* [GHSA-qx28-5g8c-9fw6](https://x): the snapshot version was embedded unescaped"),
		rel("v2.20.2", "* GHSA-9999-9999-9999 already in the pinned version"),
		rel("nightly", ""),
	})
	var out bytes.Buffer
	behind, err := w.run(&out, writeWorkflow(t, workflowPinned))
	if err != nil {
		t.Fatal(err)
	}
	if !behind {
		t.Fatalf("not behind:\n%s", out.String())
	}
	got := out.String()
	for _, want := range []string{
		"`v2.20.2` in",
		"is behind `v2.20.7`",
		"| [v2.20.3](https://example.test/v2.20.3) | GHSA-qx28-5g8c-9fw6 |",
		"| [v2.20.6](https://example.test/v2.20.6) | GHSA-5gw7-cgm7-rvfg |",
		"| [v2.20.7](https://example.test/v2.20.7) | none |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"rc1", "GHSA-9999", "nightly", "more"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("report contains %q:\n%s", unwanted, got)
		}
	}
	// Oldest first, so the table reads as an upgrade path.
	if strings.Index(got, "v2.20.3]") > strings.Index(got, "v2.20.7]") {
		t.Errorf("releases not in ascending order:\n%s", got)
	}
}

func TestCurrentPin(t *testing.T) {
	w := fakeGitHub(t, []map[string]any{rel("v2.20.2", ""), rel("v2.20.1", "")})
	var out bytes.Buffer
	behind, err := w.run(&out, writeWorkflow(t, workflowPinned))
	if err != nil || behind {
		t.Fatalf("behind=%v err=%v:\n%s", behind, err, out.String())
	}
	if !strings.Contains(out.String(), "is the newest release") {
		t.Errorf("unexpected report:\n%s", out.String())
	}
}

// Compared as numbers: v2.9.0 is older than v2.20.2, though it sorts after it
// as a string.
func TestVersionsCompareNumerically(t *testing.T) {
	w := fakeGitHub(t, []map[string]any{rel("v2.9.0", ""), rel("v2.20.2", "")})
	var out bytes.Buffer
	if behind, err := w.run(&out, writeWorkflow(t, workflowPinned)); err != nil || behind {
		t.Fatalf("behind=%v err=%v:\n%s", behind, err, out.String())
	}
}

func TestPinOlderThanEveryListedRelease(t *testing.T) {
	w := fakeGitHub(t, []map[string]any{rel("v2.21.0", ""), rel("v2.20.9", "")})
	var out bytes.Buffer
	behind, err := w.run(&out, writeWorkflow(t, workflowPinned))
	if err != nil || !behind {
		t.Fatalf("behind=%v err=%v", behind, err)
	}
	if !strings.Contains(out.String(), "may be more") {
		t.Errorf("no hint that the list is incomplete:\n%s", out.String())
	}
}

// A failed lookup or an unreadable pin is an error, never "current": exit 0
// would close the open issue (#736).
func TestFailuresAreErrors(t *testing.T) {
	cases := map[string]struct {
		workflow string
		releases []map[string]any
	}{
		"no pin":         {"env: {}\n", []map[string]any{rel("v2.20.7", "")}},
		"range pin":      {"env:\n  GORELEASER_VERSION: '~> v2'\n", []map[string]any{rel("v2.20.7", "")}},
		"no releases":    {workflowPinned, []map[string]any{}},
		"only nightlies": {workflowPinned, []map[string]any{rel("nightly", "")}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := fakeGitHub(t, c.releases)
			if _, err := w.run(&bytes.Buffer{}, writeWorkflow(t, c.workflow)); err == nil {
				t.Error("no error")
			}
		})
	}
}

func TestAPIErrorIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	w := &watcher{client: srv.Client(), api: srv.URL}
	if _, err := w.run(&bytes.Buffer{}, writeWorkflow(t, workflowPinned)); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want the 403", err)
	}
}

// The real workflow parses: a reformatted env block must not turn into "no pin".
func TestRepositoryWorkflowHasAPin(t *testing.T) {
	v, err := pinnedVersion(filepath.Join("..", "..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseVersion(v); err != nil {
		t.Error(err)
	}
}
