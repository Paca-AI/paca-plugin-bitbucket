package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// accountRef addresses an account in a request body by the login Paca uses.
func accountRef(login string) map[string]string {
	login = strings.TrimSpace(login)
	if strings.HasPrefix(login, "{") {
		return map[string]string{"uuid": login}
	}
	return map[string]string{"account_id": login}
}

func accountRefs(logins []string) []map[string]string {
	out := []map[string]string{}
	for _, l := range logins {
		out = append(out, accountRef(l))
	}
	return out
}

// OpenChangeRequest implements gp.Provider. Bitbucket has no labels (they are
// ignored) and would silently update an open pull request for the same
// branches, so that is checked first.
func (p *bbProvider) OpenChangeRequest(_ context.Context, req gp.OpenCRRequest) (gp.ChangeRequest, error) {
	var none gp.ChangeRequest
	if blank(req.Title) || blank(req.Head) || blank(req.Base) {
		return none, gp.Errorf(gp.CodeValidation, "title, head and base are required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return none, err
	}
	api := rec.api()
	q := url.Values{
		"q":     {"source.branch.name = " + quoteQ(req.Head) + " AND destination.branch.name = " + quoteQ(req.Base)},
		"state": {"OPEN"},
	}
	var open bbPage[bbPR]
	if err := api.get(repo+"/pullrequests?"+q.Encode(), &open); err != nil {
		return none, err
	}
	for _, m := range open.Values {
		if m.Source.Branch.Name == req.Head && m.Destination.Branch.Name == req.Base &&
			strings.EqualFold(m.Source.Repository.FullName, req.Target.Repo.FullPath) {
			return none, gp.Errorf(gp.CodeConflict, "pull request %d is already open for these branches", m.ID)
		}
	}
	body := map[string]any{
		"title": req.Title, "description": req.Body, "draft": req.Draft,
		"source":      map[string]any{"branch": map[string]string{"name": req.Head}},
		"destination": map[string]any{"branch": map[string]string{"name": req.Base}},
	}
	if len(req.Reviewers) > 0 {
		body["reviewers"] = accountRefs(req.Reviewers)
	}
	var m bbPR
	if err := api.send("POST", repo+"/pullrequests", body, &m); err != nil {
		return none, err
	}
	p.learnAccount(rec, m.Author)
	return m.toCR(req.Target.Repo.FullPath), nil
}

// updatePR writes a pull request. Bitbucket wants the title on every update and
// replaces the reviewer list, so both are carried over.
func updatePR(api *bbAPI, path string, cur bbPR, patch map[string]any) (bbPR, error) {
	body := map[string]any{"title": cur.Title}
	reviewers := []map[string]string{}
	for _, r := range cur.Reviewers {
		reviewers = append(reviewers, accountRef(r.login()))
	}
	body["reviewers"] = reviewers
	for k, v := range patch {
		body[k] = v
	}
	var m bbPR
	err := api.send("PUT", path, body, &m)
	return m, err
}

// UpdateChangeRequest implements gp.Provider. A pull request can be declined,
// but Bitbucket cannot reopen a declined one.
func (p *bbProvider) UpdateChangeRequest(_ context.Context, req gp.UpdateCRRequest) (gp.ChangeRequest, error) {
	var none gp.ChangeRequest
	if req.Title != nil && blank(*req.Title) {
		return none, gp.Errorf(gp.CodeValidation, "title must not be empty")
	}
	if req.State != nil && *req.State != gp.CROpen && *req.State != gp.CRClosed {
		return none, gp.Errorf(gp.CodeValidation, "state can only be set to open or closed; merging is a separate operation")
	}
	rec, path, cur, err := p.pr(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	if req.State != nil && *req.State == gp.CROpen && cur.State != "OPEN" {
		return none, gp.Errorf(gp.CodeValidation, "Bitbucket cannot reopen a declined or merged pull request: open a new one")
	}
	api := rec.api()
	patch := map[string]any{}
	if req.Title != nil {
		patch["title"] = *req.Title
	}
	if req.Body != nil {
		patch["description"] = *req.Body
	}
	if req.Draft != nil {
		patch["draft"] = *req.Draft
	}
	if len(patch) > 0 {
		if cur, err = updatePR(api, path, cur, patch); err != nil {
			return none, err
		}
	}
	if req.State != nil && *req.State == gp.CRClosed && cur.State == "OPEN" {
		if err := api.send("POST", path+"/decline", nil, &cur); err != nil {
			return none, err
		}
	}
	return cur.toCR(req.Target.Repo.FullPath), nil
}

func (p *bbProvider) postComment(rec identityRecord, prPath string, body map[string]any) (gp.CommentResult, error) {
	var c bbComment
	if err := rec.api().send("POST", prPath+"/comments", body, &c); err != nil {
		return gp.CommentResult{}, err
	}
	if c.ID == 0 {
		return gp.CommentResult{}, gp.Errorf(gp.CodeInternal, "Bitbucket returned no comment id")
	}
	p.learnAccount(rec, c.User)
	return gp.CommentResult{ID: strconv.FormatInt(c.ID, 10), URL: c.Links.HTML.Href}, nil
}

func content(body string) map[string]any { return map[string]any{"raw": body} }

// Comment implements gp.Provider.
func (p *bbProvider) Comment(_ context.Context, req gp.CommentRequest) (gp.CommentResult, error) {
	if blank(req.Body) {
		return gp.CommentResult{}, gp.Errorf(gp.CodeValidation, "body is required")
	}
	if req.Subject.Kind != gp.SubjectChangeRequest {
		return gp.CommentResult{}, noIssues()
	}
	n, err := number(req.Subject.Number)
	if err != nil {
		return gp.CommentResult{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.CommentResult{}, err
	}
	return p.postComment(rec, repo+"/pullrequests/"+n, map[string]any{"content": content(req.Body)})
}

// comment loads one comment of a pull request.
func comment(api *bbAPI, prPath, id string) (bbComment, error) {
	var c bbComment
	if v, err := strconv.ParseInt(id, 10, 64); err != nil || v <= 0 {
		return c, gp.Errorf(gp.CodeNotFound, "no thread %q", clip(id))
	}
	err := api.get(prPath+"/comments/"+id, &c)
	return c, err
}

// ReplyThread implements gp.Provider.
func (p *bbProvider) ReplyThread(_ context.Context, req gp.ReplyThreadRequest) (gp.CommentResult, error) {
	if blank(req.Body) {
		return gp.CommentResult{}, gp.Errorf(gp.CodeValidation, "body is required")
	}
	n, err := number(req.Number)
	if err != nil {
		return gp.CommentResult{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.CommentResult{}, err
	}
	prPath := repo + "/pullrequests/" + n
	parent, err := comment(rec.api(), prPath, req.ThreadID)
	if err != nil {
		return gp.CommentResult{}, err
	}
	return p.postComment(rec, prPath, map[string]any{"content": content(req.Body), "parent": map[string]any{"id": parent.ID}})
}

// ResolveThread implements gp.ThreadResolver. Only a thread's first comment can
// be resolved.
func (p *bbProvider) ResolveThread(_ context.Context, req gp.ResolveThreadRequest) (gp.Empty, error) {
	n, err := number(req.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.Empty{}, err
	}
	api, prPath := rec.api(), repo+"/pullrequests/"+n
	c, err := comment(api, prPath, req.ThreadID)
	if err != nil {
		return gp.Empty{}, err
	}
	for i := 0; i < 20 && c.Parent != nil; i++ {
		if c, err = comment(api, prPath, strconv.FormatInt(c.Parent.ID, 10)); err != nil {
			return gp.Empty{}, err
		}
	}
	if (c.Resolution != nil) == req.Resolved {
		return gp.Empty{}, nil
	}
	method := "POST"
	if !req.Resolved {
		method = "DELETE"
	}
	err = api.send(method, prPath+"/comments/"+strconv.FormatInt(c.ID, 10)+"/resolve", nil, nil)
	if err != nil && gp.AsError(err).Code != gp.CodeConflict {
		return gp.Empty{}, err
	}
	return gp.Empty{}, nil
}

// SubmitReview implements gp.Provider. Bitbucket has no batch review, so the
// inline comments are posted one by one, then the summary, then the verdict.
func (p *bbProvider) SubmitReview(_ context.Context, req gp.SubmitReviewRequest) (gp.ReviewResult, error) {
	var none gp.ReviewResult
	var verdictPath string
	switch req.Verdict {
	case gp.VerdictComment:
	case gp.VerdictApprove:
		verdictPath = "/approve"
	case gp.VerdictRequestChanges:
		verdictPath = "/request-changes"
	default:
		return none, gp.Errorf(gp.CodeValidation, "verdict must be comment, approve or request_changes")
	}
	if verdictPath == "" && blank(req.Summary) && len(req.Comments) == 0 {
		return none, gp.Errorf(gp.CodeValidation, "a comment review needs a summary or comments")
	}
	rec, prPath, m, err := p.pr(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	api := rec.api()
	if req.HeadSHA != "" && shortSHA(req.HeadSHA) != shortSHA(m.Source.Commit.Hash) {
		return none, gp.Errorf(gp.CodeConflict, "the pull request has new commits since it was reviewed")
	}
	// Check every anchor before posting anything.
	if len(req.Comments) > 0 {
		stats, err := allPages[bbDiffstat](api, prPath+"/diffstat?pagelen=100")
		if err != nil {
			return none, err
		}
		changed := map[string]bool{}
		for _, d := range stats {
			f := d.file()
			changed[f.Path], changed[f.OldPath] = true, true
		}
		for _, c := range req.Comments {
			if c.Path == "" || !changed[c.Path] || c.Line <= 0 || blank(c.Body) {
				return none, gp.Errorf(gp.CodeValidation, "inline comment on %q does not match the diff", clip(c.Path))
			}
		}
	}
	out := gp.ReviewResult{Emulated: true, URL: webURL(req.Target.Repo.FullPath, "/pull-requests/"+req.Number)}
	for _, c := range req.Comments {
		side := "to"
		if c.Side == "old" {
			side = "from"
		}
		res, err := p.postComment(rec, prPath, map[string]any{
			"content": content(c.Body), "inline": map[string]any{"path": c.Path, side: c.Line},
		})
		if err != nil {
			return out, err
		}
		out.ID = res.ID
		out.Posted++
	}
	if !blank(req.Summary) {
		res, err := p.postComment(rec, prPath, map[string]any{"content": content(req.Summary)})
		if err != nil {
			return out, err
		}
		out.ID, out.URL = res.ID, res.URL
	}
	if verdictPath != "" {
		if err := api.send("POST", prPath+verdictPath, nil, nil); err != nil {
			return out, err
		}
	}
	return out, nil
}

// statusKey is stable per status title, so later updates replace the same one.
// Bitbucket limits keys to 40 characters.
func statusKey(title string) string {
	sum := sha256.Sum256([]byte(title))
	return statusKeyPrefix + hex.EncodeToString(sum[:12])
}

// SetStatus implements gp.Provider with a build status on the commit.
func (p *bbProvider) SetStatus(_ context.Context, req gp.SetStatusRequest) (gp.StatusResult, error) {
	var none gp.StatusResult
	state := map[gp.RunState]string{
		gp.RunQueued: "INPROGRESS", gp.RunInProgress: "INPROGRESS", gp.RunSuccess: "SUCCESSFUL",
		gp.RunFailure: "FAILED", gp.RunCancelled: "STOPPED",
	}[req.State]
	if state == "" || blank(req.Title) {
		return none, gp.Errorf(gp.CodeValidation, "a state and a title are required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return none, err
	}
	api := rec.api()
	sha, key := req.SHA, statusKey(req.Title)
	if ref, k, ok := strings.Cut(req.StatusRef, "|"); ok && validRef(ref) && strings.HasPrefix(k, statusKeyPrefix) {
		sha, key = ref, k
	}
	link := req.URL
	if sha == "" && req.Subject.Kind == gp.SubjectChangeRequest {
		n, err := number(req.Subject.Number)
		if err != nil {
			return none, err
		}
		var m bbPR
		if err := api.get(repo+"/pullrequests/"+n, &m); err != nil {
			return none, err
		}
		sha = shortSHA(m.Source.Commit.Hash)
	}
	if !validRef(sha) {
		return none, gp.Errorf(gp.CodeValidation, "a commit is required to set a status")
	}
	if link == "" {
		link = webURL(req.Target.Repo.FullPath, "") // Bitbucket requires a URL
	}
	name, _ := cutHead(req.Title, 250)
	desc, _ := cutHead(req.Summary, 250)
	err = api.send("POST", repo+"/commit/"+url.PathEscape(sha)+"/statuses/build", map[string]any{
		"key": key, "state": state, "name": name, "description": desc, "url": link,
	}, nil)
	if err != nil {
		return none, err
	}
	return gp.StatusResult{StatusRef: sha + "|" + key}, nil
}

// RequestReviewers implements gp.ReviewerRequester; it adds to the reviewers
// already there.
func (p *bbProvider) RequestReviewers(_ context.Context, req gp.PeopleRequest) (gp.Empty, error) {
	if req.Subject.Kind != gp.SubjectChangeRequest {
		return gp.Empty{}, noIssues()
	}
	if len(req.Logins) == 0 {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "logins are required")
	}
	rec, path, cur, err := p.pr(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	reviewers := []map[string]string{}
	have := map[string]bool{}
	for _, r := range cur.Reviewers {
		reviewers, have[r.login()] = append(reviewers, accountRef(r.login())), true
	}
	for _, l := range req.Logins {
		if l = strings.TrimSpace(l); l != "" && !have[l] {
			reviewers, have[l] = append(reviewers, accountRef(l)), true
		}
	}
	if _, err := updatePR(rec.api(), path, cur, map[string]any{"reviewers": reviewers}); err != nil {
		return gp.Empty{}, err
	}
	return gp.Empty{}, nil
}

// MergeChangeRequest implements gp.Merger. Bitbucket's merge takes no expected
// head, so it is compared just before merging (a push in between is not caught).
func (p *bbProvider) MergeChangeRequest(_ context.Context, req gp.MergeRequest) (gp.MergeResult, error) {
	var none gp.MergeResult
	strategy, ok := map[string]string{"": "", "merge": "merge_commit", "squash": "squash", "rebase": "rebase_fast_forward"}[req.Method]
	if !ok || blank(req.ExpectedHeadSHA) {
		return none, gp.Errorf(gp.CodeValidation, "expected_head_sha is required and method must be merge, squash or rebase")
	}
	rec, path, cur, err := p.pr(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	head, want := cur.Source.Commit.Hash, strings.TrimSpace(req.ExpectedHeadSHA)
	if len(want) < 7 || head == "" || (!strings.HasPrefix(head, want) && !strings.HasPrefix(want, head)) {
		return none, gp.Errorf(gp.CodeConflict, "the pull request has new commits since it was reviewed")
	}
	body := map[string]any{}
	if strategy != "" {
		body["merge_strategy"] = strategy
	}
	api := rec.api()
	resp, err := api.request("POST", path+"/merge", body, nil)
	if err != nil {
		// 400 is Bitbucket's "cannot be merged".
		if e := gp.AsError(err); e.Code == gp.CodeValidation {
			return none, gp.Errorf(gp.CodeConflict, "%s", e.Message)
		}
		return none, err
	}
	var m bbPR
	if resp.status == 202 {
		location := headerOf(resp.headers, "location")
		// A slow merge (or a merge queue) is finished by Bitbucket on its own;
		// look once whether it already is.
		var task struct {
			Status string `json:"task_status"`
			Result bbPR   `json:"merge_result"`
		}
		if location != "" {
			if err := api.get(location, &task); err != nil {
				return none, err
			}
		}
		if task.Status != "SUCCESS" {
			return none, gp.Errorf(gp.CodeTransient, "Bitbucket accepted the merge but has not finished it yet")
		}
		m = task.Result
	} else if err := json.Unmarshal([]byte(resp.body), &m); err != nil {
		return none, gp.Errorf(gp.CodeInternal, "Bitbucket returned an unreadable response")
	}
	out := gp.MergeResult{}
	if m.MergeCommit != nil {
		out.SHA = m.MergeCommit.Hash
	}
	return out, nil
}

// ── branches ─────────────────────────────────────────────────────────────────

type bbBranch struct {
	Name   string `json:"name"`
	Target struct {
		Hash string `json:"hash"`
	} `json:"target"`
}

func branchInfo(fullPath string, b bbBranch) gp.BranchInfo {
	return gp.BranchInfo{Name: b.Name, SHA: b.Target.Hash, URL: webURL(fullPath, "/branch/"+escapePath(b.Name))}
}

// validBranchName applies git's ref name rules.
func validBranchName(n string) bool {
	if n == "" || n == "@" || strings.HasPrefix(n, "-") || strings.HasPrefix(n, "/") || strings.HasSuffix(n, "/") ||
		strings.HasSuffix(n, ".") || strings.Contains(n, "..") || strings.Contains(n, "@{") || strings.Contains(n, "//") {
		return false
	}
	for _, r := range n {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(n, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// GetBranch implements gp.BranchManager.
func (p *bbProvider) GetBranch(_ context.Context, req gp.GetBranchRequest) (gp.BranchInfo, error) {
	if !validBranchName(req.Name) {
		return gp.BranchInfo{}, gp.Errorf(gp.CodeValidation, "a valid branch name is required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.BranchInfo{}, err
	}
	var b bbBranch
	if err := rec.api().get(repo+"/refs/branches/"+escapePath(req.Name), &b); err != nil {
		return gp.BranchInfo{}, err
	}
	return branchInfo(req.Target.Repo.FullPath, b), nil
}

// CreateBranch implements gp.BranchManager.
func (p *bbProvider) CreateBranch(_ context.Context, req gp.CreateBranchRequest) (gp.BranchInfo, error) {
	var none gp.BranchInfo
	if !validBranchName(req.Name) || (req.From != "" && !validBranchName(req.From)) {
		return none, gp.Errorf(gp.CodeValidation, "invalid branch name")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return none, err
	}
	api := rec.api()
	from := req.From
	if from == "" {
		var r bbRepo
		if err := api.get(repo, &r); err != nil {
			return none, err
		}
		if r.MainBranch == nil {
			return none, gp.Errorf(gp.CodeNotFound, "the repository has no main branch")
		}
		from = r.MainBranch.Name
	}
	var src bbBranch
	if err := api.get(repo+"/refs/branches/"+escapePath(from), &src); err != nil {
		return none, err
	}
	err = api.get(repo+"/refs/branches/"+escapePath(req.Name), nil)
	if err == nil {
		return none, gp.Errorf(gp.CodeConflict, "branch %s already exists", clip(req.Name))
	}
	if gp.AsError(err).Code != gp.CodeNotFound {
		return none, err
	}
	var made bbBranch
	if err := api.send("POST", repo+"/refs/branches", map[string]any{
		"name": req.Name, "target": map[string]string{"hash": src.Target.Hash},
	}, &made); err != nil {
		return none, err
	}
	return branchInfo(req.Target.Repo.FullPath, made), nil
}
