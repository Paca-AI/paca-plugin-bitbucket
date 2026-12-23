package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// bbProvider is the Bitbucket Cloud implementation of gitprovider.v1.
type bbProvider struct {
	store spiStore
	now   func() time.Time
	warn  func(msg string)
}

func newBBProvider(store spiStore) *bbProvider {
	return &bbProvider{store: store, now: time.Now, warn: func(string) {}}
}

// Describe implements gp.Provider. What Bitbucket Cloud lacks is not declared:
//   - no issue tracker (removed in August 2026): no issue list, no issue,
//     assignment or label triggers;
//   - pull requests have no labels and no assignees;
//   - the API has no comment reactions and no way to re-run a pipeline or a
//     failed step in place;
//   - no batch review submission (comments are posted one by one) and no
//     idempotency keys;
//   - raw HTML in Markdown is not hidden, so hidden markers are not promised.
func (p *bbProvider) Describe() gp.Info {
	return gp.Info{
		SPIVersion:  gp.SPIVersion,
		ID:          pluginID,
		DisplayName: "Bitbucket Cloud",
		Icon:        "bitbucket",
		Hosts:       []string{host},
		Terms:       gp.Terms{ChangeRequest: "Pull request", ChangeRequestPlural: "Pull requests", Repository: "Repository"},
		Capabilities: gp.Capabilities{
			IdentityKinds:      []gp.IdentityKind{gp.IdentityBotUser, gp.IdentityToken},
			CredentialModel:    gp.CredentialStatic,
			WebhookScope:       gp.WebhookRepo,
			StatusKind:         gp.StatusCommitStatus,
			Triggers:           []gp.TriggerKind{gp.TriggerMention, gp.TriggerReviewRequest, gp.TriggerCIFailure, gp.TriggerOwnCRFeedback, gp.TriggerAutoReview},
			MultipleIdentities: true,

			ReviewList:        true,
			ResolveThreads:    true,
			FileRead:          true,
			CodeSearch:        true,
			ReviewerRequests:  true,
			Merge:             true,
			WebhookManagement: true,
			IdentityDeletion:  true,
			Branches:          true,

			ForkChangeRequests:  true,
			DraftChangeRequests: true,
			CIConfigGlobs:       []string{"bitbucket-pipelines.yml"},
		},
	}
}

// ── identities ───────────────────────────────────────────────────────────────

func notFoundIdentity() error {
	return gp.Errorf(gp.CodeNotFound, "the Bitbucket identity does not exist")
}

func (p *bbProvider) loadIdentity(id string) (identityRecord, error) {
	if strings.TrimSpace(id) == "" {
		return identityRecord{}, notFoundIdentity()
	}
	rec, err := p.store.loadIdentity(id)
	switch {
	case errors.Is(err, errNoSuchIdentity):
		return identityRecord{}, notFoundIdentity()
	case errors.Is(err, errUndecryptable):
		return identityRecord{}, gp.Errorf(gp.CodeInternal,
			"the stored Bitbucket token cannot be decrypted: restore the instance's ENCRYPTION_KEY, or connect Bitbucket again")
	case err != nil:
		return identityRecord{}, gp.Errorf(gp.CodeInternal, "could not load the Bitbucket identity")
	}
	return rec, nil
}

func (r identityRecord) api() *bbAPI { return &bbAPI{email: r.Email, token: r.Token} }

// covers reports whether the connection is limited away from a repository.
func (r identityRecord) covers(fullPath string) bool {
	ws, slug, _ := strings.Cut(strings.Trim(fullPath, "/"), "/")
	return (r.Workspace == "" || strings.EqualFold(r.Workspace, ws)) && (r.Repo == "" || strings.EqualFold(r.Repo, slug))
}

func (r identityRecord) coverage() string {
	switch {
	case r.Repo != "":
		return "The connection " + r.Handle + " covers only " + r.Workspace + "/" + r.Repo
	case r.Workspace != "":
		return "The connection " + r.Handle + " covers only the workspace " + r.Workspace
	}
	return "The connection " + r.Handle + " has no write access to it"
}

func (r identityRecord) isSelf(a bbAccount) bool {
	return (r.AccountID != "" && a.AccountID == r.AccountID) || (r.UUID != "" && a.UUID == r.UUID)
}

// learnAccount remembers which account a token acts as, from the answer to a
// write. Access tokens cannot always ask (GET /user), and mentions and
// self-detection need it.
func (p *bbProvider) learnAccount(rec identityRecord, a bbAccount) {
	if rec.AccountID != "" || rec.UUID != "" || (a.AccountID == "" && a.UUID == "") {
		return
	}
	if err := p.store.saveAccount(rec.ID, a.AccountID, a.UUID); err != nil {
		p.warn("could not record the Bitbucket account of an identity")
	}
}

// target resolves the identity and repository of an operation.
func (p *bbProvider) target(t gp.Target) (identityRecord, string, error) {
	repo, err := repoPathOf(t.Repo.FullPath)
	if err != nil {
		return identityRecord{}, "", err
	}
	if t.Repo.Host != "" && !strings.EqualFold(t.Repo.Host, host) {
		return identityRecord{}, "", gp.Errorf(gp.CodeValidation, "the repository is not on %s", host)
	}
	rec, err := p.loadIdentity(t.Identity.ID)
	if err != nil {
		return identityRecord{}, "", err
	}
	if !rec.covers(t.Repo.FullPath) {
		return identityRecord{}, "", gp.Errorf(gp.CodeForbidden, "%s", rec.coverage())
	}
	return rec, repo, nil
}

// ── accounts ─────────────────────────────────────────────────────────────────

type bbAccount struct {
	Type        string `json:"type"`
	UUID        string `json:"uuid"`
	AccountID   string `json:"account_id"`
	Nickname    string `json:"nickname"`
	DisplayName string `json:"display_name"`
}

// login is the stable, unique name Paca uses for an account. Bitbucket has no
// usernames and nicknames are neither unique nor fixed, so permissions are only
// ever checked against the Atlassian account id (or the UUID without one).
func (a bbAccount) login() string {
	if a.AccountID != "" {
		return a.AccountID
	}
	return a.UUID
}

func (a bbAccount) kind() gp.ActorKind {
	if a.Type == "app_user" || a.Type == "team" {
		return gp.ActorBot
	}
	return gp.ActorUser
}

// ── repositories ─────────────────────────────────────────────────────────────

type bbRepo struct {
	UUID        string `json:"uuid"`
	FullName    string `json:"full_name"`
	Description string `json:"description"`
	IsPrivate   bool   `json:"is_private"`
	MainBranch  *struct {
		Name string `json:"name"`
	} `json:"mainbranch"`
}

func cloneURL(fullPath string) string { return "https://" + host + "/" + fullPath + ".git" }

func webURL(fullPath, suffix string) string { return "https://" + host + "/" + fullPath + suffix }

func repositoryOf(r bbRepo) gp.Repository {
	ref := gp.RepoRef{Host: host, FullPath: r.FullName, ExternalID: r.UUID, CloneURL: cloneURL(r.FullName)}
	if r.MainBranch != nil {
		ref.DefaultBranch = r.MainBranch.Name
	}
	return gp.Repository{Ref: ref, Private: r.IsPrivate, Description: r.Description}
}

// listCursor is where a repository listing continues: the workspace (by index
// in the connection's workspaces) and Bitbucket's next link within it.
type listCursor struct {
	W    int    `json:"w"`
	Next string `json:"n,omitempty"`
}

func (p *bbProvider) workspaces(rec identityRecord) ([]string, error) {
	if rec.Workspace != "" {
		return []string{rec.Workspace}, nil
	}
	items, err := allPages[struct {
		Workspace struct {
			Slug string `json:"slug"`
		} `json:"workspace"`
	}](rec.api(), "/user/workspaces?pagelen=100")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range items {
		if segmentOK(w.Workspace.Slug) {
			out = append(out, w.Workspace.Slug)
		}
	}
	return out, nil
}

// ListRepositories implements gp.Provider. Bitbucket removed its
// cross-workspace repository listing, so workspaces are walked one at a time.
func (p *bbProvider) ListRepositories(_ context.Context, req gp.ListReposRequest) (gp.RepositoryPage, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	out := gp.RepositoryPage{Items: []gp.Repository{}}
	query := strings.TrimSpace(req.Query)
	if rec.Repo != "" {
		var r bbRepo
		if err := rec.api().get("/repositories/"+rec.Workspace+"/"+rec.Repo, &r); err != nil {
			return out, err
		}
		if strings.Contains(strings.ToLower(r.FullName), strings.ToLower(query)) {
			out.Items = append(out.Items, repositoryOf(r))
		}
		return out, nil
	}
	per := req.PageSize
	if per <= 0 || per > 100 {
		per = 30
	}
	var cur listCursor
	if req.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(b, &cur) != nil || cur.W < 0 {
			return out, gp.Errorf(gp.CodeValidation, "invalid cursor")
		}
	}
	// An access token cannot list what it covers; its repository is linked by
	// typing workspace/repository.
	if rec.Email == "" && rec.Workspace == "" {
		return out, nil
	}
	spaces, err := p.workspaces(rec)
	if err != nil {
		return out, err
	}
	for ; cur.W < len(spaces); cur = (listCursor{W: cur.W + 1}) {
		prefix := "/repositories/" + spaces[cur.W] + "?"
		target := cur.Next
		if target != "" {
			if target, err = cursorURL(target, prefix); err != nil {
				return out, err
			}
		} else {
			q := url.Values{"role": {"member"}, "sort": {"full_name"}, "pagelen": {strconv.Itoa(per)}}
			if query != "" {
				q.Set("q", "name ~ "+quoteQ(query))
			}
			target = prefix + q.Encode()
		}
		var page bbPage[bbRepo]
		if err := rec.api().get(target, &page); err != nil {
			return out, err
		}
		for _, r := range page.Values {
			out.Items = append(out.Items, repositoryOf(r))
		}
		next := listCursor{W: cur.W, Next: page.Next}
		if page.Next == "" {
			next = listCursor{W: cur.W + 1}
		}
		if len(out.Items) > 0 || page.Next != "" {
			if next.W < len(spaces) {
				b, _ := json.Marshal(next)
				out.NextCursor = base64.RawURLEncoding.EncodeToString(b)
			}
			return out, nil
		}
	}
	return out, nil
}

// parseRepoInput accepts workspace/repo, https and ssh URLs, ".git" suffixes and
// pages below a repository.
func parseRepoInput(in string) (urlHost, fullPath string, err error) {
	s := strings.TrimSpace(in)
	switch {
	case s == "":
		return "", "", gp.Errorf(gp.CodeValidation, "a repository is required")
	case strings.Contains(s, "://"):
		u, perr := url.Parse(s)
		if perr != nil || u.Hostname() == "" {
			return "", "", gp.Errorf(gp.CodeValidation, "not a valid repository URL")
		}
		urlHost, s = strings.ToLower(u.Hostname()), u.Path
	case strings.HasPrefix(s, "git@"):
		h, path, ok := strings.Cut(strings.TrimPrefix(s, "git@"), ":")
		if !ok {
			return "", "", gp.Errorf(gp.CodeValidation, "not a valid repository address")
		}
		urlHost, s = strings.ToLower(h), path
	}
	parts := strings.Split(strings.Trim(s, "/"), "/")
	// A web page of the repository has more segments: …/pull-requests/3.
	if len(parts) > 2 && urlHost != "" {
		parts = parts[:2]
	}
	s = strings.TrimSuffix(strings.Join(parts, "/"), ".git")
	if _, _, ok := splitFullPath(s); !ok {
		return "", "", gp.Errorf(gp.CodeValidation, "repository must be workspace/repository or a bitbucket.org URL")
	}
	if urlHost == "ssh.bitbucket.org" || urlHost == "www.bitbucket.org" {
		urlHost = host
	}
	return urlHost, s, nil
}

// ResolveRepository implements gp.Provider: the first candidate that covers the
// repository and can see it wins. A public repository is visible to any token,
// so for one of those write access is required.
func (p *bbProvider) ResolveRepository(_ context.Context, req gp.ResolveRepoRequest) (gp.ResolvedRepository, error) {
	var none gp.ResolvedRepository
	urlHost, fullPath, err := parseRepoInput(req.PathOrURL)
	if err != nil {
		return none, err
	}
	for _, h := range []string{urlHost, strings.ToLower(req.Host)} {
		if h != "" && h != host {
			return none, gp.Errorf(gp.CodeValidation, "not a Bitbucket Cloud repository: %s", clip(h))
		}
	}
	if len(req.Candidates) == 0 {
		return none, gp.Errorf(gp.CodeForbidden, "no Bitbucket identity is available to look this repository up")
	}
	repoPath, err := repoPathOf(fullPath)
	if err != nil {
		return none, err
	}
	var last error
	var skipped []string
	for _, c := range req.Candidates {
		rec, err := p.loadIdentity(c.ID)
		if err != nil {
			if gp.AsError(err).Code == gp.CodeNotFound {
				last = err
				continue
			}
			return none, err
		}
		if !rec.covers(fullPath) {
			skipped = append(skipped, rec.coverage())
			continue
		}
		var r bbRepo
		if err := rec.api().get(repoPath, &r); err != nil {
			if code := gp.AsError(err).Code; code == gp.CodeNotFound || code == gp.CodeForbidden {
				last = err
				continue
			}
			return none, err
		}
		if !r.IsPrivate {
			ws, _, _ := splitFullPath(fullPath)
			var page bbPage[bbRepo]
			q := url.Values{"role": {"contributor"}, "q": {"full_name = " + quoteQ(r.FullName)}}
			if err := rec.api().get("/repositories/"+ws+"?"+q.Encode(), &page); err != nil {
				if gp.AsError(err).Code != gp.CodeForbidden {
					return none, err
				}
			}
			if len(page.Values) == 0 {
				skipped = append(skipped, "The connection "+rec.Handle+" has no write access to it")
				continue
			}
		}
		return gp.ResolvedRepository{Repository: repositoryOf(r), Identity: gp.IdentityRef{ID: rec.ID, Handle: rec.Handle}}, nil
	}
	if len(skipped) > 0 {
		return none, gp.Errorf(gp.CodeForbidden, "%s. Add a connection that can write to %s.", strings.Join(skipped, "; "), fullPath)
	}
	if last != nil && gp.AsError(last).Code == gp.CodeForbidden {
		return none, last
	}
	return none, gp.Errorf(gp.CodeNotFound, "no identity can see %s", fullPath)
}

// ── credentials and policy inputs ────────────────────────────────────────────

// Git over HTTPS takes a fixed user name next to each kind of token.
const (
	gitUserAccessToken = "x-token-auth"
	gitUserAPIToken    = "x-bitbucket-api-token-auth"
)

// MintCredential implements gp.Provider. Bitbucket cannot mint narrower tokens,
// so the credential is the stored one (the read-only token for read access when
// the connection has one). The repository is checked first.
func (p *bbProvider) MintCredential(_ context.Context, req gp.MintRequest) (gp.Credential, error) {
	if req.Access != gp.AccessRead && req.Access != gp.AccessWrite {
		return gp.Credential{}, gp.Errorf(gp.CodeValidation, "access must be read or write")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.Credential{}, err
	}
	if err := rec.api().get(repo, nil); err != nil {
		return gp.Credential{}, err
	}
	c := gp.Credential{Username: gitUserAccessToken, Secret: rec.Token, ExpiresAt: rec.ExpiresAt}
	if rec.Email != "" {
		c.Username = gitUserAPIToken
	}
	if req.Access == gp.AccessRead && rec.ReadToken != "" {
		c.Secret = rec.ReadToken
	}
	return c, nil
}

func permissionOf(s string) gp.Permission {
	switch s {
	case "admin":
		return gp.PermissionAdmin
	case "write":
		return gp.PermissionWrite
	case "read":
		return gp.PermissionRead
	}
	return gp.PermissionNone
}

// GetActorPermission implements gp.Provider: the account's effective permission
// on the repository. Listing it needs admin rights on the repository. The login
// is an account id or UUID, and the answer is matched on it here, never trusting
// the server-side filter alone.
func (p *bbProvider) GetActorPermission(_ context.Context, req gp.ActorPermissionRequest) (gp.Permission, error) {
	login := strings.TrimSpace(req.Login)
	if login == "" {
		return gp.PermissionNone, gp.Errorf(gp.CodeValidation, "login is required")
	}
	rec, _, err := p.target(req.Target)
	if err != nil {
		return gp.PermissionNone, err
	}
	ws, slug, _ := splitFullPath(req.Target.Repo.FullPath)
	field := "user.account_id"
	if strings.HasPrefix(login, "{") {
		field = "user.uuid"
	}
	q := url.Values{"q": {field + " = " + quoteQ(login)}, "pagelen": {"100"}}
	rows, err := allPages[struct {
		Permission string    `json:"permission"`
		User       bbAccount `json:"user"`
	}](rec.api(), "/workspaces/"+ws+"/permissions/repositories/"+slug+"?"+q.Encode())
	if err != nil {
		if gp.AsError(err).Code == gp.CodeForbidden {
			return gp.PermissionNone, gp.Errorf(gp.CodeForbidden, "the connection needs admin rights on the repository to read users' permissions")
		}
		return gp.PermissionNone, err
	}
	for _, r := range rows {
		if r.User.AccountID == login || r.User.UUID == login {
			return permissionOf(r.Permission), nil
		}
	}
	return gp.PermissionNone, nil
}
