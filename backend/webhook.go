package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// verifySignature checks X-Hub-Signature ("sha256=<hex>"), the HMAC of the body
// under the hook's secret.
func verifySignature(body []byte, secret, header string) bool {
	method, sig, ok := strings.Cut(header, "=")
	if !ok || method != "sha256" || secret == "" {
		return false
	}
	want, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// delivery turns one payload into events.
type delivery struct {
	p    *bbProvider
	rec  identityRecord
	base string
	repo gp.RepoRef
}

type hookPayload struct {
	Actor      bbAccount `json:"actor"`
	Repository struct {
		FullName string `json:"full_name"`
		UUID     string `json:"uuid"`
	} `json:"repository"`
	PullRequest *bbPR      `json:"pullrequest"`
	Comment     *bbComment `json:"comment"`
	Push        *struct {
		Changes []struct {
			Old *hookRef `json:"old"`
			New *hookRef `json:"new"`
		} `json:"changes"`
	} `json:"push"`
	CommitStatus *struct {
		bbStatus
		Links struct {
			Commit struct {
				Href string `json:"href"`
			} `json:"commit"`
		} `json:"links"`
		UpdatedOn string `json:"updated_on"`
	} `json:"commit_status"`
}

type hookRef struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Target struct {
		Hash string `json:"hash"`
	} `json:"target"`
}

// VerifyAndParseWebhook implements gp.Provider. The delivery id is derived from
// the signed body and the event key, not from the unsigned request headers, so
// a replayed delivery cannot pose as a new one.
func (p *bbProvider) VerifyAndParseWebhook(_ context.Context, req gp.WebhookRequest) ([]gp.Event, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return nil, err
	}
	if !verifySignature(req.Body, rec.WebhookSecret, req.Headers["x-hub-signature"]) {
		return nil, gp.Errorf(gp.CodeInvalidSignature, "webhook signature does not match")
	}
	var h hookPayload
	if err := json.Unmarshal(req.Body, &h); err != nil {
		return nil, gp.Errorf(gp.CodeValidation, "webhook payload is not valid JSON")
	}
	key := req.Headers["x-event-key"]
	if _, _, ok := splitFullPath(h.Repository.FullName); !ok || h.Actor.login() == "" || !rec.covers(h.Repository.FullName) {
		return nil, nil
	}
	sum := sha256.Sum256(append([]byte(key+"\n"), req.Body...))
	d := &delivery{p: p, rec: rec, base: hex.EncodeToString(sum[:16]), repo: gp.RepoRef{
		Host: host, FullPath: h.Repository.FullName, ExternalID: h.Repository.UUID, CloneURL: cloneURL(h.Repository.FullName),
	}}
	switch {
	case key == "repo:push" && h.Push != nil:
		return d.push(h), nil
	case strings.HasPrefix(key, "repo:commit_status_") && h.CommitStatus != nil:
		return d.status(h), nil
	case strings.HasPrefix(key, "pullrequest:") && h.PullRequest != nil && h.PullRequest.ID != 0:
		return d.pullRequest(strings.TrimPrefix(key, "pullrequest:"), h)
	}
	return nil, nil // forks, repository edits, … are not used
}

func (d *delivery) actor(a bbAccount) gp.Actor {
	kind := a.kind()
	if d.rec.isSelf(a) {
		kind = gp.ActorBot
	}
	return gp.Actor{Login: a.login(), Kind: kind}
}

// finish gives an event its deterministic id.
func (d *delivery) finish(ev gp.Event, parts ...string) gp.Event {
	ev.Repo, ev.RawRef = d.repo, d.base
	ev.ID = d.base + ":" + strings.Join(append([]string{string(ev.Kind), ev.Action}, parts...), ":")
	return ev
}

func (d *delivery) mention(text string) []gp.Addressed {
	if mentions(text, d.rec) {
		return []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaMention}}
	}
	return nil
}

// mentions reports whether text calls the identity: Bitbucket writes a picked
// mention as @{account id}; a typed "@handle" also counts.
func mentions(text string, rec identityRecord) bool {
	lower := strings.ToLower(text)
	for _, id := range []string{rec.AccountID, rec.UUID} {
		if id == "" {
			continue
		}
		id = strings.ToLower(id)
		if strings.Contains(lower, "@{"+id+"}") || (strings.HasPrefix(id, "{") && strings.Contains(lower, "@"+id)) {
			return true
		}
	}
	if rec.Handle == "" {
		return false
	}
	re := regexp.MustCompile(`(?i)(?:^|[^\w@])@` + regexp.QuoteMeta(rec.Handle) + `(?:$|[^\w.-]|\.(?:$|[^\w.-]))`)
	return re.MatchString(text)
}

func (d *delivery) push(h hookPayload) []gp.Event {
	var out []gp.Event
	for _, c := range h.Push.Changes {
		ref := c.New
		if ref == nil {
			ref = c.Old
		}
		if ref == nil || ref.Type != "branch" || ref.Name == "" {
			continue
		}
		created, deleted := c.Old == nil, c.New == nil
		sha := ""
		if c.New != nil {
			sha = c.New.Target.Hash
		}
		ev := gp.Event{Kind: gp.EventPush, Action: "pushed", Actor: d.actor(h.Actor),
			Push: &gp.PushInfo{Ref: ref.Name, SHA: sha, Created: created, Deleted: deleted}}
		switch {
		case created:
			ev.Action = "created"
		case deleted:
			ev.Action = "deleted"
		}
		out = append(out, d.finish(ev, ref.Name, sha))
	}
	return out
}

// status turns a finished build status into a check event.
func (d *delivery) status(h hookPayload) []gp.Event {
	s := h.CommitStatus
	state := checkState(s.State)
	href := s.Links.Commit.Href
	sha := href[strings.LastIndex(href, "/")+1:]
	if state == gp.CheckPending || strings.HasPrefix(s.Key, statusKeyPrefix) || s.Key == "" || !validRef(sha) {
		return nil
	}
	ev := gp.Event{Kind: gp.EventCheck, Action: "completed", Actor: d.actor(h.Actor),
		Check: &gp.CheckInfo{Name: s.name(), Conclusion: string(state), RunID: s.Key, SHA: shortSHA(sha)}}
	ev.Subject = d.subjectFor(sha, s.Refname)
	return []gp.Event{d.finish(ev, s.Key, sha)}
}

// subjectFor finds the open pull request a status belongs to. Best effort: the
// payload does not name it.
func (d *delivery) subjectFor(sha, branch string) *gp.EventSubject {
	repo, err := repoPathOf(d.repo.FullPath)
	if err != nil {
		return nil
	}
	api := d.rec.api()
	var page bbPage[bbPR]
	if branch != "" {
		q := url.Values{"q": {"source.branch.name = " + quoteQ(branch)}, "state": {"OPEN"}}
		err = api.get(repo+"/pullrequests?"+q.Encode(), &page)
	} else {
		err = api.get(repo+"/commit/"+url.PathEscape(sha)+"/pullrequests", &page)
	}
	if err != nil {
		return nil
	}
	for _, m := range page.Values {
		// The commit listing returns only ids; load the pull request.
		if m.Source.Branch.Name == "" {
			if err := api.get(repo+"/pullrequests/"+strconv.FormatInt(m.ID, 10), &m); err != nil {
				continue
			}
		}
		head := m.Source.Commit.Hash
		if m.State == "OPEN" && head != "" && shortSHA(head) == shortSHA(sha) {
			return d.subject(m)
		}
	}
	return nil
}

func (d *delivery) subject(m bbPR) *gp.EventSubject {
	n := strconv.FormatInt(m.ID, 10)
	head := branchOf(m.Source, d.repo.FullPath)
	return &gp.EventSubject{
		Kind: gp.SubjectChangeRequest, Number: n, Head: &head, Base: m.Destination.Branch.Name, Draft: m.Draft,
		Author: m.Author.login(), URL: webURL(d.repo.FullPath, "/pull-requests/"+n),
	}
}

// prState is what is remembered of a pull request between deliveries.
type prState struct {
	Head     string `json:"head"`
	Draft    bool   `json:"draft"`
	Title    string `json:"title"`
	Body     string `json:"body"` // hash
	Reviewer bool   `json:"reviewer"`
}

func (d *delivery) isReviewer(m bbPR) bool {
	for _, r := range m.Reviewers {
		if d.rec.isSelf(r) {
			return true
		}
	}
	return false
}

// remember stores the pull request's state and returns the one before this
// delivery; ok is false when there is none. A repeated delivery reads the same.
func (d *delivery) remember(m bbPR) (prState, bool, error) {
	sum := sha256.Sum256([]byte(m.Description))
	cur, _ := json.Marshal(prState{
		Head: shortSHA(m.Source.Commit.Hash), Draft: m.Draft, Title: m.Title,
		Body: hex.EncodeToString(sum[:8]), Reviewer: d.isReviewer(m),
	})
	row, found, err := d.p.store.loadSnapshot(d.rec.ID, d.repo.FullPath, m.ID)
	if err != nil {
		return prState{}, false, gp.Errorf(gp.CodeTransient, "could not read the pull request's last state")
	}
	before := row.Previous
	if !found || row.DeliveryID != d.base {
		before = row.Current
		if err := d.p.store.saveSnapshot(d.rec.ID, d.repo.FullPath, m.ID, snapshotRow{DeliveryID: d.base, Current: string(cur), Previous: before}); err != nil {
			return prState{}, false, gp.Errorf(gp.CodeTransient, "could not store the pull request's state")
		}
	}
	var prev prState
	if before == "" || json.Unmarshal([]byte(before), &prev) != nil {
		return prState{}, false, nil
	}
	return prev, true, nil
}

func (d *delivery) pullRequest(action string, h hookPayload) ([]gp.Event, error) {
	m := *h.PullRequest
	sub := d.subject(m)
	var out []gp.Event
	emit := func(ev gp.Event, parts ...string) {
		ev.Actor, ev.Subject = d.actor(h.Actor), sub
		out = append(out, d.finish(ev, parts...))
	}
	change := func(action string, addressed []gp.Addressed, parts ...string) {
		emit(gp.Event{Kind: gp.EventChangeRequest, Action: action, Text: m.Title, Addressed: addressed}, parts...)
	}
	reviewRequest := func() {
		emit(gp.Event{Kind: gp.EventReviewRequest, Action: "requested", Text: m.Title,
			Addressed: []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaReviewRequest}}})
	}
	switch action {
	case "created":
		if _, _, err := d.remember(m); err != nil {
			return nil, err
		}
		change("opened", d.mention(m.Title+"\n"+m.Description))
		if d.isReviewer(m) {
			reviewRequest()
		}
	case "updated":
		prev, known, err := d.remember(m)
		if err != nil {
			return nil, err
		}
		if !known {
			// Opened before the webhook existed: only what is true now is known.
			change("edited", nil)
			if d.isReviewer(m) {
				reviewRequest()
			}
			break
		}
		if head := shortSHA(m.Source.Commit.Hash); head != "" && head != prev.Head {
			change("synchronized", nil, head)
		}
		if m.Draft != prev.Draft {
			if m.Draft {
				change("draft", nil)
			} else {
				change("ready", nil)
			}
		}
		sum := sha256.Sum256([]byte(m.Description))
		if m.Title != prev.Title || hex.EncodeToString(sum[:8]) != prev.Body {
			change("edited", nil)
		}
		if d.isReviewer(m) && !prev.Reviewer {
			reviewRequest()
		}
	case "fulfilled":
		change("merged", nil)
	case "rejected":
		change("closed", nil)
	case "approved", "changes_request_created":
		state := "approved"
		if action != "approved" {
			state = "changes_requested"
		}
		emit(gp.Event{Kind: gp.EventReview, Action: "submitted", ReviewState: state, ReviewCommitSHA: shortSHA(m.Source.Commit.Hash)})
	case "comment_created", "comment_updated":
		c := h.Comment
		if c == nil || c.ID == 0 || c.Deleted || c.Pending || blank(c.Content.Raw) {
			return nil, nil
		}
		id := strconv.FormatInt(c.ID, 10)
		loc := &gp.Location{CommentID: id, ThreadID: d.threadRoot(m.ID, *c), Line: c.line()}
		if c.Inline != nil {
			loc.Path = c.Inline.Path
		}
		ev := gp.Event{Kind: gp.EventComment, Action: "created", Text: c.Content.Raw, Location: loc}
		if action == "comment_updated" {
			ev.Action = "edited"
		} else {
			ev.Addressed = d.mention(c.Content.Raw)
		}
		emit(ev, id)
	}
	return out, nil
}

// threadRoot walks up to the first comment of a reply's thread (best effort).
func (d *delivery) threadRoot(pr int64, c bbComment) string {
	id := c.ID
	if c.Parent != nil {
		id = c.Parent.ID
		repo, err := repoPathOf(d.repo.FullPath)
		for i := 0; err == nil && i < 10; i++ {
			var parent bbComment
			parent, err = comment(d.rec.api(), repo+"/pullrequests/"+strconv.FormatInt(pr, 10), strconv.FormatInt(id, 10))
			if err != nil || parent.Parent == nil {
				break
			}
			id = parent.Parent.ID
		}
	}
	return strconv.FormatInt(id, 10)
}
