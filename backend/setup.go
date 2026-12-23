package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Identity setup is a token form: nothing is created on Bitbucket and no
// browser round trip is needed. Two kinds of token work:
//   - an access token of a repository, project or workspace (it acts as its own
//     bot account), entered without an e-mail;
//   - an Atlassian API token with scopes, entered with the account's e-mail.
//
// App passwords are deprecated by Atlassian and not supported.
const (
	fieldEmail         = "email"
	fieldToken         = "token"
	fieldReadToken     = "read_token"
	fieldScope         = "scope_path"
	fieldHandle        = "handle"
	fieldExpires       = "expires_on"
	fieldWebhookSecret = "webhook_secret"

	defaultHandle       = "paca"
	minWebhookSecretLen = 16
	setupSessionLife    = time.Hour
)

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

const setupPrompt = "Connect Bitbucket Cloud with one of:\n" +
	"• an access token (Repository, Project or Workspace settings → Access tokens) with Repositories: Admin, " +
	"Pull requests: Write, Webhooks: Read and write, Pipelines: Read. Leave the e-mail empty.\n" +
	"• an API token with scopes (id.atlassian.com → Security → API tokens) plus your Atlassian e-mail. Scopes: " +
	"read:user, read:workspace, read:repository, write:repository, admin:repository, read:pullrequest, " +
	"write:pullrequest, read:webhook, write:webhook, delete:webhook, read:pipeline (all \":bitbucket\").\n" +
	"Admin rights on the repository are needed to check who may start an agent."

// BeginIdentitySetup implements gp.Provider.
func (p *bbProvider) BeginIdentitySetup(_ context.Context, req gp.BeginSetupRequest) (gp.SetupStep, error) {
	if !strings.EqualFold(strings.TrimSpace(req.Host), host) {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "only %s is supported (Bitbucket Data Center is not)", host)
	}
	if req.Scope != gp.SetupShared && req.Scope != gp.SetupAgent {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "scope must be shared or agent")
	}
	if req.WebhookURL == "" {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "webhook_url is required")
	}
	state, err := randomHex(24)
	if err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not generate state")
	}
	if err := p.store.saveSetup(setupSession{State: state, Scope: string(req.Scope), ExpiresAt: p.now().Add(setupSessionLife)}); err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not start setup")
	}
	return gp.SetupStep{
		Kind: gp.StepTokenForm, Prompt: setupPrompt, State: state,
		Form: []gp.FormField{
			{Name: fieldToken, Label: "Token", Secret: true, Required: true, Help: "An access token or an API token with the scopes above."},
			{Name: fieldEmail, Label: "Atlassian e-mail", Help: "Only for an API token. Leave empty for an access token."},
			{Name: fieldScope, Label: "Workspace or repository", Help: "\"workspace\" or \"workspace/repository\". Required for an access token; optional limit for an API token."},
			{Name: fieldHandle, Label: "Mention name", Help: "What people type after @ to call the agent in a comment."},
			{Name: fieldExpires, Label: "Token expiry date", Help: "YYYY-MM-DD. Bitbucket does not report it; Paca warns before it passes."},
			{Name: fieldReadToken, Label: "Read-only token", Secret: true, Help: "Optional, same type as the token: handed to agents that only need to clone."},
			{Name: fieldWebhookSecret, Label: "Webhook secret", Secret: true, Help: "Optional, at least 16 characters. Set it only to register webhooks by hand."},
		},
	}, nil
}

var handleStripRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeHandle(s string) string {
	return strings.Trim(handleStripRe.ReplaceAllString(strings.TrimSpace(s), "-"), "-.")
}

// CompleteIdentitySetup implements gp.Provider.
func (p *bbProvider) CompleteIdentitySetup(_ context.Context, req gp.CompleteSetupRequest) (gp.Identity, error) {
	var none gp.Identity
	param := func(k string) string { return strings.TrimSpace(req.Params[k]) }
	rec := identityRecord{
		Email: param(fieldEmail), Token: param(fieldToken), ReadToken: param(fieldReadToken),
		WebhookSecret: param(fieldWebhookSecret), Handle: sanitizeHandle(param(fieldHandle)),
	}
	if strings.TrimSpace(req.State) == "" || rec.Token == "" {
		return none, gp.Errorf(gp.CodeValidation, "state and token are required")
	}
	if rec.WebhookSecret == "" {
		secret, err := randomHex(32)
		if err != nil {
			return none, gp.Errorf(gp.CodeInternal, "could not generate a webhook secret")
		}
		rec.WebhookSecret = secret
	} else if len(rec.WebhookSecret) < minWebhookSecretLen {
		return none, gp.Errorf(gp.CodeValidation, "the webhook secret must be at least %d characters", minWebhookSecretLen)
	}
	if scope := strings.Trim(param(fieldScope), "/"); scope != "" {
		ws, slug, hasRepo := strings.Cut(scope, "/")
		if !segmentOK(ws) || (hasRepo && !segmentOK(slug)) {
			return none, gp.Errorf(gp.CodeValidation, "expected workspace or workspace/repository")
		}
		rec.Workspace, rec.Repo = ws, slug
	}
	if rec.Email == "" && rec.Workspace == "" {
		return none, gp.Errorf(gp.CodeValidation, "an access token needs its workspace or workspace/repository; an API token needs the Atlassian e-mail")
	}
	if d := param(fieldExpires); d != "" {
		t, err := time.Parse("2006-01-02", d)
		if err != nil {
			return none, gp.Errorf(gp.CodeValidation, "the expiry date must be YYYY-MM-DD")
		}
		rec.ExpiresAt = t.Add(24*time.Hour - time.Second)
	}
	s, err := p.store.loadSetup(req.State)
	if err != nil || s.Completed || !p.now().Before(s.ExpiresAt) {
		return none, gp.Errorf(gp.CodeForbidden, "unknown or expired setup state")
	}
	if err := p.validateToken(&rec); err != nil {
		return none, err
	}
	claimed, err := p.store.claimSetup(s.State)
	if err != nil {
		return none, gp.Errorf(gp.CodeInternal, "could not record setup progress")
	}
	if !claimed {
		return none, gp.Errorf(gp.CodeForbidden, "this setup was already completed")
	}
	id, err := p.store.createIdentity(rec)
	if err != nil {
		return none, gp.Errorf(gp.CodeInternal, "could not store the Bitbucket identity")
	}
	rec.ID = id
	return identityOf(rec), nil
}

// validateToken proves the token works and fills in who it is. A rejected token
// is a validation error: the user mistyped it or gave it too few scopes.
func (p *bbProvider) validateToken(rec *identityRecord) error {
	rejected := func(err error) error {
		e := gp.AsError(err)
		if e.Code == gp.CodeForbidden || e.Code == gp.CodeNotFound {
			return gp.Errorf(gp.CodeValidation, "Bitbucket rejected the token (%s). Check the token, its scopes and the workspace or repository", e.Message)
		}
		return err
	}
	api := rec.api()
	var me bbAccount
	err := api.get("/user", &me)
	if err != nil && rec.Email != "" {
		return rejected(err)
	}
	// Access tokens are not guaranteed to be able to ask who they are.
	if err == nil {
		rec.AccountID, rec.UUID = me.AccountID, me.UUID
	}
	if rec.Handle == "" {
		rec.Handle = sanitizeHandle(me.Nickname)
	}
	if rec.Handle == "" {
		rec.Handle = defaultHandle
	}
	switch {
	case rec.Repo != "":
		if err := api.get("/repositories/"+rec.Workspace+"/"+rec.Repo, nil); err != nil {
			return rejected(err)
		}
	case rec.Workspace != "":
		if err := api.get("/repositories/"+rec.Workspace+"?pagelen=1&role=member", nil); err != nil {
			return rejected(err)
		}
	}
	switch {
	case rec.Email != "":
		rec.Name = "API token · " + me.DisplayName
		if rec.Workspace != "" {
			rec.Name += " · " + strings.Trim(rec.Workspace+"/"+rec.Repo, "/")
		}
	default:
		rec.Name = "Access token · " + strings.Trim(rec.Workspace+"/"+rec.Repo, "/")
	}
	return nil
}

func identityOf(rec identityRecord) gp.Identity {
	kind := gp.IdentityBotUser
	if rec.Email != "" {
		kind = gp.IdentityToken
	}
	return gp.Identity{
		Ref:  gp.IdentityRef{ID: rec.ID, Handle: rec.Handle},
		Host: host, Kind: kind, DisplayName: rec.Name, ExpiresAt: rec.ExpiresAt,
	}
}

// DeleteIdentity implements gp.IdentityDeleter: forget the tokens here. They
// stay valid on Bitbucket until revoked there.
func (p *bbProvider) DeleteIdentity(_ context.Context, req gp.DeleteIdentityRequest) (gp.Empty, error) {
	if err := p.store.deleteIdentity(req.Identity.ID); err != nil {
		return gp.Empty{}, gp.Errorf(gp.CodeInternal, "could not delete the identity")
	}
	return gp.Empty{}, nil
}
