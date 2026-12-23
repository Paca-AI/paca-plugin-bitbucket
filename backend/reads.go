package main

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	defaultDiffBytes = 500_000
	defaultFileBytes = 500_000
	defaultLogBytes  = 100_000
	// statusKeyPrefix marks the build statuses Paca itself writes: they are not
	// CI results, and reading them as such would let a failed run start another.
	statusKeyPrefix = "paca-"
)

// shortSHA is the 12-character form Bitbucket uses in pull request payloads.
// Every commit hash of a pull request or check is reported in it, so that core
// can compare them.
func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

type bbEndpoint struct {
	Branch struct {
		Name string `json:"name"`
	} `json:"branch"`
	Commit struct {
		Hash string `json:"hash"`
	} `json:"commit"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type bbParticipant struct {
	User           bbAccount `json:"user"`
	Role           string    `json:"role"`
	State          string    `json:"state"` // approved | changes_requested | null
	ParticipatedOn string    `json:"participated_on"`
}

type bbPR struct {
	ID           int64           `json:"id"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	State        string          `json:"state"` // OPEN | MERGED | DECLINED | SUPERSEDED
	Draft        bool            `json:"draft"`
	Author       bbAccount       `json:"author"`
	Source       bbEndpoint      `json:"source"`
	Destination  bbEndpoint      `json:"destination"`
	Reviewers    []bbAccount     `json:"reviewers"`
	Participants []bbParticipant `json:"participants"`
	UpdatedOn    string          `json:"updated_on"`
	MergeCommit  *struct {
		Hash string `json:"hash"`
	} `json:"merge_commit"`
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func branchOf(e bbEndpoint, target string) gp.Branch {
	return gp.Branch{
		Ref: e.Branch.Name, SHA: shortSHA(e.Commit.Hash), Repo: e.Repository.FullName,
		FromFork: !strings.EqualFold(e.Repository.FullName, target),
	}
}

func (m bbPR) toCR(fullPath string) gp.ChangeRequest {
	cr := gp.ChangeRequest{
		Number: strconv.FormatInt(m.ID, 10), Title: m.Title, Body: m.Description, Draft: m.Draft,
		Head: branchOf(m.Source, fullPath), Base: branchOf(m.Destination, fullPath),
		Author: m.Author.login(), URL: webURL(fullPath, "/pull-requests/"+strconv.FormatInt(m.ID, 10)),
		UpdatedAt: parseTime(m.UpdatedOn), State: gp.CRClosed,
	}
	switch m.State {
	case "OPEN":
		cr.State = gp.CROpen
	case "MERGED":
		cr.State = gp.CRMerged
	}
	for _, r := range m.Reviewers {
		cr.Reviewers = append(cr.Reviewers, r.login())
	}
	return cr
}

// pr loads one pull request.
func (p *bbProvider) pr(t gp.Target, num string) (identityRecord, string, bbPR, error) {
	n, err := number(num)
	if err != nil {
		return identityRecord{}, "", bbPR{}, err
	}
	rec, repo, err := p.target(t)
	if err != nil {
		return identityRecord{}, "", bbPR{}, err
	}
	path := repo + "/pullrequests/" + n
	var m bbPR
	err = rec.api().get(path, &m)
	return rec, path, m, err
}

// GetChangeRequest implements gp.Provider.
func (p *bbProvider) GetChangeRequest(_ context.Context, req gp.CRRequest) (gp.ChangeRequest, error) {
	_, _, m, err := p.pr(req.Target, req.Number)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	return m.toCR(req.Target.Repo.FullPath), nil
}

// ListReviews implements gp.ReviewLister. Bitbucket has no review objects: a
// review is a participant's approval or change request, with no body.
func (p *bbProvider) ListReviews(_ context.Context, req gp.PagedCRRequest) (gp.ReviewPage, error) {
	_, _, m, err := p.pr(req.Target, req.Number)
	if err != nil {
		return gp.ReviewPage{}, err
	}
	out := gp.ReviewPage{Items: []gp.Review{}}
	for _, x := range m.Participants {
		if x.State != "approved" && x.State != "changes_requested" {
			continue
		}
		out.Items = append(out.Items, gp.Review{
			ID: x.User.login(), Author: x.User.login(), AuthorKind: x.User.kind(), State: x.State,
			URL: webURL(req.Target.Repo.FullPath, "/pull-requests/"+req.Number), SubmittedAt: parseTime(x.ParticipatedOn),
		})
	}
	return out, nil
}

// ── diff ─────────────────────────────────────────────────────────────────────

type bbDiffstat struct {
	Status  string `json:"status"`
	Added   int    `json:"lines_added"`
	Removed int    `json:"lines_removed"`
	Old     *struct {
		Path string `json:"path"`
	} `json:"old"`
	New *struct {
		Path string `json:"path"`
	} `json:"new"`
}

func (d bbDiffstat) file() gp.ChangedFile {
	f := gp.ChangedFile{Status: d.Status, Additions: d.Added, Deletions: d.Removed}
	if d.New != nil {
		f.Path = d.New.Path
	}
	if d.Old != nil && f.Path == "" {
		f.Path = d.Old.Path
	}
	if d.Old != nil && d.Old.Path != f.Path {
		f.OldPath = d.Old.Path
	}
	switch f.Status {
	case "added", "modified", "removed", "renamed":
	default:
		f.Status = "modified" // e.g. "merge conflict"
	}
	return f
}

// ListChangedFiles implements gp.Provider.
func (p *bbProvider) ListChangedFiles(_ context.Context, req gp.PagedCRRequest) (gp.ChangedFilePage, error) {
	n, err := number(req.Number)
	if err != nil {
		return gp.ChangedFilePage{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.ChangedFilePage{}, err
	}
	// The pull request's diffstat redirects to the repository's; its next links
	// point there.
	target := repo + "/pullrequests/" + n + "/diffstat?pagelen=100"
	if req.Cursor != "" {
		if target, err = cursorURL(req.Cursor, repo+"/diffstat/"); err != nil {
			return gp.ChangedFilePage{}, err
		}
	}
	var page bbPage[bbDiffstat]
	if err := rec.api().get(target, &page); err != nil {
		return gp.ChangedFilePage{}, err
	}
	out := gp.ChangedFilePage{Items: []gp.ChangedFile{}, NextCursor: page.Next}
	for _, d := range page.Values {
		out.Items = append(out.Items, d.file())
	}
	return out, nil
}

// fileDiff cuts one file's section out of a unified diff.
func fileDiff(diff, file string) (string, bool) {
	sections := strings.Split("\n"+diff, "\ndiff --git ")
	for _, s := range sections[1:] {
		head, _, _ := strings.Cut(s, "\n")
		if strings.HasSuffix(head, " b/"+file) || strings.HasSuffix(head, ` "b/`+file+`"`) || strings.HasPrefix(head, "a/"+file+" ") {
			return "diff --git " + strings.TrimSuffix(s, "\n") + "\n", true
		}
	}
	return "", false
}

// GetDiff implements gp.Provider.
func (p *bbProvider) GetDiff(_ context.Context, req gp.DiffRequest) (gp.Diff, error) {
	n, err := number(req.Number)
	if err != nil {
		return gp.Diff{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.Diff{}, err
	}
	resp, err := rec.api().request("GET", repo+"/pullrequests/"+n+"/diff", nil, map[string]string{"Accept": "*/*"})
	if err != nil {
		return gp.Diff{}, err
	}
	text := strings.ToValidUTF8(resp.body, "\uFFFD")
	if req.Path != "" {
		var ok bool
		if text, ok = fileDiff(text, req.Path); !ok {
			return gp.Diff{}, gp.Errorf(gp.CodeNotFound, "the pull request does not change %s", clip(req.Path))
		}
	}
	limit := req.MaxBytes
	if limit <= 0 {
		limit = defaultDiffBytes
	}
	cut, truncated := cutHead(text, limit)
	return gp.Diff{Text: cut, Truncated: truncated}, nil
}

// ── comments and threads ─────────────────────────────────────────────────────

type bbComment struct {
	ID      int64 `json:"id"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User   bbAccount `json:"user"`
	Parent *struct {
		ID int64 `json:"id"`
	} `json:"parent"`
	Inline *struct {
		Path     string `json:"path"`
		From     *int   `json:"from"`
		To       *int   `json:"to"`
		Outdated bool   `json:"outdated"`
	} `json:"inline"`
	Resolution *json.RawMessage `json:"resolution"`
	Deleted    bool             `json:"deleted"`
	Pending    bool             `json:"pending"`
	CreatedOn  string           `json:"created_on"`
	Links      struct {
		HTML struct {
			Href string `json:"href"`
		} `json:"html"`
	} `json:"links"`
}

func (c bbComment) toComment() gp.Comment {
	return gp.Comment{
		ID: strconv.FormatInt(c.ID, 10), Author: c.User.login(), AuthorKind: c.User.kind(),
		Body: c.Content.Raw, URL: c.Links.HTML.Href, CreatedAt: parseTime(c.CreatedOn),
	}
}

func (c bbComment) line() int {
	switch {
	case c.Inline == nil:
		return 0
	case c.Inline.To != nil:
		return *c.Inline.To
	case c.Inline.From != nil:
		return *c.Inline.From
	}
	return 0
}

// threadsOf groups comments by their root. A thread is an inline comment or any
// comment that has replies.
func threadsOf(all []bbComment) []gp.Thread {
	byID := map[int64]bbComment{}
	for _, c := range all {
		byID[c.ID] = c
	}
	rootOf := func(c bbComment) int64 {
		for i := 0; i < 100 && c.Parent != nil; i++ {
			parent, ok := byID[c.Parent.ID]
			if !ok {
				break
			}
			c = parent
		}
		return c.ID
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	members := map[int64][]gp.Comment{}
	replied := map[int64]bool{}
	for _, c := range all {
		root := rootOf(c)
		if root != c.ID {
			replied[root] = true
		}
		if !c.Deleted && !c.Pending {
			members[root] = append(members[root], c.toComment())
		}
	}
	out := []gp.Thread{}
	for _, c := range all {
		if rootOf(c) != c.ID || (c.Inline == nil && !replied[c.ID]) || len(members[c.ID]) == 0 {
			continue
		}
		t := gp.Thread{ID: strconv.FormatInt(c.ID, 10), Resolved: c.Resolution != nil, Comments: members[c.ID], Line: c.line()}
		if c.Inline != nil {
			t.Path, t.Outdated = c.Inline.Path, c.Inline.Outdated
		}
		out = append(out, t)
	}
	return out
}

// ListThreads implements gp.Provider. All comments are read to group them, so
// there is a single page.
func (p *bbProvider) ListThreads(_ context.Context, req gp.PagedCRRequest) (gp.ThreadPage, error) {
	n, err := number(req.Number)
	if err != nil {
		return gp.ThreadPage{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.ThreadPage{}, err
	}
	all, err := allPages[bbComment](rec.api(), repo+"/pullrequests/"+n+"/comments?pagelen=100")
	if err != nil {
		return gp.ThreadPage{}, err
	}
	return gp.ThreadPage{Items: threadsOf(all)}, nil
}

func noIssues() error {
	return gp.Errorf(gp.CodeUnsupported, "Bitbucket Cloud has no issue tracker")
}

// ListComments implements gp.Provider: the pull request's general comments.
// Inline comments are read through ListThreads.
func (p *bbProvider) ListComments(_ context.Context, req gp.ListCommentsRequest) (gp.CommentPage, error) {
	if req.Subject.Kind != gp.SubjectChangeRequest {
		return gp.CommentPage{}, noIssues()
	}
	n, err := number(req.Subject.Number)
	if err != nil {
		return gp.CommentPage{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.CommentPage{}, err
	}
	prefix := repo + "/pullrequests/" + n + "/comments?"
	target := prefix + "pagelen=100"
	if req.Cursor != "" {
		if target, err = cursorURL(req.Cursor, prefix); err != nil {
			return gp.CommentPage{}, err
		}
	}
	var page bbPage[bbComment]
	if err := rec.api().get(target, &page); err != nil {
		return gp.CommentPage{}, err
	}
	out := gp.CommentPage{Items: []gp.Comment{}, NextCursor: page.Next}
	for _, c := range page.Values {
		if c.Inline == nil && !c.Deleted && !c.Pending {
			out.Items = append(out.Items, c.toComment())
		}
	}
	return out, nil
}

// GetIssue implements gp.Provider: Atlassian removed the issue tracker.
func (p *bbProvider) GetIssue(_ context.Context, req gp.IssueRequest) (gp.Issue, error) {
	if _, _, err := p.target(req.Target); err != nil {
		return gp.Issue{}, err
	}
	return gp.Issue{}, noIssues()
}

// ── checks ───────────────────────────────────────────────────────────────────

type bbStatus struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	State       string `json:"state"` // INPROGRESS | SUCCESSFUL | FAILED | STOPPED
	Description string `json:"description"`
	URL         string `json:"url"`
	Refname     string `json:"refname"`
}

func (s bbStatus) name() string {
	if s.Name != "" {
		return s.Name
	}
	return s.Key
}

func checkState(s string) gp.CheckState {
	switch s {
	case "SUCCESSFUL":
		return gp.CheckSuccess
	case "FAILED":
		return gp.CheckFailure
	case "STOPPED":
		return gp.CheckCancelled
	}
	return gp.CheckPending
}

func validRef(ref string) bool {
	return ref != "" && !strings.Contains(ref, "..") && !strings.ContainsAny(ref, "?#% ")
}

// GetChecks implements gp.Provider: the commit's build statuses (Pipelines and
// external CI both report there), without Paca's own. A check id is
// "<sha>|<key>". Whether a check is required is not reported per status.
func (p *bbProvider) GetChecks(_ context.Context, req gp.ChecksRequest) ([]gp.Check, error) {
	if !validRef(req.Ref) {
		return nil, gp.Errorf(gp.CodeValidation, "a commit is required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return nil, err
	}
	statuses, err := allPages[bbStatus](rec.api(), repo+"/commit/"+url.PathEscape(req.Ref)+"/statuses?pagelen=100")
	if err != nil {
		return nil, err
	}
	out := []gp.Check{}
	for _, s := range statuses {
		if strings.HasPrefix(s.Key, statusKeyPrefix) {
			continue
		}
		out = append(out, gp.Check{
			ID: req.Ref + "|" + s.Key, Name: s.name(), State: checkState(s.State), URL: s.URL, Summary: s.Description,
		})
	}
	return out, nil
}

// pipelineNumber reads the build number from a Pipelines status URL.
func pipelineNumber(raw string) (int64, bool) {
	if !strings.Contains(raw, "/pipelines/") && !strings.Contains(raw, "pipelines/home") {
		return 0, false
	}
	i := strings.LastIndex(raw, "/results/")
	if i < 0 {
		return 0, false
	}
	seg, _, _ := strings.Cut(raw[i+len("/results/"):], "/")
	n, err := strconv.ParseInt(seg, 10, 64)
	return n, err == nil && n > 0
}

// pipelineLog is the log of the first failed step of the Pipelines run a status
// points at; empty when there is none.
func pipelineLog(api *bbAPI, repo, sha string, build int64, tail int) (string, error) {
	// Pull requests report 12-character hashes, but the pipeline search only
	// matches full ones.
	if len(sha) < 40 {
		var c struct {
			Hash string `json:"hash"`
		}
		if err := api.get(repo+"/commit/"+url.PathEscape(sha), &c); err != nil {
			return "", err
		}
		sha = c.Hash
	}
	q := url.Values{"target.commit.hash": {sha}, "sort": {"-created_on"}, "pagelen": {"100"}}
	var runs bbPage[struct {
		UUID        string `json:"uuid"`
		BuildNumber int64  `json:"build_number"`
	}]
	if err := api.get(repo+"/pipelines?"+q.Encode(), &runs); err != nil {
		return "", err
	}
	for _, run := range runs.Values {
		if run.BuildNumber != build {
			continue
		}
		base := repo + "/pipelines/" + url.PathEscape(run.UUID) + "/steps"
		steps, err := allPages[struct {
			UUID  string `json:"uuid"`
			State struct {
				Result struct {
					Name string `json:"name"`
				} `json:"result"`
			} `json:"state"`
		}](api, base+"?pagelen=100")
		if err != nil {
			return "", err
		}
		for _, s := range steps {
			if r := s.State.Result.Name; r != "FAILED" && r != "ERROR" {
				continue
			}
			// Only the end of the log is wanted; ask for no more than that.
			resp, err := api.request("GET", base+"/"+url.PathEscape(s.UUID)+"/log", nil,
				map[string]string{"Accept": "*/*", "Range": "bytes=-" + strconv.Itoa(tail+1)})
			if err != nil && resp.status != 416 { // 416: an empty log
				return "", err
			} else if err != nil {
				return "", nil
			}
			return resp.body, nil
		}
	}
	return "", nil
}

// GetCheckLogs implements gp.Provider. Pipelines runs have logs; for any other
// status the description and link are all Bitbucket holds.
func (p *bbProvider) GetCheckLogs(_ context.Context, req gp.CheckLogsRequest) (gp.Logs, error) {
	sha, key, ok := strings.Cut(req.CheckID, "|")
	if !ok || !validRef(sha) || key == "" || key == "." || key == ".." {
		return gp.Logs{}, gp.Errorf(gp.CodeNotFound, "no check %q", clip(req.CheckID))
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.Logs{}, err
	}
	api := rec.api()
	var s bbStatus
	if err := api.get(repo+"/commit/"+url.PathEscape(sha)+"/statuses/build/"+url.PathEscape(key), &s); err != nil {
		return gp.Logs{}, err
	}
	limit := req.TailBytes
	if limit <= 0 {
		limit = defaultLogBytes
	}
	text := ""
	if n, ok := pipelineNumber(s.URL); ok {
		if text, err = pipelineLog(api, repo, sha, n, limit); err != nil && gp.AsError(err).Code != gp.CodeNotFound {
			return gp.Logs{}, err
		}
	}
	if strings.TrimSpace(text) == "" {
		text = strings.TrimSpace(s.name() + ": " + s.State + "\n" + s.Description + "\n" + s.URL)
	}
	cut, truncated := cutTail(strings.ToValidUTF8(text, ""), limit)
	return gp.Logs{Text: cut, Truncated: truncated}, nil
}

// ── files, search, protection ────────────────────────────────────────────────

// commitOf resolves a branch name to its commit: the src endpoint cannot tell a
// branch with slashes from a path.
func commitOf(api *bbAPI, repo, ref string) (string, error) {
	if !strings.Contains(ref, "/") {
		return ref, nil
	}
	var b bbBranch
	if err := api.get(repo+"/refs/branches/"+escapePath(ref), &b); err != nil {
		return "", err
	}
	return b.Target.Hash, nil
}

// GetFile implements gp.FileReader. Text files only: the plugin host passes
// response bodies as text, so binary content would be corrupted and is refused.
func (p *bbProvider) GetFile(_ context.Context, req gp.FileRequest) (gp.File, error) {
	name := strings.Trim(req.Path, "/")
	if name == "" || path.Clean(name) != name || strings.HasPrefix(name, "..") {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "a file path is required")
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		ref = req.Target.Repo.DefaultBranch
	}
	if !validRef(ref) {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "a ref is required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.File{}, err
	}
	api := rec.api()
	sha, err := commitOf(api, repo, ref)
	if err != nil {
		return gp.File{}, err
	}
	src := repo + "/src/" + url.PathEscape(sha) + "/" + escapePath(name)
	var meta struct {
		Type       string          `json:"type"`
		Attributes json.RawMessage `json:"attributes"`
	}
	if err := api.get(src+"?format=meta", &meta); err != nil {
		return gp.File{}, err
	}
	if meta.Type != "commit_file" {
		return gp.File{}, gp.Errorf(gp.CodeNotFound, "%s is not a file", clip(name))
	}
	resp, err := api.request("GET", src, nil, map[string]string{"Accept": "*/*"})
	if err != nil {
		return gp.File{}, err
	}
	if strings.Contains(string(meta.Attributes), `"binary"`) || !utf8.ValidString(resp.body) || strings.ContainsRune(resp.body, 0) {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "%s is a binary file, which cannot be read through Paca", clip(name))
	}
	out := gp.File{Path: name, Content: []byte(resp.body)}
	limit := req.MaxBytes
	if limit <= 0 {
		limit = defaultFileBytes
	}
	if len(out.Content) > limit {
		out.Content, out.Truncated = out.Content[:limit], true
	}
	return out, nil
}

// SearchCode implements gp.CodeSearcher with the workspace search, narrowed to
// the repository. Bitbucket may refuse it to some token types (403).
func (p *bbProvider) SearchCode(_ context.Context, req gp.CodeSearchRequest) (gp.CodeHits, error) {
	if strings.TrimSpace(req.Query) == "" {
		return gp.CodeHits{}, gp.Errorf(gp.CodeValidation, "a query is required")
	}
	rec, _, err := p.target(req.Target)
	if err != nil {
		return gp.CodeHits{}, err
	}
	ws, slug, _ := splitFullPath(req.Target.Repo.FullPath)
	body := map[string]any{
		"query": map[string]any{
			"search_term": req.Query,
			"filters":     map[string]any{"attribute": "repository", "eq": slug},
		},
		"config": map[string]any{"max_results": 50},
	}
	var res struct {
		Files []struct {
			Path   string `json:"path"`
			Chunks []struct {
				Source  string `json:"source_code"`
				Matched []int  `json:"matched_line_numbers"`
			} `json:"matched_chunks"`
		} `json:"matched_files"`
	}
	if err := rec.api().send("POST", "/workspaces/"+ws+"/codesearch", body, &res); err != nil {
		return gp.CodeHits{}, err
	}
	out := gp.CodeHits{Items: []gp.CodeHit{}}
	for _, f := range res.Files {
		hit := gp.CodeHit{Path: f.Path}
		if len(f.Chunks) > 0 {
			hit.Snippet, _ = cutHead(f.Chunks[0].Source, 500)
			if len(f.Chunks[0].Matched) > 0 {
				hit.Line = f.Chunks[0].Matched[0]
			}
		}
		out.Items = append(out.Items, hit)
	}
	return out, nil
}

type bbRestriction struct {
	Kind      string `json:"kind"`
	MatchKind string `json:"branch_match_kind"`
	Pattern   string `json:"pattern"`
	Type      string `json:"branch_type"`
}

// globMatch matches a Bitbucket branch pattern, where * spans slashes.
func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

type branchingModel struct {
	Development *struct {
		Name string `json:"name"`
	} `json:"development"`
	Production *struct {
		Name string `json:"name"`
	} `json:"production"`
	Types []struct {
		Kind   string `json:"kind"`
		Prefix string `json:"prefix"`
	} `json:"branch_types"`
}

func (m branchingModel) matches(kind, branch string) bool {
	switch kind {
	case "development":
		return m.Development != nil && m.Development.Name == branch
	case "production":
		return m.Production != nil && m.Production.Name == branch
	}
	for _, t := range m.Types {
		if t.Kind == kind && t.Prefix != "" && strings.HasPrefix(branch, t.Prefix) {
			return true
		}
	}
	return false
}

// GetBranchProtection implements gp.Provider from the branch restrictions,
// which need admin rights on the repository.
func (p *bbProvider) GetBranchProtection(_ context.Context, req gp.BranchProtectionRequest) (gp.BranchProtection, error) {
	var none gp.BranchProtection
	if strings.TrimSpace(req.Branch) == "" {
		return none, gp.Errorf(gp.CodeValidation, "branch is required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return none, err
	}
	api := rec.api()
	rules, err := allPages[bbRestriction](api, repo+"/branch-restrictions?pagelen=100")
	if err != nil {
		return none, err
	}
	var model *branchingModel
	var out gp.BranchProtection
	forceBlocked := false
	for _, r := range rules {
		match := false
		if r.MatchKind == "branching_model" {
			if model == nil {
				model = &branchingModel{}
				if err := api.get(repo+"/branching-model", model); err != nil {
					return none, err
				}
			}
			match = model.matches(r.Type, req.Branch)
		} else {
			match = globMatch(r.Pattern, req.Branch)
		}
		if !match {
			continue
		}
		out.Protected = true
		switch r.Kind {
		case "require_approvals_to_merge", "require_default_reviewer_approvals_to_merge", "require_review_group_approvals_to_merge":
			out.RequiresReview = true
		case "require_passing_builds_to_merge":
			out.RequiresStatusChecks = true
		case "force":
			forceBlocked = true
		}
	}
	out.AllowsForcePush = out.Protected && !forceBlocked
	return out, nil
}
