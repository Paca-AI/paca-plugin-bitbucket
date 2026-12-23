package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

var bg = context.Background()

func code(err error) gp.ErrorCode {
	if err == nil {
		return ""
	}
	return gp.AsError(err).Code
}

func parse(t *testing.T, p *bbProvider, req gp.WebhookRequest) []string {
	t.Helper()
	evs, err := p.VerifyAndParseWebhook(bg, req)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, string(e.Kind)+" "+e.Action)
	}
	return out
}

func TestUpdatedDeliveriesAreDiffed(t *testing.T) {
	p, _, _ := seededProvider(t)
	bot := account(botID, "bot")
	steps := []struct {
		event string
		extra map[string]any
		want  []string
	}{
		{"created", map[string]any{"draft": true}, []string{"change_request opened"}},
		{"updated", map[string]any{"draft": false}, []string{"change_request ready"}},
		{"updated", map[string]any{"source": endpoint("acme/web", "feat/PACA-12-login", "999999999999")}, []string{"change_request synchronized"}},
		{"updated", map[string]any{"source": endpoint("acme/web", "feat/PACA-12-login", "999999999999"), "title": "New"}, []string{"change_request edited"}},
		{"updated", map[string]any{"source": endpoint("acme/web", "feat/PACA-12-login", "999999999999"), "title": "New", "reviewers": []any{bot}}, []string{"review_request requested"}},
		{"updated", map[string]any{"source": endpoint("acme/web", "feat/PACA-12-login", "999999999999"), "title": "New", "reviewers": []any{bot}, "comment_count": 2}, nil},
	}
	for i, s := range steps {
		req := prHook(s.event, 9, s.extra)
		for attempt := range 2 { // a redelivery reads the same
			if got := parse(t, p, req); !slices.Equal(got, s.want) {
				t.Fatalf("step %d attempt %d: got %v, want %v", i, attempt, got, s.want)
			}
		}
	}
}

func TestSignatureAndDeliveryID(t *testing.T) {
	p, _, _ := seededProvider(t)
	req := prHook("approved", 1, nil)
	first, err := p.VerifyAndParseWebhook(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	// An unsigned header cannot turn a replay into a new event.
	req.Headers["x-request-uuid"] = "another"
	again, _ := p.VerifyAndParseWebhook(bg, req)
	if first[0].ID != again[0].ID {
		t.Errorf("id changed with the request uuid: %s / %s", first[0].ID, again[0].ID)
	}
	for _, sig := range []string{"", "sha1=abcd", "sha256=zz", sign([]byte("other"))} {
		req.Headers["x-hub-signature"] = sig
		if _, err := p.VerifyAndParseWebhook(bg, req); code(err) != gp.CodeInvalidSignature {
			t.Errorf("signature %q: %v", sig, err)
		}
	}
}

func TestSetupWithAnAPIToken(t *testing.T) {
	g := newFakeBB(t)
	st := newMemStore()
	p := newBBProvider(st)
	step, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: host, WebhookURL: "https://paca.test/h"})
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{fieldToken: fakeAPIToken, fieldEmail: fakeEmail, fieldExpires: "2027-03-01"}
	id, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if id.Ref.Handle != "Paca-Bot" || id.Kind != gp.IdentityToken || id.ExpiresAt.Format("2006-01-02") != "2027-03-01" {
		t.Errorf("identity = %+v", id)
	}
	if got := st.identities[id.Ref.ID]; got.AccountID != botID || len(got.WebhookSecret) < 32 {
		t.Errorf("stored = %+v", got)
	}
	if _, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: params}); code(err) != gp.CodeForbidden {
		t.Errorf("state reuse: %v", err)
	}
	// Without a limit of its own the listing walks the user's workspaces,
	// skipping empty ones.
	var seen []string
	cursor := ""
	for {
		page, err := p.ListRepositories(bg, gp.ListReposRequest{Identity: id.Ref, PageSize: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Items {
			seen = append(seen, r.Ref.FullPath)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if !slices.Equal(seen, g.repos) {
		t.Errorf("repositories = %v", seen)
	}
	cred, err := p.MintCredential(bg, gp.MintRequest{Target: gp.Target{Identity: id.Ref, Repo: fixtureRepo}, Access: gp.AccessWrite})
	if err != nil || cred.Username != gitUserAPIToken || cred.Secret != fakeAPIToken {
		t.Errorf("credential %q %v", cred.Username, err)
	}
}

func TestSetupRejections(t *testing.T) {
	newFakeBB(t)
	p := newBBProvider(newMemStore())
	for name, params := range map[string]map[string]string{
		"wrong token alone": {fieldToken: "nope"},
		"wrong token":       {fieldToken: "nope", fieldScope: "acme"},
		"wrong repository":  {fieldToken: fakeNewToken, fieldScope: "acme/nope"},
		"bad date":          {fieldToken: fakeNewToken, fieldScope: "acme", fieldExpires: "soon"},
		"short secret":      {fieldToken: fakeNewToken, fieldScope: "acme", fieldWebhookSecret: "short"},
	} {
		step, _ := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: host, WebhookURL: "https://paca.test/h"})
		if _, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: params}); code(err) != gp.CodeValidation {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: "bitbucket.example.com"}); code(err) != gp.CodeValidation {
		t.Errorf("data center host: %v", err)
	}
}

func TestAccessTokenAccountIsLearnedFromAWrite(t *testing.T) {
	p, _, st := seededProvider(t)
	rec := seededIdentity()
	rec.AccountID, rec.UUID = "", ""
	st.identities[identityID] = rec
	_, err := p.Comment(bg, gp.CommentRequest{Target: fixtureTarget, Subject: gp.SubjectRef{Kind: gp.SubjectChangeRequest, Number: "1"}, Body: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if st.identities[identityID].AccountID != botID {
		t.Errorf("account not learned: %+v", st.identities[identityID])
	}
}

func TestRepositoryLimitsAndPublicRepositories(t *testing.T) {
	p, g, st := seededProvider(t)
	rec := seededIdentity()
	rec.Repo = "web"
	st.identities[identityID] = rec
	if _, err := p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: "acme/api", Candidates: []gp.IdentityRef{fixtureIdentity}}); code(err) != gp.CodeForbidden {
		t.Errorf("repository token reached another repository: %v", err)
	}
	page, err := p.ListRepositories(bg, gp.ListReposRequest{Identity: fixtureIdentity})
	if err != nil || len(page.Items) != 1 {
		t.Errorf("repository token listing: %+v %v", page, err)
	}
	st.identities[identityID] = seededIdentity()
	g.public["acme/api"] = true // readable, but not a contributor
	if _, err := p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: "acme/api", Candidates: []gp.IdentityRef{fixtureIdentity}}); code(err) != gp.CodeForbidden {
		t.Errorf("public repository without write access: %v", err)
	}
	for _, in := range []string{"git@bitbucket.org:acme/web.git", "https://bitbucket.org/acme/web/pull-requests/1", "ssh://git@bitbucket.org/acme/web.git"} {
		res, err := p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: in, Candidates: []gp.IdentityRef{fixtureIdentity}})
		if err != nil || res.Repository.Ref.FullPath != "acme/web" {
			t.Errorf("%s: %+v %v", in, res, err)
		}
	}
}

func TestCursorCannotLeaveTheAPI(t *testing.T) {
	p, g, _ := seededProvider(t)
	for _, c := range []string{"https://evil.example/x", apiBase + "/repositories/acme/api/diffstat/x", apiBase + ".evil.example/", apiBase + "/repositories/acme/web/diffstat/../../../user"} {
		if _, err := p.ListChangedFiles(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "1", Cursor: c}); code(err) != gp.CodeValidation {
			t.Errorf("cursor %q: %v", c, err)
		}
	}
	if len(g.calls) != 0 {
		t.Errorf("calls made: %v", g.calls)
	}
}

func TestBranchProtectionAndMissingAdminRights(t *testing.T) {
	p, g, _ := seededProvider(t)
	for branch, want := range map[string]gp.BranchProtection{
		"main":        {Protected: true, RequiresReview: true},
		"release/1.0": {Protected: true, RequiresStatusChecks: true, AllowsForcePush: true},
		"feat/x":      {},
	} {
		got, err := p.GetBranchProtection(bg, gp.BranchProtectionRequest{Target: fixtureTarget, Branch: branch})
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", branch, got, err)
		}
	}
	g.forbid = []string{"/permissions/", "/branch-restrictions"}
	if _, err := p.GetActorPermission(bg, gp.ActorPermissionRequest{Target: fixtureTarget, Login: writerID}); code(err) != gp.CodeForbidden {
		t.Errorf("permission without admin: %v", err)
	}
	if _, err := p.GetBranchProtection(bg, gp.BranchProtectionRequest{Target: fixtureTarget, Branch: "main"}); code(err) != gp.CodeForbidden {
		t.Errorf("protection without admin must not read as unprotected: %v", err)
	}
}

func TestChecksAndLogs(t *testing.T) {
	p, _, _ := seededProvider(t)
	checks, err := p.GetChecks(bg, gp.ChecksRequest{Target: fixtureTarget, Ref: fakeHead})
	if err != nil || len(checks) != 2 {
		t.Fatalf("Paca's own status must be left out: %+v %v", checks, err)
	}
	logs, err := p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: fixtureTarget, CheckID: fakeHead + "|build-1"})
	if err != nil || !strings.Contains(logs.Text, "FAIL: TestLogin") {
		t.Errorf("pipeline log: %q %v", logs.Text, err)
	}
	logs, err = p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: fixtureTarget, CheckID: fakeHead + "|sonar"})
	if err != nil || !strings.Contains(logs.Text, "https://sonar.example/1") {
		t.Errorf("external status: %q %v", logs.Text, err)
	}
}

func TestFilesAndUnsupportedSubjects(t *testing.T) {
	p, _, _ := seededProvider(t)
	for path, want := range map[string]gp.ErrorCode{"logo.png": gp.CodeValidation, "src": gp.CodeNotFound, "../x": gp.CodeValidation, "src/a.go": ""} {
		if _, err := p.GetFile(bg, gp.FileRequest{Target: fixtureTarget, Ref: "main", Path: path}); code(err) != want {
			t.Errorf("%s: %v", path, err)
		}
	}
	_, err := p.Comment(bg, gp.CommentRequest{Target: fixtureTarget, Subject: gp.SubjectRef{Kind: gp.SubjectIssue, Number: "1"}, Body: "x"})
	if code(err) != gp.CodeUnsupported {
		t.Errorf("issue comment: %v", err)
	}
}

func TestUpdateMergeAndThreads(t *testing.T) {
	p, g, _ := seededProvider(t)
	open := gp.CROpen
	closed := gp.CRClosed
	// Resolving a reply resolves its thread.
	if _, err := p.ResolveThread(bg, gp.ResolveThreadRequest{Target: fixtureTarget, Number: "1", ThreadID: "102", Resolved: true}); err != nil {
		t.Fatal(err)
	}
	page, _ := p.ListThreads(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "1"})
	if len(page.Items) != 1 || !page.Items[0].Resolved || len(page.Items[0].Comments) != 2 {
		t.Errorf("threads = %+v", page.Items)
	}
	if _, err := p.RequestReviewers(bg, gp.PeopleRequest{Target: fixtureTarget, Subject: gp.SubjectRef{Kind: gp.SubjectChangeRequest, Number: "1"}, Logins: []string{readerID, "{uuid-x}"}}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(g.prs[1]["reviewers"]); got != "[map[account_id:557058:reader] map[uuid:{uuid-x}]]" {
		t.Errorf("reviewers = %s", got)
	}
	g.prs[1]["reviewers"] = []any{}
	cr, err := p.UpdateChangeRequest(bg, gp.UpdateCRRequest{Target: fixtureTarget, Number: "1", State: &closed})
	if err != nil || cr.State != gp.CRClosed {
		t.Fatalf("decline: %+v %v", cr, err)
	}
	if _, err := p.UpdateChangeRequest(bg, gp.UpdateCRRequest{Target: fixtureTarget, Number: "1", State: &open}); code(err) != gp.CodeValidation {
		t.Errorf("reopen: %v", err)
	}
}

func TestSetupWithAccessTokenOnly(t *testing.T) {
	newFakeBB(t)
	p := newBBProvider(newMemStore())
	step, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: "bitbucket.org", WebhookURL: "https://paca.test/h"})
	if err != nil {
		t.Fatal(err)
	}
	if len(step.Form) != 2 {
		t.Errorf("form = %+v", step.Form)
	}
	id, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: map[string]string{fieldToken: fakeNewToken}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := p.ListRepositories(bg, gp.ListReposRequest{Identity: id.Ref})
	if err != nil || len(page.Items) != 0 {
		t.Errorf("listing = %+v %v", page, err)
	}
	got, err := p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: fixtureRepo.FullPath, Candidates: []gp.IdentityRef{id.Ref}})
	if err != nil || got.Repository.Ref.FullPath != fixtureRepo.FullPath {
		t.Errorf("resolve = %+v %v", got, err)
	}
}

func TestSetupDropsEmailGivenWithAccessToken(t *testing.T) {
	newFakeBB(t)
	st := newMemStore()
	p := newBBProvider(st)
	step, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: "bitbucket.org", WebhookURL: "https://paca.test/h"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: map[string]string{fieldToken: fakeNewToken, fieldEmail: fakeEmail}})
	if err != nil {
		t.Fatal(err)
	}
	if got := st.identities[id.Ref.ID]; got.Email != "" || id.Kind != gp.IdentityBotUser {
		t.Errorf("identity = %+v, stored e-mail %q", id, got.Email)
	}
}
