# GitHub issue label workflow

The Checker Agent discovers issues. Coding agents claim issues, implement fixes, and open pull requests. CI/CD deploys the fix to Dev for the Checker Agent to verify. A human reviews the code before merge. CI/CD then deploys to production for the Checker Agent to verify again. An administrator closes the issue after production verification.

## Labels

Every issue in this workflow has exactly one `status:*` label. Replace the current status in a single label update and preserve the other labels unless the operation explicitly changes them.

| Status | Meaning |
| --- | --- |
| `status:needs-triage` | Default initial state for a newly created issue; awaits human triage and confirmation |
| `status:needs-fix` | Open for a coding agent to claim or retry |
| `status:in-progress` | Coding agent is working on the fix or CI/CD is deploying it to Dev |
| `status:ready-for-qa-dev` | Dev deployment passed health checks and awaits the Checker Agent |
| `status:verified-dev` | Checker Agent verified the fix on Dev and the pull request awaits a review request |
| `status:in-review` | Human code review requested after Dev verification |
| `status:ready-for-qa-prod` | Production deployment passed health checks and awaits the Checker Agent |
| `status:verified-prod` | Checker Agent verified the fix in production and the issue awaits administrator closure |
| `status:needs-human` | Automation is paused for human intervention |

### Allowed status transitions

Agents must use one of these transitions. `ghbridge` rejects other status changes with `422 invalid_request`. The `status:needs-triage` to `status:needs-fix` transition is currently reserved for humans applying the label directly on GitHub; `ghbridge` rejects attempts by agents with `403 forbidden`.

| From | Allowed next statuses |
| --- | --- |
| `status:needs-triage` | `status:needs-fix` (human-only, directly on GitHub), `status:needs-human` |
| `status:needs-fix` | `status:in-progress`, `status:needs-human` |
| `status:in-progress` | `status:ready-for-qa-dev`, `status:needs-fix`, `status:needs-human` |
| `status:ready-for-qa-dev` | `status:verified-dev`, `status:needs-fix`, `status:needs-human` |
| `status:verified-dev` | `status:in-review`, `status:needs-human` |
| `status:in-review` | `status:in-progress`, `status:ready-for-qa-prod`, `status:needs-human` |
| `status:ready-for-qa-prod` | `status:verified-prod`, `status:needs-human` |
| `status:verified-prod` | Terminal; agents cannot transition out |
| `status:needs-human` | Terminal; agents cannot transition out |

| Label | Rule |
| --- | --- |
| `source:checker-agent` | Add when the Checker Agent creates the issue. Keep it for the lifetime of the issue. |
| `app:<project>` | Route the issue to the affected monorepo project, such as `app:web`, `app:api`, or `app:shared`. Adjust the routing label if the affected project changes. |
| `attempt:1`, `attempt:2` | Count coding-agent claims. No attempt label means zero attempts. Keep only the current attempt label and increment it at claim time. Allow at most two automated attempts. |
| `manual-only` | Mark high-risk work, including authentication, database, and billing changes. Keep the label and leave the work to a human. |

Use the nine `status:*` labels and the other labels listed above. Use a lowercase project slug for `app:<project>`. After converting the legacy source label on updates, ghbridge rejects undefined labels with `422 invalid_request` before making a GitHub request. If one of these defined labels does not exist in the repository yet, `ghbridge` creates it automatically with the matching workflow color and description before creating or updating the issue.

Use `source:checker-agent` for new issues. When an update includes the former `source:muse` label, ghbridge replaces it with `source:checker-agent`. Search filters match the labels currently on GitHub, so include both names in separate searches during migration.

For existing issues, ghbridge treats the former `status:awaiting-dev-deploy` as `status:in-progress` when checking transitions. Use `status:in-progress` in new writes. If CI/CD previously used a label filter for Dev deployment, switch to PR events. An issue can be in progress before any code is ready to deploy.

For existing issues, ghbridge interprets `status:ready-for-qa` and `status:verified` as their Dev equivalents when checking transitions. Use the new names in writes and search filters. Rename the two labels on GitHub to include existing issues in searches for `status:ready-for-qa-dev` and `status:verified-dev`.

## Coordination

- Check the current issue state before acting. Leave issues with `manual-only` or `status:needs-human` to humans. Missing permissions or requirements that need a human decision are grounds for escalation.
- New issues start in `status:needs-triage`. `ghbridge` adds that status by default when creating an issue from the API, cleans up duplicate `status:*` labels so only one remains, and rejects attempts to create an issue with `status:needs-fix`.
- Include the `issue_version` from the issue you read in every ghbridge update. When changing labels, send the full desired `labels` array and verify the returned status and attempt. Use the returned version for the next update. Posting a comment leaves the version valid.
- Under the issue lock, ghbridge checks the title, body, state, state reason, and all label names. If two workers claim the same issue through one ghbridge process, the first successful claim changes the version and the second gets `409 issue_conflict`. On conflict, fetch the issue again and reassess eligibility before acting. Direct GitHub edits can overlap with the check and write.
- Keep repairs within the routed project. For example, scope an `app:web` fix to `apps/web/`. Explain any necessary shared-package changes in the pull request.

## Checker Agent discovers an issue

1. Use `GET /v1/repos/{owner}/{repo}/issues` to look for the fingerprint in open issue bodies. Follow `next_page` until you find a match or reach the end. If a match exists, add the latest findings as a comment and stop. Leave matching issues on human hold untouched. When discovery runs concurrently, serialize the lookup and creation for each fingerprint.
2. If there is no match, create an issue with the fingerprint, `source:checker-agent`, the appropriate `app:<project>`, and `status:needs-triage` (or omit the status label, since ghbridge defaults new issues to `status:needs-triage`). Do not create issues directly with `status:needs-fix`. For high-risk work, use `status:needs-human` and `manual-only` in place of `status:needs-triage`.

## Human triage

A human reviews issues in `status:needs-triage`, confirms the scope, and moves the issue directly on GitHub:

1. Move `status:needs-triage` to `status:needs-fix` when a coding agent should implement the fix.
2. Move `status:needs-triage` to `status:needs-human` when the work needs human implementation or further human decisions.
3. Agents must not perform the `status:needs-triage` to `status:needs-fix` transition through ghbridge. This transition is temporarily allowed only when a human edits the labels on GitHub.

## Coding agent claims and fixes an issue

1. Poll only open issues with `status:needs-fix` and without `manual-only`. Do not claim issues in `status:needs-triage`. If the issue has reached two attempts, move it to `status:needs-human`, comment that the retry budget is exhausted, and stop.
2. Claim the issue before working on a branch. Use the `issue_version` from the `status:needs-fix` issue you checked. In one update, replace `status:needs-fix` with `status:in-progress` and replace any old `attempt:*` with the incremented attempt.
3. When the fix is ready for Dev, open or update the pull request with `Related issue: #<issue_number>` in its description. This plain reference keeps the issue open through merge and production verification. Post the pull request URL as an issue comment. Keep `status:in-progress` through deployment.
4. If tests fail, context is missing, or the run times out before handoff, comment with the failure reason. Replace `status:in-progress` with `status:needs-fix` if another automatic attempt is available. Use `status:needs-human` when the retry budget is exhausted or a blocker requires human intervention.

## Dev deployment and verification

1. Opening or updating the PR triggers CI/CD to deploy the revision to Dev without human review. Check that the linked issue is in `status:in-progress`. Once the latest revision passes health checks, post the Dev or preview URL on the issue and replace `status:in-progress` with `status:ready-for-qa-dev`.
2. The Checker Agent lists open issues with `?labels=status:ready-for-qa-dev` and uses the URL in the issue comments to reproduce the original scenario and verify the fix.
3. On success, comment `Dev QA passed (environment: <dev_url>)` and replace `status:ready-for-qa-dev` with `status:verified-dev`.
4. On failure, comment with the error, HTTP status code if applicable, or reproduction details. Move to `status:needs-fix` if fewer than two attempts have been used. Move to `status:needs-human` if the retry budget is exhausted or a blocker requires human intervention. The next coding agent increments the attempt counter at claim time.

## Human review, merge, and production deployment

1. After `status:verified-dev`, the coding agent requests human review of the verified pull request and replaces `status:verified-dev` with `status:in-review`.
2. If the reviewer requests changes, the coding agent replaces `status:in-review` with `status:in-progress` before updating the same pull request. Repeat Dev deployment and verification before requesting another review.
3. After a human approves the verified revision, a human or authorized merge automation may merge it into `master`. Before merging, check the PR description for [closing keywords](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue#linking-a-pull-request-to-an-issue-using-a-keyword) and remove any links that would close the issue on merge.
4. CI/CD confirms that the merged fix is deployed to production and health checks pass. Post the production URL on the issue, then replace `status:in-review` with `status:ready-for-qa-prod`. If deployment or health checks fail, post the failure details and move to `status:needs-human`.

## Production verification and closure

1. The Checker Agent lists open issues with `?labels=status:ready-for-qa-prod` and verifies the original scenario again at the production URL in the issue comments.
2. On success, comment `Production QA passed (environment: <prod_url>)` and replace `status:ready-for-qa-prod` with `status:verified-prod`.
3. On failure, comment with the observed behavior and reproduction details, then move to `status:needs-human` for an administrator to decide how to proceed.
4. Once the issue has `status:verified-prod`, an administrator reviews the production results and manually closes the issue as completed on GitHub. Agents must never close workflow issues directly, including through ghbridge's close endpoint.
