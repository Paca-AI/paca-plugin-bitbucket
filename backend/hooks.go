package main

import (
	"context"
	"net/url"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// hookEvents are the deliveries the webhook parser understands.
var hookEvents = []string{
	"repo:push", "repo:commit_status_created", "repo:commit_status_updated",
	"pullrequest:created", "pullrequest:updated", "pullrequest:fulfilled", "pullrequest:rejected",
	"pullrequest:approved", "pullrequest:changes_request_created",
	"pullrequest:comment_created", "pullrequest:comment_updated",
}

type bbHook struct {
	UUID string `json:"uuid"`
	URL  string `json:"url"`
}

// EnsureWebhook implements gp.WebhookManager: a hook already pointing at the URL
// is updated instead of duplicated. It needs admin rights on the repository.
func (p *bbProvider) EnsureWebhook(_ context.Context, req gp.EnsureWebhookRequest) (gp.WebhookRef, error) {
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return gp.WebhookRef{}, gp.Errorf(gp.CodeValidation, "url must be an absolute http(s) URL")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.WebhookRef{}, err
	}
	body := map[string]any{"description": "Paca", "url": u.String(), "active": true, "secret": rec.WebhookSecret, "events": hookEvents}
	api := rec.api()
	hooks, err := allPages[bbHook](api, repo+"/hooks?pagelen=100")
	if err != nil {
		return gp.WebhookRef{}, err
	}
	for _, h := range hooks {
		if h.URL == u.String() {
			if err := api.send("PUT", repo+"/hooks/"+url.PathEscape(h.UUID), body, nil); err != nil {
				return gp.WebhookRef{}, err
			}
			return gp.WebhookRef{ID: h.UUID}, nil
		}
	}
	var made bbHook
	if err := api.send("POST", repo+"/hooks", body, &made); err != nil {
		return gp.WebhookRef{}, err
	}
	if made.UUID == "" {
		return gp.WebhookRef{}, gp.Errorf(gp.CodeInternal, "Bitbucket returned no webhook id")
	}
	return gp.WebhookRef{ID: made.UUID}, nil
}

// RemoveWebhook implements gp.WebhookManager. A hook already gone is fine.
func (p *bbProvider) RemoveWebhook(_ context.Context, req gp.RemoveWebhookRequest) (gp.Empty, error) {
	id := req.Webhook.ID
	if !segmentOK(strings.Trim(id, "{}")) {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "webhook id is required")
	}
	rec, repo, err := p.target(req.Target)
	if err != nil {
		return gp.Empty{}, err
	}
	err = rec.api().send("DELETE", repo+"/hooks/"+url.PathEscape(id), nil, nil)
	if err != nil && gp.AsError(err).Code != gp.CodeNotFound {
		return gp.Empty{}, err
	}
	return gp.Empty{}, nil
}
