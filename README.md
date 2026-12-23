# Bitbucket Cloud plugin for Paca (`com.paca.bitbucket`)

The Bitbucket Cloud provider for Paca's platform-neutral Git integration
(`gitprovider.v1`). Core owns the screens, triggers and agent runs; this plugin
answers the Bitbucket-specific questions. Backend only, no frontend.

**Bitbucket Data Center / Server is not supported.**

> **Status:** tested on Bitbucket Cloud with a repository access token. Atlassian
> API tokens are not yet tested. See [What has been tested](#what-has-been-tested).

> [!IMPORTANT]
> Paca gives `ENCRYPTION_KEY` only to plugins on its allowlist, and this plugin is
> not on the default one. Set this on the Paca API (it replaces the default, so
> keep the other entries):
>
> ```
> PLUGINS_ENCRYPTION_KEY_ALLOWLIST=com.paca.github,com.paca.gitlab,com.paca.smtp,com.paca.webhook,com.paca.bitbucket
> ```

## Connecting

In Paca's Git settings, choose Bitbucket Cloud and paste a token.

| | Access token (recommended) | Atlassian API token |
|---|---|---|
| Created in | Repository, project or workspace settings → Access tokens (project and workspace tokens need Premium) | id.atlassian.com → Security → API tokens, **with scopes** |
| Acts as | its own bot account | you |
| Form | token only | token + Atlassian e-mail |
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

**After connecting with an access token**, link each repository by typing
`workspace/repository`. Bitbucket does not let such a token list what it can
reach, so the repository picker stays empty, and access is checked at linking
time. To call an agent in a comment, type `@paca`. Bitbucket's `@` menu may not
offer the token's account.

The instance needs `ENCRYPTION_KEY` (64 hex characters); tokens and webhook
secrets are stored encrypted with it.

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

## What has been tested

Against bitbucket.org, with a repository access token and a private repository:

- Connecting with only the token, linking and unlinking a repository, webhook
  registration, delivery and removal.
- Creating a branch from a task; opening a pull request, editing its title,
  requesting a reviewer, squash merging; linking a pull request to its task by ID.
- Reading pull requests, changed files, diff, reviews, review threads, comments
  and files; checks and Pipelines logs.
- Commenting, reviewing with an inline comment, replying to and resolving a
  thread, requesting changes and approving.
- A typed `@paca` comment and a new commit on a pull request start agent runs
  (mention and automatic review).
- Git read and write credentials are issued.

Such a token is refused `GET /user` and **code search**, so code search does not
work with it.

Not yet tested on real Bitbucket:

1. Atlassian API tokens, and project or workspace access tokens, including
   listing repositories with them.
2. Starting an agent from CI failure, review feedback or a review request. The
   first two need a pull request opened by an agent.
3. Picking a mention from the `@` menu (`@{account_id}`).
4. Branch restrictions, draft pull requests, pull requests from forks.
5. Merge and rebase merge methods, agent status on a commit.
6. Long listings that need pagination, and pipelines with several steps.
