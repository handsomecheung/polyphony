# ghbridge

ghbridge lets agents list, create, update, close, and comment on GitHub issues and open pull requests from existing branches. The service authenticates each agent, checks the repository and operation against its grants, and makes the GitHub request as a GitHub App.

## HTTP API

The OpenAPI document is available at `/openapi.json`. All API operations require `Authorization: Bearer <agent-token>`. Writes accept JSON.

Routes share the prefix `/v1/repos/{owner}/{repo}`. Repository names are case-insensitive.

| Operation ID | Method and path | Input | Success |
|---|---|---|---|
| `list_issues` | `GET /issues` | Optional query parameters `labels`, `page`, and `per_page` | `200` |
| `create_issue` | `POST /issues` | Required `title`, optional Markdown `body` and `labels` | `201` |
| `update_issue` | `PATCH /issues/{number}` | Required `issue_version` and at least one of `title`, `body`, or `labels`. An empty string clears the body. Omitted fields retain their values. | `200` |
| `close_issue` | `POST /issues/{number}/close` | Required `reason`, either `completed` or `not_planned`. For issues with a workflow status, `completed` requires `status:verified-prod` and returns `422` before that point. Closed issues return their current state and reason. | `200` |
| `create_issue_comment` | `POST /issues/{number}/comments` | Required nonblank Markdown `body` | `201` |
| `create_pull_request` | `POST /pulls` | Required `title`, `head`, and `base`. Optional Markdown `body` and `draft`, which defaults to `true`. Both branches must already exist in the target repository. | `201` |

Issue and pull request objects include `kind`, `repository`, `number`, `url`, `title`, and `state`. Issues also have `state_reason`, `labels`, and `issue_version`. Pull requests also have `head`, `base`, and `draft`.

`list_issues` returns `issues` and a nullable `next_page`. Each issue includes its Markdown `body` for fingerprint matching. Use `?labels=status:ready-for-qa-dev` for Dev QA, `?labels=status:ready-for-qa-prod` for production QA, and `?labels=status:verified-prod` for issues awaiting administrator closure. Multiple comma-separated labels require all those labels. Keep the filters and page size when using `next_page`, and continue until it is `null`. An empty page can occur when a GitHub page contains only pull requests. [GitHub issue listing](https://docs.github.com/en/rest/issues/issues#list-repository-issues)

`create_issue` defaults the issue to the `status:needs-triage` label when no `status:*` label is supplied. New issues may explicitly start in `status:needs-triage` or `status:needs-human`; creating an issue with `status:needs-fix` is rejected. Every issue should keep exactly one `status:*` label.

`create_issue_comment` returns the comment's `id`, `url`, and `body`, with `number` identifying the target issue. For example, send `{"body":"Dev QA passed (environment: https://dev.example.org)"}`.

Send `labels` as an array of label names, such as `["source:checker-agent", "app:web"]`. On an update, the array replaces all current labels. Omit it to keep them, or send `[]` to clear them. Use the labels defined in the [issue label workflow](code/ISSUE-LABEL-WORKFLOW.md). On update, ghbridge converts the legacy `source:muse` label to `source:checker-agent`. Other undefined labels return `422 invalid_request` before any GitHub request. If a defined label does not exist in the repository, `ghbridge` creates it automatically with its workflow color and description before writing the issue. `ghbridge` also validates `status:*` transitions, keeps at most one `status:*` label, and reserves `status:needs-triage` to `status:needs-fix` for humans on GitHub.

Every `update_issue` request requires the `issue_version` from the issue you used to prepare the change. This replaces `old_status`. Copy the value from `list_issues`, `create_issue`, or the previous successful update. It identifies the repository, issue number, title, body, state, state reason, and full set of label names. Label order and comments do not affect it.

ghbridge compares the supplied version with the latest GitHub issue under the issue lock. A missing or malformed version returns `422 invalid_request`. A mismatch returns `409 issue_conflict` before label creation or the GitHub PATCH. Read the issue again and reassess the change before retrying. If all checked values return to their original values, the original version matches again.

For workflow issues, use `Related issue: #123` in the PR description to keep the issue open after merge. Opening or updating a PR triggers Dev deployment without human review. CI/CD moves the issue from `status:in-progress` to `status:ready-for-qa-dev` after health checks pass. After the Checker Agent sets `status:verified-dev`, the coding agent requests human review and sets `status:in-review`. Only after approval may the PR merge into `master` and deploy to production for another verification. If review leads to changes, return to `status:in-progress` before updating the PR for another Dev check. An administrator reviews the results and closes the issue on GitHub after `status:verified-prod`. If the repository has existing `status:ready-for-qa` or `status:verified` labels, rename them on GitHub to `status:ready-for-qa-dev` and `status:verified-dev` so the Dev filters find those issues.

Errors include `code`, `message`, and `request_id`. Some have a `details` object. `pull_request_already_exists` includes the existing PR number and URL. `X-Request-ID` identifies the individual HTTP request in the service log.

For a `502 github_auth_failed` returned after GitHub rejects an installation token request, check `details.github_status` or the audit log. With `401`, verify the App client ID in `config.json` and compare the mounted PEM's fingerprint with an active key for that App. With `404`, verify the installation ID. With `403` or `422`, check the installation's repository access and approved permissions. [GitHub App installation tokens](https://docs.github.com/en/rest/apps/apps#create-an-installation-access-token-for-an-app) · [Verifying private keys](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/managing-private-keys-for-github-apps#verifying-private-keys)

### Retries

Each request is a new operation. For `429 rate_limited`, wait for `Retry-After` before retrying. If a write returns `503 outcome_unknown` or the client loses the response, check GitHub before resending. Repeating an issue or comment creation can create a duplicate. Repeating an edit or close can affect changes made since the original request.

### Examples

Set `GHBRIDGE_AGENT_TOKEN` to your agent's token and replace the example repository and issue number with your own. The PATCH example uses `jq` to extract the issue version and build the request body.

```bash
repo_url='http://127.0.0.1:8080/v1/repos/example/project'

curl --fail-with-body "$repo_url/issues" \
  -H "Authorization: Bearer ${GHBRIDGE_AGENT_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"title":"Document the setup","body":"Describe the GitHub App permissions."}'

curl --fail-with-body --get "$repo_url/issues" \
  -H "Authorization: Bearer ${GHBRIDGE_AGENT_TOKEN}" \
  --data-urlencode 'labels=status:ready-for-qa-dev'

# Use the version from the issue you reviewed, here on the first page.
issue_version=$(curl --fail-with-body --get "$repo_url/issues" \
  -H "Authorization: Bearer ${GHBRIDGE_AGENT_TOKEN}" \
  | jq -er '.issues[] | select(.number == 123) | .issue_version')

curl --fail-with-body -X PATCH "$repo_url/issues/123" \
  -H "Authorization: Bearer ${GHBRIDGE_AGENT_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d "$(jq -n --arg version "$issue_version" '{issue_version: $version, title: "Document the setup process"}')"

curl --fail-with-body "$repo_url/issues/123/comments" \
  -H "Authorization: Bearer ${GHBRIDGE_AGENT_TOKEN}" \
  -H 'Content-Type: application/json' \
  --data-raw '{"body":"Dev QA passed (environment: https://dev.example.org)"}'
```

## Setup

1. Create a GitHub App with repository permissions **Issues: Read and write** and **Pull requests: Read and write**. Install it on the selected repositories and generate its private key. [GitHub App authentication](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation)
2. Configure [config.json](config.json) with the GitHub App client ID, quoted repository and installation IDs, and agent grants. Store agent tokens in Vaultwarden and use Tacet references in the checked-in file.
3. Attach the GitHub App key as `private-key.pem` to the Vaultwarden item `ghbridge` in `Default/DevOps/Koishi`. Run `./build.sh`, then `./deploy.sh`. The deployment reads `config.json` from this directory and mounts the rendered configuration and private key through a Kubernetes Secret. The service is reachable inside Koishi at `http://ghbridge.default`. A local client can use `kubectl -n default port-forward service/ghbridge 8080:80`. Restart the deployment after rotating credentials so the app reloads the configuration.

The public HTTPS endpoint is `https://ghbridge.<domain>`. The Checker Agent calls it with its configured Bearer token. Homepage lists GHBridge under **Tool** and links to `/docs`.

### Local development

From `ghbridge/code` with Go 1.25.4 or newer:

```bash
go test ./...

export GHBRIDGE_CONFIG=/absolute/path/to/ghbridge-config.json
export GHBRIDGE_GITHUB_KEY=/absolute/path/to/github-app.pem
GHBRIDGE_LISTEN_ADDR=127.0.0.1:8080 go run .
```

The server listens on port 8080 by default. Set `GHBRIDGE_LISTEN_ADDR` to bind a different address. Swagger UI is available at `/docs` and ReDoc at `/redoc`. Swagger UI links to the [issue label workflow](code/ISSUE-LABEL-WORKFLOW.md) at `/docs/issue-label-workflow`.

The Kubernetes deployment uses one service replica. Issue edits and closes through this process are serialized for each issue. Direct changes on GitHub can still overlap with them.
