package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	plugin "github.com/Paca-AI/plugin-sdk-go"
	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	pluginID = "com.paca.bitbucket"
	host     = "bitbucket.org"
	apiBase  = "https://api.bitbucket.org/2.0"

	maxErrorMessage = 200
	// maxPages bounds every "read all pages" loop.
	maxPages = 20
)

// fetch is the outbound HTTP call; a variable so tests can stub Bitbucket.
var fetch = plugin.Fetch

// bbAPI is one authenticated view of the Bitbucket Cloud REST API 2.0. An
// Atlassian API token authenticates with Basic auth and the account e-mail; a
// repository, project or workspace access token is a bearer token.
type bbAPI struct {
	email string
	token string
}

type response struct {
	status  int
	body    string
	headers map[string]string
}

// request performs a call; target is a path below the API root or a full URL
// below it (a pagination "next" link). Every failure is a *gp.Error.
func (a *bbAPI) request(method, target string, body any, headers map[string]string) (response, error) {
	full := target
	if strings.HasPrefix(target, "/") {
		full = apiBase + target
	}
	// The token must never follow a link that leaves the API.
	if !strings.HasPrefix(full, apiBase+"/") {
		return response{}, gp.Errorf(gp.CodeValidation, "invalid cursor")
	}
	h := map[string]string{"Accept": "application/json"}
	if a.email != "" {
		h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(a.email+":"+a.token))
	} else {
		h["Authorization"] = "Bearer " + a.token
	}
	for k, v := range headers {
		h[k] = v
	}
	payload := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return response{}, gp.Errorf(gp.CodeInternal, "could not encode request")
		}
		payload = string(b)
		h["Content-Type"] = "application/json"
	}
	resp, err := fetch(method, full, h, payload)
	if err != nil {
		return response{}, gp.Errorf(gp.CodeTransient, "Bitbucket is unreachable or its answer was too large")
	}
	out := response{status: resp.Status, body: resp.Body, headers: resp.Headers}
	if resp.Status >= 400 {
		return out, mapError(resp.Status, resp.Body, resp.Headers)
	}
	return out, nil
}

func (a *bbAPI) get(target string, out any) error {
	return a.send("GET", target, nil, out)
}

func (a *bbAPI) send(method, target string, body, out any) error {
	resp, err := a.request(method, target, body, nil)
	if err != nil {
		return err
	}
	if out == nil || strings.TrimSpace(resp.body) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(resp.body), out); err != nil {
		return gp.Errorf(gp.CodeInternal, "Bitbucket returned an unreadable response")
	}
	return nil
}

// bbPage is Bitbucket's paginated envelope.
type bbPage[T any] struct {
	Values []T    `json:"values"`
	Next   string `json:"next"`
}

// allPages follows "next" links up to maxPages.
func allPages[T any](a *bbAPI, target string) ([]T, error) {
	var out []T
	for i := 0; i < maxPages && target != ""; i++ {
		var p bbPage[T]
		if err := a.get(target, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Values...)
		target = p.Next
	}
	return out, nil
}

// cursorURL accepts a cursor only when it is a next link of the same listing.
func cursorURL(cursor, prefix string) (string, error) {
	u, err := url.Parse(cursor)
	dotdot := err == nil && slices.Contains(strings.Split(u.Path, "/"), "..")
	if err != nil || dotdot || !strings.HasPrefix(strings.ToLower(cursor), strings.ToLower(apiBase+prefix)) {
		return "", gp.Errorf(gp.CodeValidation, "invalid cursor")
	}
	return cursor, nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorMessage {
		cut, _ := cutHead(s, maxErrorMessage)
		return cut + "…"
	}
	return s
}

// cutHead keeps at most max bytes from the start, never splitting a rune.
func cutHead(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max], true
}

// cutTail keeps at most max bytes from the end, never splitting a rune.
func cutTail(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	i := len(s) - max
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:], true
}

// errorMessage reads {"error":{"message":…}}.
func errorMessage(body string) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &e) != nil {
		return ""
	}
	return e.Error.Message
}

func mapError(status int, body string, headers map[string]string) error {
	msg := clip(errorMessage(body))
	if msg == "" {
		msg = fmt.Sprintf("Bitbucket answered HTTP %d", status)
	}
	switch {
	case status == 429:
		e := gp.Errorf(gp.CodeRateLimited, "Bitbucket is rate limiting this identity")
		e.RetryAfterSeconds = retryAfter(headers)
		return e
	case status == 401:
		return gp.Errorf(gp.CodeForbidden, "Bitbucket rejected the identity's token")
	case status == 402 || status == 403:
		return gp.Errorf(gp.CodeForbidden, "%s", msg)
	case status == 404 || status == 410:
		return gp.Errorf(gp.CodeNotFound, "%s", msg)
	case status == 409:
		return gp.Errorf(gp.CodeConflict, "%s", msg)
	case status == 400 || status == 422:
		if strings.Contains(strings.ToLower(msg), "already exists") {
			return gp.Errorf(gp.CodeConflict, "%s", msg)
		}
		return gp.Errorf(gp.CodeValidation, "%s", msg)
	case status >= 500:
		// Includes Bitbucket's 555 "operation timed out".
		return gp.Errorf(gp.CodeTransient, "Bitbucket is temporarily unavailable")
	}
	return gp.Errorf(gp.CodeInternal, "%s", msg)
}

func headerOf(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func retryAfter(h map[string]string) int {
	if n, err := strconv.Atoi(headerOf(h, "retry-after")); err == nil && n > 0 {
		return n
	}
	if n, err := strconv.ParseInt(headerOf(h, "x-ratelimit-reset"), 10, 64); err == nil {
		if d := int(time.Until(time.Unix(n, 0)).Seconds()); d > 0 {
			return d
		}
	}
	return 0
}

// segmentOK reports whether s is a valid workspace or repository slug.
func segmentOK(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}

// splitFullPath validates "workspace/repository".
func splitFullPath(p string) (workspace, slug string, ok bool) {
	workspace, slug, ok = strings.Cut(strings.Trim(p, "/"), "/")
	if !ok || !segmentOK(workspace) || !segmentOK(slug) {
		return "", "", false
	}
	return workspace, slug, true
}

func repoPathOf(fullPath string) (string, error) {
	ws, slug, ok := splitFullPath(fullPath)
	if !ok {
		return "", gp.Errorf(gp.CodeValidation, "repository must be workspace/repository")
	}
	return "/repositories/" + ws + "/" + slug, nil
}

// escapePath escapes each segment of a slash-separated path or branch name.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// quoteQ quotes a value for Bitbucket's q= filter language.
func quoteQ(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// number validates a pull request number.
func number(n string) (string, error) {
	if v, err := strconv.ParseInt(n, 10, 64); err != nil || v <= 0 || strconv.FormatInt(v, 10) != n {
		return "", gp.Errorf(gp.CodeNotFound, "no pull request %q", clip(n))
	}
	return n, nil
}
