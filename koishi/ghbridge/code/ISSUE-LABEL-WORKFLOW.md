# GitHub issue label workflow

Muse discovers and verifies issues. Coding agents claim issues, implement fixes, and open pull requests. CI/CD deploys the fix to Dev and hands it back to Muse for verification.

## Labels

Every issue in this workflow has exactly one `status:*` label. Replace the current status in a single label update and preserve the other labels unless the operation explicitly changes them.

| Status | Meaning |
| --- | --- |
| `status:needs-triage` | Default initial state for a newly created issue; awaits human triage and confirmation |
| `status:needs-fix` | Open for a coding agent to claim or retry |
| `status:in-progress` | Claimed by a coding agent working on a branch |
| `status:in-review` | Pull request opened and awaiting deployment to Dev |
| `status:ready-for-qa` | Dev deployment passed health checks and awaits Muse |
| `status:verified` | Muse verified the fix and the pull request awaits merge |
| `status:needs-human` | Automation is paused for human intervention |

### Allowed status transitions

Agents must use one of these transitions. `ghbridge` rejects other status changes with `422 invalid_request`. The `status:needs-triage` to `status:needs-fix` transition is currently reserved for humans applying the label directly on GitHub; `ghbridge` rejects attempts by agents with `403 forbidden`.

| From | Allowed next statuses |
| --- | --- |
| `status:needs-triage` | `status:needs-fix` (human-only, directly on GitHub), `status:needs-human` |
| `status:needs-fix` | `status:in-progress`, `status:needs-human` |
| `status:in-progress` | `status:in-review`, `status:needs-fix`, `status:needs-human` |
| `status:in-review` | `status:ready-for-qa`, `status:needs-human` |
| `status:ready-for-qa` | `status:verified`, `status:needs-fix`, `status:needs-human` |
| `status:verified` | Terminal; agents cannot transition out |
| `status:needs-human` | Terminal; agents cannot transition out |

| Label | Rule |
| --- | --- |
| `source:muse` | Add when Muse creates the issue. Keep it for the lifetime of the issue. |
| `app:<project>` | Route the issue to the affected monorepo project, such as `app:web`, `app:api`, or `app:shared`. Adjust the routing label if the affected project changes. |
| `attempt:1`, `attempt:2` | Count coding-agent claims. No attempt label means zero attempts. Keep only the current attempt label and increment it at claim time. Allow at most two automated attempts. |
| `manual-only` | Mark high-risk work, including authentication, database, and billing changes. Keep the label and leave the work to a human. |

Only labels defined in this workflow are accepted when creating or updating issues: the seven `status:*` labels, `source:muse`, `app:<project>` with a lowercase project slug, `attempt:1`, `attempt:2`, and `manual-only`. `ghbridge` rejects any other label with `422 invalid_request` before making a GitHub request. If one of these defined labels does not exist in the repository yet, `ghbridge` creates it automatically with the matching workflow color and description before creating or updating the issue.

## Coordination

- Check the current issue state before acting. Leave issues with `manual-only` or `status:needs-human` to humans. Missing permissions or requirements that need a human decision are grounds for escalation.
- New issues start in `status:needs-triage`. `ghbridge` adds that status by default when creating an issue from the API, cleans up duplicate `status:*` labels so only one remains, and rejects attempts to create an issue with `status:needs-fix`.
- With ghbridge, send the full desired `labels` array in one issue update. Start from the current labels and verify that the response shows the intended status and attempt before proceeding.
- A single label update preserves status exclusivity. For concurrent workers, serialize the read, eligibility check, and write per issue through the caller or orchestrator. ghbridge accepts label replacement without a precondition on the previous status, so a successful update alone cannot establish which worker won a concurrent claim.
- Keep repairs within the routed project. For example, scope an `app:web` fix to `apps/web/`. Explain any necessary shared-package changes in the pull request.

## Muse discovers an issue

1. Use `GET /v1/repos/{owner}/{repo}/issues` to look for the fingerprint in open issue bodies. Follow `next_page` until you find a match or reach the end. If a match exists, add the latest findings as a comment and stop. Leave matching issues on human hold untouched. When discovery runs concurrently, serialize the lookup and creation for each fingerprint.
2. If there is no match, create an issue with the fingerprint, `source:muse`, the appropriate `app:<project>`, and `status:needs-triage` (or omit the status label, since ghbridge defaults new issues to `status:needs-triage`). Do not create issues directly with `status:needs-fix`. For high-risk work, use `status:needs-human` and `manual-only` in place of `status:needs-triage`.

## Human triage

A human reviews issues in `status:needs-triage`, confirms the scope, and moves the issue directly on GitHub:

1. Move `status:needs-triage` to `status:needs-fix` when a coding agent should implement the fix.
2. Move `status:needs-triage` to `status:needs-human` when the work needs human implementation or further human decisions.
3. Agents must not perform the `status:needs-triage` to `status:needs-fix` transition through ghbridge. This transition is temporarily allowed only when a human edits the labels on GitHub.

## Coding agent claims and fixes an issue

1. Poll only open issues with `status:needs-fix` and without `manual-only`. Do not claim issues in `status:needs-triage`. If the issue has reached two attempts, move it to `status:needs-human`, comment that the retry budget is exhausted, and stop.
2. Claim the issue before working on a branch. In one label update, replace `status:needs-fix` with `status:in-progress` and replace any old `attempt:*` with the incremented attempt.
3. Open a pull request with `Fixes #<issue_number>` in its description. After creation succeeds, replace `status:in-progress` with `status:in-review` and post the pull request URL as an issue comment.
4. If tests fail, context is missing, or the run times out before handoff, comment with the failure reason. Replace `status:in-progress` with `status:needs-fix` if another automatic attempt is available. Use `status:needs-human` when the retry budget is exhausted or a blocker requires human intervention.

## CI/CD hands off to QA

1. For an issue in `status:in-review`, deploy the associated pull request to Dev and wait for the deployment to pass its health checks.
2. On the associated issue, post the Dev or preview URL as a comment, then replace `status:in-review` with `status:ready-for-qa`.

## Muse verifies the fix

1. List issues with `?labels=status:ready-for-qa`. Use the Dev or preview URL from the issue comments to reproduce the original scenario and verify the fix. Post verification comments through `POST /v1/repos/{owner}/{repo}/issues/{number}/comments`.
2. On success, comment `Muse QA passed (environment: <dev_url>)` and replace `status:ready-for-qa` with `status:verified`.
3. On failure, comment with the error, HTTP status code if applicable, or observed reproduction details. Replace `status:ready-for-qa` with `status:needs-fix` if fewer than two attempts have been used. Use `status:needs-human` if the retry budget is exhausted or a blocker requires human intervention. The next coding agent increments the attempt counter when it claims the issue.

## Merge and close

After verification, a human or authorized merge automation may merge the pull request. The issue closes through GitHub when the linked pull request is merged into the default branch, or a human closes it manually. Agents must never close issues directly, including through ghbridge's close endpoint. [GitHub closing keywords](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue#linking-a-pull-request-to-an-issue-using-a-keyword)
