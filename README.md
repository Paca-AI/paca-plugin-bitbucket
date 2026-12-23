# Bitbucket Cloud plugin for Paca (`com.paca.bitbucket`)

The Bitbucket Cloud provider for Paca's platform-neutral Git integration
(`gitprovider.v1`). Core owns the screens, triggers and agent runs; this plugin
answers the Bitbucket-specific questions. Backend only, no frontend.

**Bitbucket Data Center / Server is not supported.**

> **Status: not yet tested against real Bitbucket.** It passes the SDK
> conformance suite against a fake written from Atlassian's documentation. See
> [Not verified against Bitbucket](#not-verified-against-bitbucket).

## Connecting

In Paca's Git settings, choose Bitbucket Cloud and fill in the token form.

| | Access token (recommended) | Atlassian API token |
|---|---|---|
| Created in | Repository, project or workspace settings → Access tokens (project and workspace tokens need Premium) | id.atlassian.com → Security → API tokens, **with scopes** |
| Acts as | its own bot account | you |
| Form | token + `workspace` or `workspace/repository` | token + Atlassian e-mail (workspace/repository optional) |
| Git user name (automatic) | `x-token-auth` | `x-bitbucket-api-token-auth` |

App passwords are deprecated by Atlassian and are not supported.

Access token permissions: Repositories **Admin**, Pull requests **Write**,
Webhooks **Read and write**, Pipelines **Read**.

API token scopes (each ends in `:bitbucket`): `read:user`, `read:workspace`,
`read:repository`, `write:repository`, `admin:repository`, `read:pullrequest`,
`write:pullrequest`, `read:webhook`, `write:webhook`, `delete:webhook`,
`read:pipeline`.

**Admin rights on the repository are required** to read who may do what there.
Without them nobody can start an agent with a comment or a review request
(CI failures and automatic reviews do not need the check).

Other fields:

* **Mention name**: what people type after `@` to call the agent. Picking the
  account from Bitbucket's own `@` menu works too.
* **Token expiry date**: Bitbucket does not report it, so Paca only warns if you
  enter it.
* **Read-only token**: optional; handed to agents that only need to clone.
* **Webhook secret**: optional. Paca registers webhooks itself and generates a
  secret. Set your own only if you will add the webhook by hand.

The instance needs `ENCRYPTION_KEY` (64 hex characters); tokens and webhook
secrets are stored encrypted with it.

### Webhook by hand

Repository settings → Webhooks: paste the URL Paca shows, set the same secret,
and select: repository push, build status created and updated; pull request
created, updated, merged, declined, approved, changes request created, comment
created and updated.

## What works differently on Bitbucket

| Feature | Behaviour |
|---|---|
| Issues | Atlassian removed the issue tracker in August 2026: no issue reads, lists or issue triggers. |
| Labels, assignees | Pull requests have neither. Label and assignment triggers are not offered; labels passed when opening a pull request are ignored. |
| Reactions, re-running CI | Not offered: the REST API has no endpoint for either. |
| Reviews | Emulated: inline comments are posted one by one, then the summary, then approve / request changes. A submitted review is only a participant's state, without a body. |
| Users | Identified by Atlassian account id (or UUID), because nicknames are not unique. That id is what Paca shows as the login. |
| Draft, merge | `rebase` merges as *rebase, then fast-forward*. The merge API takes no expected head, so it is compared just before merging. |
| Declined pull requests | Cannot be reopened. |
| CI | Commit build statuses (Pipelines and external CI). Logs exist only for Pipelines; other checks show their description and link. |
| Files | Text only: the plugin host passes response bodies as text. |
| Status on the pull request | A build status whose key starts with `paca-` (ignored as a CI result). |
| `pullrequest:updated` | Does not say what changed, so the plugin keeps the last seen state of each pull request. For one opened before the webhook existed, the first update cannot tell whether commits were pushed. |

## Security notes

* Deliveries must carry a valid `X-Hub-Signature` (HMAC-SHA256). Event ids come
  from the signed body, so a replay with a new request id is not a new event.
  Bitbucket signs no timestamp; de-duplication is core's.
* Pagination cursors are followed only below `api.bitbucket.org/2.0` and the
  repository in question, so a token cannot be sent elsewhere.
* Credentials are static: Bitbucket cannot mint narrower, short-lived tokens.
* Deleting a connection forgets the token here; revoke it on Bitbucket.

## Building and testing

Needs Go 1.24+ and TinyGo 0.41.

```bash
cd backend
go test ./...
tinygo build -target=wasip1 -buildmode=c-shared -o backend.wasm .
```

The tests run the SDK conformance suite against an in-process fake Bitbucket.

## Not verified against Bitbucket

Nothing here has talked to bitbucket.org. Check these first on a sandbox
workspace:

1. **Access tokens and admin endpoints.** That a repository, project or
   workspace access token may call
   `/workspaces/{ws}/permissions/repositories/{repo}`, branch restrictions and
   webhook management. If the first is refused, no one can start an agent with
   that kind of token.
2. **Access tokens and `GET /user`.** If it is refused, the bot's account id is
   learned from its first comment or pull request; until then only a typed
   `@name` is recognised.
3. **Repository access tokens** listing and reading their repository, and the
   `role=member` / `role=contributor` filters with any access token.
4. **The mention format** `@{account_id}` in comment text.
5. **Webhook payloads**, above all `commit_status` (whether it carries
   `refname`, and the form of its commit link), and `reviewers` / `draft` on
   pull request events.
6. **Commit hashes**: that pull request payloads use 12-character hashes and
   that build statuses accept them.
7. **Pagination links** of the diffstat after its redirect (a link using
   repository UUIDs would be refused as a cursor).
8. **Code search** with an access token (Atlassian documents that some
   authentication methods are refused).
9. **Pipeline logs**: matching a status URL to a run by build number, the
   redirect to log storage, and the `Range` header.
10. The migration and store against Paca's plugin database runtime (the SQL was
    checked on a plain PostgreSQL 16 only), and loading the WASM module in Paca.
