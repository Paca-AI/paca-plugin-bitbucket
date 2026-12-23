package main

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

// The fake Bitbucket Cloud implements the REST calls the provider makes, shaped
// after Atlassian's published OpenAPI document. It is not Bitbucket: query
// filters, redirects and token scopes are only approximated.

const (
	fakeAccessToken = "ATCTT-access-token-secret"
	fakeReadToken   = "ATCTT-read-token-secret"
	fakeNewToken    = "ATCTT-new-token-secret"
	fakeAPIToken    = "ATATT-api-token-secret"
	fakeEmail       = "dev@example.com"
	fakeSecret      = "webhook-secret-0123456789"
	fakeHead        = "abc123def456"
	fakeHeadFull    = "abc123def4567890abc123def4567890abc12345"
	fakeMainSHA     = "1111111111111111111111111111111111111111"

	botID    = "557058:bot"
	writerID = "557058:writer"
	readerID = "557058:reader"
	adminID  = "557058:admin"
)

type fakeBB struct {
	mu       sync.Mutex
	repos    []string // full names
	public   map[string]bool
	prs      map[int]map[string]any
	comments map[int][]map[string]any
	branches map[string]string
	statuses map[string]map[string]any // key → status, all on fakeHead
	hooks    map[string]map[string]any
	calls    []string // "METHOD path"
	seq      int
	// forbid answers 403 for paths containing any of these.
	forbid []string
}

func account(id, nick string) map[string]any {
	return map[string]any{"type": "user", "account_id": id, "uuid": "{uuid-" + nick + "}", "nickname": nick, "display_name": nick}
}

func endpoint(repo, branch, sha string) map[string]any {
	return map[string]any{"branch": map[string]any{"name": branch}, "commit": map[string]any{"hash": sha}, "repository": map[string]any{"full_name": repo}}
}

func fakePR(id int, branch, sha string) map[string]any {
	return map[string]any{
		"id": id, "title": "Add login", "description": "Adds login", "state": "OPEN", "draft": false,
		"author": account(writerID, "writer"), "source": endpoint("acme/web", branch, sha), "destination": endpoint("acme/web", "main", "111111111111"),
		"reviewers": []any{}, "participants": []any{}, "updated_on": "2026-12-01T10:00:00.000000+00:00",
	}
}

func comment_(id int, user map[string]any, raw string) map[string]any {
	return map[string]any{"id": id, "content": map[string]any{"raw": raw}, "user": user, "created_on": "2026-12-01T10:00:00+00:00",
		"links": map[string]any{"html": map[string]any{"href": "https://bitbucket.org/acme/web/pull-requests/1#comment-" + strconv.Itoa(id)}}}
}

func newFakeBB(t *testing.T) *fakeBB {
	t.Helper()
	inline := comment_(101, account(writerID, "writer"), "rename this")
	inline["inline"] = map[string]any{"path": "src/main.go", "to": 3}
	reply := comment_(102, account(readerID, "reader"), "agreed")
	reply["parent"] = map[string]any{"id": 101}
	general := comment_(103, account(writerID, "writer"), "nice work")
	g := &fakeBB{
		repos:    []string{"acme/api", "acme/platform-infra", "acme/web"},
		public:   map[string]bool{},
		prs:      map[int]map[string]any{1: fakePR(1, "feat/PACA-12-login", fakeHead)},
		comments: map[int][]map[string]any{1: {inline, reply, general}},
		branches: map[string]string{"main": fakeMainSHA, "feat/new": fakeMainSHA, "draft-branch": fakeMainSHA, "feat/PACA-12-login": fakeHeadFull},
		statuses: map[string]map[string]any{
			"build-1": {"key": "build-1", "name": "Pipeline #7", "state": "FAILED", "description": "tests failed", "url": "https://bitbucket.org/acme/web/pipelines/results/7"},
			"sonar":   {"key": "sonar", "name": "Sonar", "state": "SUCCESSFUL", "url": "https://sonar.example/1"},
			"paca-x":  {"key": "paca-x", "name": "Paca / dev", "state": "FAILED", "url": "https://paca.test"},
		},
		hooks: map[string]map[string]any{},
		seq:   1000,
	}
	old := fetch
	fetch = g.fetch
	t.Cleanup(func() { fetch = old })
	return g
}

func ok(status int, v any) (*plugin.FetchResponse, error) {
	b, _ := json.Marshal(v)
	return &plugin.FetchResponse{Status: status, Body: string(b), Headers: map[string]string{}}, nil
}

func text(status int, s string) (*plugin.FetchResponse, error) {
	return &plugin.FetchResponse{Status: status, Body: s, Headers: map[string]string{}}, nil
}

func fail(status int, msg string) (*plugin.FetchResponse, error) {
	return ok(status, map[string]any{"type": "error", "error": map[string]any{"message": msg}})
}

func page(items []any, path string, q url.Values) (*plugin.FetchResponse, error) {
	per, _ := strconv.Atoi(q.Get("pagelen"))
	if per <= 0 {
		per = 10
	}
	n, _ := strconv.Atoi(q.Get("page"))
	if n <= 0 {
		n = 1
	}
	from, to := min((n-1)*per, len(items)), min(n*per, len(items))
	out := map[string]any{"values": items[from:to]}
	if to < len(items) {
		next := url.Values{}
		for k, v := range q {
			next[k] = v
		}
		next.Set("page", strconv.Itoa(n+1))
		out["next"] = apiBase + path + "?" + next.Encode()
	}
	return ok(200, out)
}

var quoted = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

func quotedValues(q string) []string {
	var out []string
	for _, m := range quoted.FindAllStringSubmatch(q, -1) {
		out = append(out, m[1])
	}
	return out
}

func (g *fakeBB) repoJSON(full string) map[string]any {
	return map[string]any{"uuid": "{repo-" + full + "}", "full_name": full, "is_private": !g.public[full], "mainbranch": map[string]any{"name": "main"}}
}

const fakeDiff = "diff --git a/src/main.go b/src/main.go\n--- a/src/main.go\n+++ b/src/main.go\n@@ -1 +1 @@\n-package old\n+package main\n" +
	"diff --git a/src/util.go b/src/util.go\n--- a/src/util.go\n+++ b/src/util.go\n@@ -1 +1 @@\n-a\n+b\n" +
	"diff --git a/docs/old.md b/docs/guide.md\nsimilarity index 90%\nrename from docs/old.md\nrename to docs/guide.md\n"

func (g *fakeBB) fetch(method, raw string, headers map[string]string, body string) (*plugin.FetchResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	u, err := url.Parse(raw)
	if err != nil || u.Host != "api.bitbucket.org" {
		return fail(404, "unknown host")
	}
	path, q := strings.TrimPrefix(u.EscapedPath(), "/2.0"), u.Query()
	g.calls = append(g.calls, method+" "+path)
	auth := headers["Authorization"]
	access := auth == "Bearer "+fakeAccessToken || auth == "Bearer "+fakeNewToken || auth == "Bearer "+fakeReadToken
	api := auth == "Basic "+base64.StdEncoding.EncodeToString([]byte(fakeEmail+":"+fakeAPIToken))
	if !access && !api {
		return fail(401, "Token is invalid")
	}
	for _, f := range g.forbid {
		if strings.Contains(path, f) {
			return fail(403, "Your credentials lack one or more required privilege scopes.")
		}
	}
	var in map[string]any
	if body != "" {
		_ = json.Unmarshal([]byte(body), &in)
	}
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i := range seg {
		seg[i], _ = url.PathUnescape(seg[i])
	}
	switch {
	case path == "/user":
		if access {
			return fail(403, "This API is not accessible with this token")
		}
		return ok(200, account(botID, "Paca Bot"))
	case path == "/user/workspaces":
		return page([]any{map[string]any{"workspace": map[string]any{"slug": "empty"}}, map[string]any{"workspace": map[string]any{"slug": "acme"}}}, path, q)
	case seg[0] == "workspaces" && len(seg) == 3 && seg[2] == "codesearch":
		return ok(200, map[string]any{"matched_files": []any{map[string]any{"path": "src/main.go",
			"matched_chunks": []any{map[string]any{"source_code": "package main", "matched_line_numbers": []int{1}}}}}})
	case seg[0] == "workspaces" && len(seg) == 5 && seg[2] == "permissions":
		rows := []any{}
		for id, perm := range map[string]string{botID: "admin", writerID: "write", readerID: "read", adminID: "admin"} {
			// The filter is ignored on purpose: the provider must match itself.
			rows = append(rows, map[string]any{"permission": perm, "user": account(id, id)})
		}
		return page(rows, path, q)
	case seg[0] == "repositories" && len(seg) == 2:
		if seg[1] == "empty" {
			return page([]any{}, path, q)
		}
		if seg[1] != "acme" {
			return fail(404, "No workspace with identifier "+seg[1])
		}
		items := []any{}
		for _, r := range g.repos {
			v := quotedValues(q.Get("q"))
			if len(v) == 1 && strings.HasPrefix(q.Get("q"), "name ~") && !strings.Contains(r, v[0]) {
				continue
			}
			if len(v) == 1 && strings.HasPrefix(q.Get("q"), "full_name") && r != v[0] {
				continue
			}
			if q.Get("role") == "contributor" && g.public[r] && r != "acme/web" {
				continue
			}
			items = append(items, g.repoJSON(r))
		}
		return page(items, path, q)
	case seg[0] != "repositories" || len(seg) < 3:
		return fail(404, "no such endpoint")
	}
	full := seg[1] + "/" + seg[2]
	found := false
	for _, r := range g.repos {
		found = found || r == full
	}
	if !found {
		return fail(404, "Repository "+full+" not found")
	}
	rest := seg[3:]
	base := "/repositories/" + full
	if len(rest) == 0 {
		return ok(200, g.repoJSON(full))
	}
	switch rest[0] {
	case "pullrequests":
		return g.pullRequests(method, base, rest[1:], q, in)
	case "diffstat":
		return page(diffstats(), path, q)
	case "commit":
		return g.commit(method, path, rest[1:], q, in)
	case "refs":
		name := strings.Join(rest[2:], "/")
		if method == "POST" {
			name, _ = in["name"].(string)
			hash := in["target"].(map[string]any)["hash"].(string)
			g.branches[name] = hash
			return ok(201, map[string]any{"name": name, "target": map[string]any{"hash": hash}})
		}
		sha, exists := g.branches[name]
		if !exists {
			return fail(404, "Branch not found")
		}
		return ok(200, map[string]any{"name": name, "target": map[string]any{"hash": sha}})
	case "src":
		file := strings.Join(rest[2:], "/")
		content, exists := map[string]string{"README.md": "# web\nhello\n", "logo.png": "\x89PNG\x00", "src/a.go": "package a"}[file]
		if !exists {
			if file == "src" && q.Get("format") == "meta" {
				return ok(200, map[string]any{"type": "commit_directory"})
			}
			return fail(404, "No such file or directory")
		}
		if q.Get("format") == "meta" {
			return ok(200, map[string]any{"type": "commit_file"})
		}
		return text(200, content)
	case "pipelines":
		switch {
		case len(rest) == 1:
			// Real Bitbucket only matches full commit hashes here.
			if q.Get("target.commit.hash") != fakeHeadFull {
				return ok(200, map[string]any{"values": []any{}})
			}
			return ok(200, map[string]any{"values": []any{map[string]any{"uuid": "{run-7}", "build_number": 7}}})
		case len(rest) == 3:
			return ok(200, map[string]any{"values": []any{
				map[string]any{"uuid": "{s1}", "state": map[string]any{"result": map[string]any{"name": "SUCCESSFUL"}}},
				map[string]any{"uuid": "{s2}", "state": map[string]any{"result": map[string]any{"name": "FAILED"}}},
			}})
		case len(rest) == 5 && rest[3] == "{s2}":
			return text(206, "go test ./...\n--- FAIL: TestLogin\nexit status 1\n")
		}
		return fail(404, "no log")
	case "branch-restrictions":
		return ok(200, map[string]any{"values": []any{
			map[string]any{"kind": "require_approvals_to_merge", "branch_match_kind": "glob", "pattern": "main"},
			map[string]any{"kind": "force", "branch_match_kind": "glob", "pattern": "main"},
			map[string]any{"kind": "require_passing_builds_to_merge", "branch_match_kind": "branching_model", "branch_type": "release"},
		}})
	case "branching-model":
		return ok(200, map[string]any{"branch_types": []any{map[string]any{"kind": "release", "prefix": "release/"}}})
	case "hooks":
		switch method {
		case "GET":
			items := []any{}
			for _, h := range g.hooks {
				items = append(items, h)
			}
			return page(items, path, q)
		case "POST":
			g.seq++
			id := "{hook-" + strconv.Itoa(g.seq) + "}"
			in["uuid"] = id
			g.hooks[id] = in
			return ok(201, in)
		}
		if _, exists := g.hooks[rest[1]]; !exists {
			return fail(404, "no hook")
		}
		if method == "DELETE" {
			delete(g.hooks, rest[1])
			return text(204, "")
		}
		in["uuid"] = rest[1]
		g.hooks[rest[1]] = in
		return ok(200, in)
	}
	return fail(404, "no such endpoint")
}

func diffstats() []any {
	f := func(p string) map[string]any { return map[string]any{"path": p} }
	return []any{
		map[string]any{"status": "modified", "lines_added": 1, "lines_removed": 1, "old": f("src/main.go"), "new": f("src/main.go")},
		map[string]any{"status": "modified", "lines_added": 1, "lines_removed": 1, "old": f("src/util.go"), "new": f("src/util.go")},
		map[string]any{"status": "renamed", "old": f("docs/old.md"), "new": f("docs/guide.md")},
	}
}

func (g *fakeBB) commit(method, path string, rest []string, q url.Values, in map[string]any) (*plugin.FetchResponse, error) {
	switch {
	case len(rest) == 1 && method == "GET" && strings.HasPrefix(fakeHeadFull, rest[0]):
		return ok(200, map[string]any{"hash": fakeHeadFull})
	case len(rest) == 2 && rest[1] == "statuses":
		if !strings.HasPrefix(fakeHeadFull, rest[0]) {
			return page([]any{}, path, q)
		}
		items := []any{}
		for _, k := range []string{"build-1", "paca-x", "sonar"} {
			items = append(items, g.statuses[k])
		}
		return page(items, path, q)
	case len(rest) == 3 && method == "POST":
		g.statuses[in["key"].(string)] = in
		return ok(201, in)
	case len(rest) == 4:
		s, exists := g.statuses[rest[3]]
		if !exists {
			return fail(404, "no status")
		}
		return ok(200, s)
	case len(rest) == 2 && rest[1] == "pullrequests":
		return ok(200, map[string]any{"values": []any{map[string]any{"id": 1}}})
	}
	return fail(404, "no such endpoint")
}

func (g *fakeBB) pullRequests(method, base string, rest []string, q url.Values, in map[string]any) (*plugin.FetchResponse, error) {
	if len(rest) == 0 {
		if method == "GET" {
			items := []any{}
			for _, m := range g.prs {
				branch := m["source"].(map[string]any)["branch"].(map[string]any)["name"]
				if v := quotedValues(q.Get("q")); m["state"] == "OPEN" && (len(v) == 0 || v[0] == branch) {
					items = append(items, m)
				}
			}
			return page(items, base+"/pullrequests", q)
		}
		head := in["source"].(map[string]any)["branch"].(map[string]any)["name"].(string)
		if _, exists := g.branches[head]; !exists {
			return fail(400, "source.branch.name: branch not found")
		}
		g.seq++
		m := fakePR(g.seq, head, g.branches[head][:12])
		m["title"], m["draft"], m["author"] = in["title"], in["draft"], account(botID, "bot")
		g.prs[g.seq] = m
		return ok(201, m)
	}
	id, _ := strconv.Atoi(rest[0])
	m, exists := g.prs[id]
	if !exists {
		return fail(404, "Pull request not found")
	}
	prBase := base + "/pullrequests/" + rest[0]
	if len(rest) == 1 {
		if method == "PUT" {
			if in["title"] == nil {
				return fail(400, "title: required")
			}
			for k, v := range in {
				m[k] = v
			}
		}
		return ok(200, m)
	}
	switch rest[1] {
	case "diff":
		return text(200, fakeDiff)
	case "diffstat":
		// Bitbucket redirects to the repository diffstat, whose next links
		// point there.
		return page(diffstats(), base+"/diffstat/acme/web:"+fakeHead, url.Values{"pagelen": {"2"}})
	case "approve", "request-changes":
		return ok(200, map[string]any{})
	case "decline":
		m["state"] = "DECLINED"
		return ok(200, m)
	case "merge":
		m["state"], m["merge_commit"] = "MERGED", map[string]any{"hash": "feedfacefeed"}
		return ok(200, m)
	case "comments":
		list := g.comments[id]
		if len(rest) == 2 {
			if method == "GET" {
				items := []any{}
				for _, c := range list {
					items = append(items, c)
				}
				return page(items, prBase+"/comments", q)
			}
			g.seq++
			c := comment_(g.seq, account(botID, "bot"), in["content"].(map[string]any)["raw"].(string))
			for _, k := range []string{"parent", "inline"} {
				if in[k] != nil {
					c[k] = in[k]
				}
			}
			g.comments[id] = append(list, c)
			return ok(201, c)
		}
		for _, c := range list {
			if toInt(c["id"]) != rest[2] {
				continue
			}
			if len(rest) == 4 {
				if c["parent"] != nil {
					return fail(403, "not a top-level comment")
				}
				if method == "DELETE" {
					delete(c, "resolution")
					return text(204, "")
				}
				c["resolution"] = map[string]any{"type": "comment_resolution"}
				return ok(200, c["resolution"])
			}
			return ok(200, c)
		}
		return fail(404, "Comment not found")
	}
	return fail(404, "no such endpoint")
}

func toInt(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
