// Copyright The fhirlint Authors
// SPDX-License-Identifier: Apache-2.0

// Package refcheck performs referential-integrity checking across a set of FHIR
// resources: it indexes every resource's identity (ResourceType/id, Bundle entry
// fullUrls) and then reports literal references that do not resolve within the
// validated set. Contained (#id) references are resolved within their own
// resource. It is pure Go — no JVM round-trip.
//
// Findings are emitted as validator issues with message ID "ref:unresolved"
// (a local reference with no matching target, reported as an error),
// "ref:external" (an absolute reference to a server outside the set, which
// cannot be checked, reported as information) or "ref:bundle-not-restful" (a
// Type/id reference in a Bundle entry whose fullUrl is not RESTful, which the
// Bundle rules cannot resolve although another entry matches it, a warning).
package refcheck

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fhirlint/fhirlint/internal/validator"
)

// Message IDs and default severities for reference findings.
const (
	MsgUnresolved       = "ref:unresolved"
	MsgExternal         = "ref:external"
	MsgBundleNotRESTful = "ref:bundle-not-restful"

	sevUnresolved       = "error"
	sevExternal         = "information"
	sevBundleNotRESTful = "warning"
)

// resourceTypeRe matches a FHIR resource type token (UpperCamelCase letters).
var resourceTypeRe = regexp.MustCompile(`^[A-Z][A-Za-z]+$`)

// Index holds every resolvable reference target across a dataset.
type Index struct {
	typeIDs  map[string]struct{} // "Patient/123"
	fullURLs map[string]struct{} // "urn:uuid:…", "http://host/fhir/Patient/123"
}

// NewIndex returns an empty index.
func NewIndex() *Index {
	return &Index{typeIDs: map[string]struct{}{}, fullURLs: map[string]struct{}{}}
}

func (ix *Index) addTypeID(rt, id string) {
	if rt != "" && id != "" {
		ix.typeIDs[rt+"/"+id] = struct{}{}
	}
}

// Add indexes a resource's identity and, for every Bundle in it, each entry's
// fullUrl and nested resource identity. That includes a Bundle inside a Bundle
// entry and a Bundle contained in another resource (a Questionnaire's
// extraction template, for one): their entries reference each other just like
// a top-level Bundle's do (#577). Malformed JSON is ignored.
func (ix *Index) Add(resourceJSON []byte) {
	var root map[string]interface{}
	if err := json.Unmarshal(resourceJSON, &root); err != nil {
		return
	}
	rt, _ := root["resourceType"].(string)
	id, _ := root["id"].(string)
	ix.addTypeID(rt, id)
	ix.addBundles(root)
}

// addBundles indexes the entries of every Bundle at or below node.
func (ix *Index) addBundles(node interface{}) {
	switch n := node.(type) {
	case map[string]interface{}:
		if rt, _ := n["resourceType"].(string); rt == "Bundle" {
			ix.addBundleEntries(n)
		}
		for _, v := range n {
			ix.addBundles(v)
		}
	case []interface{}:
		for _, v := range n {
			ix.addBundles(v)
		}
	}
}

func (ix *Index) addBundleEntries(bundle map[string]interface{}) {
	entries, ok := bundle["entry"].([]interface{})
	if !ok {
		return
	}
	for _, e := range entries {
		entry, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if fu, ok := entry["fullUrl"].(string); ok && fu != "" {
			ix.fullURLs[fu] = struct{}{}
		}
		if r, ok := entry["resource"].(map[string]interface{}); ok {
			nrt, _ := r["resourceType"].(string)
			nid, _ := r["id"].(string)
			ix.addTypeID(nrt, nid)
		}
	}
}

// CheckWithRefs returns findings for every unresolved or external reference
// in the resource, and the reference values it reported as unresolved.
// Contained (#id) references are resolved within the resource. The findings
// are sorted by location for deterministic output.
//
// The validator reports some of the same references itself, and a caller that
// shows both ends up printing one dangling reference twice under two severities
// (#436). Reconciling the two needs the reference value, which this check
// already has and which neither message carries as a field — so it is returned
// rather than parsed back out of message text.
//
// Only unresolved references are collected. An external reference is a
// different statement ("points outside the validated set"), and nothing the
// validator emits duplicates it.
func CheckWithRefs(resourceJSON []byte, ix *Index) ([]validator.Issue, map[string]struct{}) {
	var root map[string]interface{}
	if err := json.Unmarshal(resourceJSON, &root); err != nil {
		return nil, nil
	}
	rt, _ := root["resourceType"].(string)
	if rt == "" {
		rt = "(resource)"
	}
	c := &collector{unresolved: map[string]struct{}{}}
	walk(root, rt, nil, ix, c)

	sort.SliceStable(c.issues, func(i, j int) bool {
		if c.issues[i].Location != c.issues[j].Location {
			return c.issues[i].Location < c.issues[j].Location
		}
		return c.issues[i].Message < c.issues[j].Message
	})
	return c.issues, c.unresolved
}

// collector gathers what a walk found: the issues to report, and the reference
// values behind the unresolved ones.
type collector struct {
	issues     []validator.Issue
	unresolved map[string]struct{}
}

func (c *collector) add(iss validator.Issue, ref string) {
	c.issues = append(c.issues, iss)
	if iss.MessageID == MsgUnresolved {
		c.unresolved[ref] = struct{}{}
	}
}

// walk recursively visits node, collecting reference findings. contained is the
// set of contained resource ids in scope. It is recomputed whenever a resource
// (an object with a resourceType) is entered, except for a contained resource:
// that has no contained resources of its own, and a "#id" in it points at a
// sibling in its container (#577).
func walk(node interface{}, path string, contained map[string]struct{}, ix *Index, c *collector) {
	walkNode(node, path, contained, false, entryScope{}, ix, c)
}

// entryScope is the Bundle entry a reference sits in: the fullUrl of that
// entry, and the Type/id → fullUrl of every entry of its Bundle. It is empty
// outside a Bundle entry, and in a batch or transaction (see bundleRelativeRule).
type entryScope struct {
	fullURL string
	entries map[string]string
}

func walkNode(node interface{}, path string, contained map[string]struct{}, inContained bool, scope entryScope, ix *Index, c *collector) {
	switch n := node.(type) {
	case map[string]interface{}:
		rt, isResource := n["resourceType"]
		if isResource && !inContained {
			contained = containedIDs(n)
		}
		if rt == "Bundle" {
			walkBundle(n, path, contained, scope, ix, c)
			return
		}
		for k, v := range n {
			if k == "reference" {
				// A string "reference" directly on a resource is one of its own
				// elements, such as DetectedIssue.reference (a uri), not the
				// reference of a Reference datatype, which is always an object.
				if ref, ok := v.(string); ok && !isResource {
					if iss, normalised, ok := classify(ref, path+".reference", contained, scope, ix); ok {
						c.add(iss, normalised)
					}
					continue
				}
			}
			if k == "contained" && isResource && !inContained {
				if arr, ok := v.([]interface{}); ok {
					for i, e := range arr {
						walkNode(e, fmt.Sprintf("%s[%d]", joinPath(path, k), i), contained, true, scope, ix, c)
					}
					continue
				}
			}
			walkNode(v, joinPath(path, k), contained, false, scope, ix, c)
		}
	case []interface{}:
		for i, e := range n {
			walkNode(e, fmt.Sprintf("%s[%d]", path, i), contained, inContained, scope, ix, c)
		}
	}
}

// walkBundle walks a Bundle, giving each entry's resource the scope of its
// entry. Everything else in the Bundle (its own elements, an entry's request
// or response) keeps the scope the Bundle itself sits in.
func walkBundle(b map[string]interface{}, path string, contained map[string]struct{}, outer entryScope, ix *Index, c *collector) {
	entries, _ := b["entry"].([]interface{})
	var byTypeID map[string]string
	if bundleRelativeRule(b) {
		byTypeID = entryTypeIDs(entries)
	}
	for k, v := range b {
		if k != "entry" || entries == nil {
			walkNode(v, joinPath(path, k), contained, false, outer, ix, c)
			continue
		}
		for i, e := range entries {
			epath := fmt.Sprintf("%s[%d]", joinPath(path, k), i)
			entry, ok := e.(map[string]interface{})
			if !ok {
				continue
			}
			for ek, ev := range entry {
				if ek != "resource" {
					walkNode(ev, joinPath(epath, ek), contained, false, outer, ix, c)
					continue
				}
				fu, _ := entry["fullUrl"].(string)
				walkNode(ev, joinPath(epath, ek), contained, false, entryScope{fullURL: strings.TrimSpace(fu), entries: byTypeID}, ix, c)
			}
		}
	}
}

// bundleRelativeRule reports whether the Bundle rule for relative references
// applies: a Type/id reference resolves against another entry only when the
// fullUrl of the entry containing it is a RESTful URL, which a urn:uuid or
// urn:oid is not (bundle.html#references, the same in R4 and R5). Validator
// 7.0.7 and later apply it to every FHIR version (#757).
//
// A batch or transaction is left out. There a relative reference usually means
// a resource on the server the Bundle is sent to, and the validator resolves it
// against that base when it has one, so a match by type and id is not evidence
// of a mistake.
func bundleRelativeRule(b map[string]interface{}) bool {
	switch t, _ := b["type"].(string); t {
	case "batch", "transaction", "batch-response", "transaction-response":
		return false
	}
	return true
}

// entryTypeIDs maps the Type/id of each entry's resource to the entry's
// fullUrl. The first entry wins when two share a Type/id.
func entryTypeIDs(entries []interface{}) map[string]string {
	out := map[string]string{}
	for _, e := range entries {
		entry, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		r, ok := entry["resource"].(map[string]interface{})
		if !ok {
			continue
		}
		rt, _ := r["resourceType"].(string)
		id, _ := r["id"].(string)
		fu, _ := entry["fullUrl"].(string)
		if rt == "" || id == "" {
			continue
		}
		if _, seen := out[rt+"/"+id]; !seen {
			out[rt+"/"+id] = strings.TrimSpace(fu)
		}
	}
	return out
}

// restfulFullURL reports whether a fullUrl is a RESTful URL: an http(s) URL
// that ends in Type/id. Only then can a relative reference in the entry be made
// absolute against it.
func restfulFullURL(fu string) bool {
	if !isAbsoluteURL(fu) {
		return false
	}
	_, ok := trailingTypeID(fu)
	return ok
}

// containedIDs returns the ids declared in a resource's contained array.
func containedIDs(res map[string]interface{}) map[string]struct{} {
	out := map[string]struct{}{}
	arr, ok := res["contained"].([]interface{})
	if !ok {
		return out
	}
	for _, c := range arr {
		if cm, ok := c.(map[string]interface{}); ok {
			if id, ok := cm["id"].(string); ok && id != "" {
				out[id] = struct{}{}
			}
		}
	}
	return out
}

// classify resolves a single literal reference against the index (and the
// contained scope) and returns an issue when it does not resolve, along with
// the trimmed reference value the issue is about.
func classify(ref, location string, contained map[string]struct{}, scope entryScope, ix *Index) (validator.Issue, string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return validator.Issue{}, "", false
	}

	// Contained reference: resolves within the enclosing resource.
	if strings.HasPrefix(ref, "#") {
		id := ref[1:]
		if id == "" {
			return validator.Issue{}, "", false // "#" refers to the container itself
		}
		if _, ok := contained[id]; ok {
			return validator.Issue{}, "", false
		}
		return issue(sevUnresolved, MsgUnresolved, location,
			fmt.Sprintf("contained reference %q has no matching contained resource", ref)), ref, true
	}

	// urn: reference (urn:uuid / urn:oid) — resolves against a Bundle entry fullUrl.
	if strings.HasPrefix(ref, "urn:") {
		if _, ok := ix.fullURLs[ref]; ok {
			return validator.Issue{}, "", false
		}
		return issue(sevUnresolved, MsgUnresolved, location,
			fmt.Sprintf("unresolved reference %q (no matching entry fullUrl in the validated set)", ref)), ref, true
	}

	// Absolute URL reference.
	if isAbsoluteURL(ref) {
		if _, ok := ix.fullURLs[ref]; ok {
			return validator.Issue{}, "", false
		}
		if tid, ok := trailingTypeID(ref); ok {
			if _, ok := ix.typeIDs[tid]; ok {
				return validator.Issue{}, "", false
			}
		}
		return issue(sevExternal, MsgExternal, location,
			fmt.Sprintf("reference %q points outside the validated set (external — not checked)", ref)), ref, true
	}

	// Relative literal reference: Type/id (optionally /_history/…).
	tid, ok := relativeTypeID(ref)
	if !ok {
		return validator.Issue{}, "", false // not a recognisable literal reference (e.g. logical)
	}
	// Another entry of the same Bundle has this Type/id, but the entry holding
	// the reference has a fullUrl the reference cannot be made absolute against.
	// A match in another file of the set is not affected: that is fhirlint's
	// own cross-file resolution, not the Bundle rule.
	//
	// An entry without a fullUrl is left out: the validator reports the missing
	// fullUrl as an error itself (Bundle_BUNDLE_Entry_NoFullUrl), which is the
	// fix, and there is no fullUrl to point the reference at.
	if target, ok := scope.entries[tid]; ok && scope.fullURL != "" && !restfulFullURL(scope.fullURL) {
		return issue(sevBundleNotRESTful, MsgBundleNotRESTful, location, bundleNotRESTfulMessage(ref, target, scope.fullURL)), ref, true
	}
	if _, ok := ix.typeIDs[tid]; ok {
		return validator.Issue{}, "", false
	}
	return issue(sevUnresolved, MsgUnresolved, location,
		fmt.Sprintf("unresolved reference %q (target not found in the validated set)", ref)), ref, true
}

// BundleNotRESTfulRef returns the reference a ref:bundle-not-restful finding is
// about, read back from the message this package wrote. The caller uses it to
// drop the finding where the validator reports the same reference itself.
func BundleNotRESTfulRef(iss validator.Issue) (string, bool) {
	if iss.MessageID != MsgBundleNotRESTful {
		return "", false
	}
	rest, ok := strings.CutPrefix(iss.Message, "reference ")
	if !ok {
		return "", false
	}
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	ref, err := strconv.Unquote(quoted)
	return ref, err == nil && ref != ""
}

func bundleNotRESTfulMessage(ref, target, fullURL string) string {
	msg := fmt.Sprintf("reference %q matches a Bundle entry by type and id, but a relative reference only resolves in a Bundle when the entry that contains it has a RESTful fullUrl; this entry has the fullUrl %q, which is not a RESTful URL", ref, fullURL)
	if target != "" {
		msg += fmt.Sprintf(". Reference the entry by its fullUrl, %q", target)
	}
	return msg
}

func issue(sev, msgID, location, msg string) validator.Issue {
	return validator.Issue{Severity: sev, Message: msg, Location: location, MessageID: msgID}
}

func isAbsoluteURL(ref string) bool {
	return strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://")
}

// stripHistory removes a trailing /_history/<version> segment.
func stripHistory(s string) string {
	if i := strings.Index(s, "/_history/"); i >= 0 {
		return s[:i]
	}
	return s
}

// relativeTypeID extracts "Type/id" from a relative reference, or reports false
// when ref is not a recognisable Type/id literal.
func relativeTypeID(ref string) (string, bool) {
	ref = stripHistory(ref)
	parts := strings.Split(ref, "/")
	if len(parts) < 2 {
		return "", false
	}
	rt, id := parts[0], parts[1]
	if !resourceTypeRe.MatchString(rt) || id == "" {
		return "", false
	}
	return rt + "/" + id, true
}

// trailingTypeID extracts the trailing "Type/id" from an absolute URL, or reports
// false when the URL does not end in a resource-type/id pair.
func trailingTypeID(u string) (string, bool) {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	u = stripHistory(u)
	parts := strings.Split(strings.TrimRight(u, "/"), "/")
	if len(parts) < 2 {
		return "", false
	}
	rt, id := parts[len(parts)-2], parts[len(parts)-1]
	if !resourceTypeRe.MatchString(rt) || id == "" {
		return "", false
	}
	return rt + "/" + id, true
}

// joinPath appends a field to a JSON-ish path.
func joinPath(base, field string) string {
	if base == "" {
		return field
	}
	return base + "." + field
}
