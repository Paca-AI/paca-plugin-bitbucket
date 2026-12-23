package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/conformance"
)

// memStore is an in-memory spiStore.
type memStore struct {
	mu         sync.Mutex
	identities map[string]identityRecord
	setups     map[string]setupSession
	snapshots  map[string]snapshotRow
	seq        int
}

func newMemStore() *memStore {
	return &memStore{identities: map[string]identityRecord{}, setups: map[string]setupSession{}, snapshots: map[string]snapshotRow{}}
}

func (m *memStore) loadIdentity(id string) (identityRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.identities[id]
	if !ok {
		return identityRecord{}, errNoSuchIdentity
	}
	return r, nil
}

func (m *memStore) createIdentity(r identityRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	r.ID = "created-" + strconv.Itoa(m.seq)
	m.identities[r.ID] = r
	return r.ID, nil
}

func (m *memStore) deleteIdentity(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.identities, id)
	return nil
}

func (m *memStore) saveAccount(id, accountID, uuid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.identities[id]; ok && r.AccountID == "" && r.UUID == "" {
		r.AccountID, r.UUID = accountID, uuid
		m.identities[id] = r
	}
	return nil
}

func (m *memStore) saveSetup(s setupSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setups[s.State] = s
	return nil
}

func (m *memStore) loadSetup(state string) (setupSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok {
		return setupSession{}, errNoSuchSetup
	}
	return s, nil
}

func (m *memStore) claimSetup(state string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok || s.Completed {
		return false, nil
	}
	s.Completed = true
	m.setups[state] = s
	return true, nil
}

func snapshotKey(id, repo string, n int64) string {
	return id + "|" + repo + "|" + strconv.FormatInt(n, 10)
}

func (m *memStore) loadSnapshot(id, repo string, n int64) (snapshotRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.snapshots[snapshotKey(id, repo, n)]
	return r, ok, nil
}

func (m *memStore) saveSnapshot(id, repo string, n int64, row snapshotRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshots[snapshotKey(id, repo, n)] = row
	return nil
}

const identityID = "id-1"

var (
	fixtureIdentity = gp.IdentityRef{ID: identityID, Handle: "paca-bot"}
	fixtureRepo     = gp.RepoRef{Host: host, FullPath: "acme/web", DefaultBranch: "main"}
	fixtureTarget   = gp.Target{Identity: fixtureIdentity, Repo: fixtureRepo}
)

func seededIdentity() identityRecord {
	return identityRecord{
		ID: identityID, Token: fakeAccessToken, ReadToken: fakeReadToken, WebhookSecret: fakeSecret,
		Handle: "paca-bot", Name: "Access token · acme", AccountID: botID, UUID: "{uuid-bot}", Workspace: "acme",
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour),
	}
}

func seededProvider(t *testing.T) (*bbProvider, *fakeBB, *memStore) {
	t.Helper()
	g := newFakeBB(t)
	st := newMemStore()
	st.identities[identityID] = seededIdentity()
	return newBBProvider(st), g, st
}

// ── webhook deliveries ───────────────────────────────────────────────────────

func sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(fakeSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func hook(key string, payload map[string]any) gp.WebhookRequest {
	if payload["repository"] == nil {
		payload["repository"] = map[string]any{"full_name": "acme/web", "uuid": "{repo}"}
	}
	if payload["actor"] == nil {
		payload["actor"] = account(writerID, "writer")
	}
	body, _ := json.Marshal(payload)
	return gp.WebhookRequest{Identity: fixtureIdentity, Method: "POST", Body: body,
		Headers: map[string]string{"x-event-key": key, "x-hub-signature": sign(body), "x-request-uuid": "req"}}
}

func prWith(id int, extra map[string]any) map[string]any {
	m := fakePR(id, "feat/PACA-12-login", fakeHead)
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func prHook(event string, id int, extra map[string]any) gp.WebhookRequest {
	return hook("pullrequest:"+event, map[string]any{"pullrequest": prWith(id, extra)})
}

func commentHook(event string, id int, raw string, actor map[string]any, extra map[string]any) gp.WebhookRequest {
	c := comment_(id, actor, raw)
	for k, v := range extra {
		c[k] = v
	}
	return hook("pullrequest:"+event, map[string]any{"actor": actor, "pullrequest": prWith(1, nil), "comment": c})
}

func statusHook(key, state string) gp.WebhookRequest {
	return hook("repo:commit_status_updated", map[string]any{"commit_status": map[string]any{
		"key": key, "name": "Pipeline", "state": state, "url": "https://bitbucket.org/acme/web/pipelines/results/7",
		"links": map[string]any{"commit": map[string]any{"href": "https://api.bitbucket.org/2.0/repositories/acme/web/commit/" + fakeHeadFull}}}})
}

func pushHook(changes ...map[string]any) gp.WebhookRequest {
	return hook("repo:push", map[string]any{"push": map[string]any{"changes": changes}})
}

func ref(kind, name, hash string) map[string]any {
	return map[string]any{"type": kind, "name": name, "target": map[string]any{"hash": hash}}
}

func fixtures() conformance.Fixtures {
	writer := account(writerID, "writer")
	bot := account(botID, "bot")
	mention := []gp.AddressVia{gp.ViaMention}
	review := []gp.AddressVia{gp.ViaReviewRequest}
	bad := commentHook("comment_created", 1, "@paca-bot hi", writer, nil)
	bad.Headers["x-hub-signature"] = "sha256=" + hex.EncodeToString(make([]byte, 32))

	comment := func(name string, req gp.WebhookRequest, w conformance.Want) conformance.WebhookCase {
		w.Kind, w.SubjectKind, w.SubjectNumber = gp.EventComment, gp.SubjectChangeRequest, "1"
		return conformance.WebhookCase{Name: name, Request: req, Want: []conformance.Want{w}}
	}
	one := func(name string, req gp.WebhookRequest, w conformance.Want) conformance.WebhookCase {
		return conformance.WebhookCase{Name: name, Request: req, Want: []conformance.Want{w}}
	}
	dropped := func(name string, req gp.WebhookRequest) conformance.WebhookCase {
		return conformance.WebhookCase{Name: name, Request: req}
	}

	return conformance.Fixtures{
		Identity: fixtureIdentity, Repo: fixtureRepo,
		InvisibleRepo: gp.RepoRef{Host: host, FullPath: "acme/hidden"},
		RepoURL:       "https://bitbucket.org/acme/web.git", Candidates: []gp.IdentityRef{fixtureIdentity},
		ExpectedRepoPaths: []string{"acme/web", "acme/api", "acme/platform-infra"},

		ChangeRequest: "1", MissingCR: "999",
		ChangedFiles: []string{"src/main.go", "src/util.go", "docs/guide.md"},
		HeadSHA:      fakeHead, FailingCheckID: fakeHead + "|build-1",
		ThreadID: "101",
		Actors:   map[string]gp.Permission{writerID: gp.PermissionWrite, readerID: gp.PermissionRead, adminID: gp.PermissionAdmin},

		BadSignature: bad,
		Secrets:      []string{fakeSecret, fakeAccessToken, fakeReadToken, fakeNewToken, fakeAPIToken},
		Webhooks: []conformance.WebhookCase{
			comment("picked-mention", commentHook("comment_created", 1, "@{"+botID+"} fix the test", writer, nil),
				conformance.Want{Action: "created", RepoPath: "acme/web", ActorLogin: writerID, ActorKind: gp.ActorUser, Addressed: mention}),
			comment("typed-mention", commentHook("comment_created", 2, "hey @Paca-Bot.", writer, nil), conformance.Want{Addressed: mention}),
			comment("email-is-not-a-mention", commentHook("comment_created", 3, "mail dev@paca-bot.example", writer, nil), conformance.Want{}),
			comment("longer-handle-is-not-a-mention", commentHook("comment_created", 4, "@paca-bot-2 hi", writer, nil), conformance.Want{}),
			comment("other-account-mention", commentHook("comment_created", 5, "@{"+writerID+"} hi", writer, nil), conformance.Want{}),
			comment("edited-comment-is-not-addressed", commentHook("comment_updated", 6, "@paca-bot now", writer, nil), conformance.Want{Action: "edited"}),
			comment("own-comment-is-a-bot-action", commentHook("comment_created", 7, "done", bot, nil), conformance.Want{ActorLogin: botID, ActorKind: gp.ActorBot}),
			comment("inline-reply", commentHook("comment_created", 102, "agreed", writer, map[string]any{
				"parent": map[string]any{"id": 101}, "inline": map[string]any{"path": "src/main.go", "to": 3}}), conformance.Want{}),
			dropped("deleted-comment", commentHook("comment_created", 8, "x", writer, map[string]any{"deleted": true})),

			{Name: "opened-with-mention-and-review-request",
				Request: prHook("created", 3, map[string]any{"description": "@paca-bot please", "reviewers": []any{bot}}),
				Want: []conformance.Want{
					{Kind: gp.EventChangeRequest, Action: "opened", SubjectNumber: "3", Addressed: mention},
					{Kind: gp.EventReviewRequest, Action: "requested", SubjectNumber: "3", Addressed: review},
				}},
			{Name: "update-of-an-unknown-pr-with-the-bot-as-reviewer", Request: prHook("updated", 4, map[string]any{"reviewers": []any{bot}}),
				Want: []conformance.Want{
					{Kind: gp.EventChangeRequest, Action: "edited", SubjectNumber: "4"},
					{Kind: gp.EventReviewRequest, Action: "requested", Addressed: review},
				}},
			one("merged", prHook("fulfilled", 1, map[string]any{"state": "MERGED"}), conformance.Want{Kind: gp.EventChangeRequest, Action: "merged"}),
			one("declined", prHook("rejected", 1, map[string]any{"state": "DECLINED"}), conformance.Want{Kind: gp.EventChangeRequest, Action: "closed"}),
			one("approved", prHook("approved", 1, nil), conformance.Want{Kind: gp.EventReview, Action: "submitted", SubjectNumber: "1", ReviewState: "approved", ReviewCommitSHA: fakeHead}),
			one("changes-requested", prHook("changes_request_created", 1, nil), conformance.Want{Kind: gp.EventReview, ReviewState: "changes_requested"}),

			one("ci-failed", statusHook("build-1", "FAILED"), conformance.Want{Kind: gp.EventCheck, Action: "completed", CheckConclusion: "failure", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1"}),
			one("ci-stopped", statusHook("build-2", "STOPPED"), conformance.Want{Kind: gp.EventCheck, CheckConclusion: "cancelled"}),
			dropped("ci-running", statusHook("build-1", "INPROGRESS")),
			dropped("own-status", statusHook("paca-abc", "FAILED")),

			one("branch-created", pushHook(map[string]any{"old": nil, "new": ref("branch", "feat/x", fakeHeadFull)}), conformance.Want{Kind: gp.EventPush, Action: "created", ActorLogin: writerID}),
			one("branch-deleted", pushHook(map[string]any{"old": ref("branch", "old", fakeHeadFull), "new": nil}), conformance.Want{Kind: gp.EventPush, Action: "deleted"}),
			dropped("tag-push", pushHook(map[string]any{"old": nil, "new": ref("tag", "v1", fakeHeadFull)})),
			dropped("fork", hook("repo:fork", map[string]any{})),
			dropped("another-workspace", hook("repo:push", map[string]any{"repository": map[string]any{"full_name": "other/web"}})),
		},

		SetupHost:           host,
		SetupCompleteParams: map[string]string{fieldToken: fakeNewToken, fieldScope: "acme", fieldWebhookSecret: fakeSecret},

		MutationsAllowed: true,
		NewBranchHead:    "feat/new", BaseBranch: "main",
		File:        struct{ Ref, Path string }{Ref: "main", Path: "README.md"},
		SearchQuery: "package main",
		Reviewer:    readerID,
	}
}

// TestBitbucketProviderConformance runs the SDK's provider conformance suite
// against the adapter wired to a fake Bitbucket.
func TestBitbucketProviderConformance(t *testing.T) {
	conformance.Run(t, conformance.Harness{
		New: func(t *testing.T) gp.Provider {
			p, _, _ := seededProvider(t)
			return p
		},
		Fixtures: fixtures(),
	})
}
