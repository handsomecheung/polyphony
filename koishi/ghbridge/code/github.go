package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type bridgeError struct {
	status     int
	code       string
	message    string
	details    map[string]any
	retryAfter int64
}

func failure(status int, code, message string) *bridgeError {
	return &bridgeError{status: status, code: code, message: message}
}

func upstreamFailure(write bool) *bridgeError {
	if write {
		return failure(503, "outcome_unknown", "The GitHub write could not be confirmed.")
	}
	return failure(503, "github_unavailable", "GitHub is temporarily unavailable.")
}

func issueNotFound() *bridgeError {
	return failure(404, "issue_not_found", "Issue not found.")
}

type gitHub struct {
	client   *http.Client
	baseURL  string
	clientID string
	key      *rsa.PrivateKey
	tokenMu  sync.Mutex
	tokens   map[tokenScope]installationToken
}

type tokenScope struct {
	repository
	permission string
	access     string
}

type installationToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func newGitHub(client *http.Client, baseURL, clientID string, key *rsa.PrivateKey) *gitHub {
	return &gitHub{
		client: client, baseURL: baseURL, clientID: clientID, key: key,
		tokens: make(map[tokenScope]installationToken),
	}
}

func (g *gitHub) token(ctx context.Context, repo repository, permission, access string) (string, *bridgeError) {
	scope := tokenScope{repo, permission, access}
	g.tokenMu.Lock()
	defer g.tokenMu.Unlock()
	now := time.Now()
	if token := g.tokens[scope]; token.ExpiresAt.After(now.Add(time.Minute)) {
		return token.Token, nil
	}

	claims := jwt.RegisteredClaims{
		Issuer:    g.clientID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	assertion, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(g.key)
	if err != nil {
		return "", failure(502, "github_auth_failed", "GitHub App authentication failed.")
	}
	payload := map[string]any{
		"repository_ids": []int64{repo.ID},
		"permissions":    map[string]string{permission: access},
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", repo.InstallationID)
	var token installationToken
	resp, problem := g.call(ctx, http.MethodPost, path, assertion, http.StatusCreated, payload, &token, false)
	if problem != nil {
		return "", problem
	}
	if resp.status != http.StatusCreated {
		problem := failure(502, "github_auth_failed", "GitHub App authentication failed.")
		problem.details = map[string]any{"github_status": resp.status}
		return "", problem
	}
	if token.Token == "" || !token.ExpiresAt.After(time.Now()) {
		return "", upstreamFailure(false)
	}
	g.tokens[scope] = token
	return token.Token, nil
}

type githubResponse struct {
	status int
	header http.Header
}

// call decodes only the expected success response. Callers handle definite rejections
// in the context of their operation, including GitHub's duplicate PR response.
func (g *gitHub) call(ctx context.Context, method, path, token string, expected int, payload, output any, write bool) (githubResponse, *bridgeError) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return githubResponse{}, failure(500, "internal_error", "Request could not be encoded.")
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, body)
	if err != nil {
		return githubResponse{}, upstreamFailure(false)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "koishi-ghbridge/1.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return githubResponse{}, upstreamFailure(write)
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	result := githubResponse{status: status, header: resp.Header}
	if status >= 500 || status == http.StatusRequestTimeout || (status >= 200 && status < 300 && status != expected) {
		return result, upstreamFailure(write)
	}
	const responseLimit = 8 << 20
	if status == expected {
		data, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
		if err != nil || len(data) > responseLimit || json.Unmarshal(data, output) != nil {
			return result, upstreamFailure(write)
		}
	} else if status == http.StatusTooManyRequests || (status == http.StatusForbidden && rateLimited(resp)) {
		problem := failure(429, "rate_limited", "GitHub rate limit reached.")
		problem.retryAfter = retrySeconds(resp.Header)
		return result, problem
	}
	return result, nil
}

func rateLimited(resp *http.Response) bool {
	if resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	message, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	return bytes.Contains(bytes.ToLower(message), []byte("rate limit"))
}

func retrySeconds(headers http.Header) int64 {
	if seconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil {
		return max(1, seconds)
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(1, reset-time.Now().Unix())
		}
	}
	return 60
}

func (g *gitHub) rejected(status int, token string, issue bool) *bridgeError {
	switch status {
	case http.StatusUnauthorized:
		g.tokenMu.Lock()
		for scope, entry := range g.tokens {
			if entry.Token == token {
				delete(g.tokens, scope)
			}
		}
		g.tokenMu.Unlock()
		return upstreamFailure(false)
	case http.StatusNotFound:
		if issue {
			return issueNotFound()
		}
		return failure(404, "github_not_found", "Repository or GitHub resource not found.")
	case http.StatusBadRequest, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
		return failure(422, "github_validation_failed", "GitHub rejected the requested change.")
	default:
		return failure(502, "github_rejected", "GitHub rejected the request. Check the App installation and permissions.")
	}
}

type gitHubRef struct {
	Ref  string `json:"ref"`
	Repo struct {
		ID int64 `json:"id"`
	} `json:"repo"`
}

type gitHubResource struct {
	Number      int64           `json:"number"`
	URL         string          `json:"html_url"`
	Title       *string         `json:"title"`
	Body        *string         `json:"body"`
	State       string          `json:"state"`
	StateReason *string         `json:"state_reason"`
	Labels      []gitHubLabel   `json:"labels"`
	PullRequest json.RawMessage `json:"pull_request"`
	Head        gitHubRef       `json:"head"`
	Base        gitHubRef       `json:"base"`
	Draft       *bool           `json:"draft"`
}

type gitHubLabel struct {
	Name string `json:"name"`
}

func (label *gitHubLabel) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &label.Name)
	}
	type labelObject gitHubLabel
	return json.Unmarshal(data, (*labelObject)(label))
}

func (resource gitHubResource) labelNames() []string {
	names := make([]string, len(resource.Labels))
	for i, label := range resource.Labels {
		names[i] = label.Name
	}
	return names
}

// Bind the version to the issue and its observed values. Comments and label
// order can change independently of the fields an update depends on.
func (resource gitHubResource) issueVersion(repo string) string {
	labels := resource.labelNames()
	slices.Sort(labels)
	snapshot := struct {
		Repository  string
		Number      int64
		Title       *string
		Body        *string
		State       string
		StateReason *string
		Labels      []string
	}{
		Repository:  repo,
		Number:      resource.Number,
		Title:       resource.Title,
		Body:        resource.Body,
		State:       resource.State,
		StateReason: resource.StateReason,
		Labels:      labels,
	}
	// The snapshot contains only JSON-compatible scalar values and strings.
	data, _ := json.Marshal(snapshot)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (resource gitHubResource) result(repo string, pull, write bool) (map[string]any, *bridgeError) {
	if resource.Number <= 0 || resource.URL == "" || resource.Title == nil || resource.State == "" {
		return nil, upstreamFailure(write)
	}
	result := map[string]any{
		"repository": repo, "number": resource.Number, "url": resource.URL,
		"title": *resource.Title, "state": resource.State,
	}
	if pull {
		if resource.Head.Ref == "" || resource.Base.Ref == "" || resource.Draft == nil {
			return nil, upstreamFailure(write)
		}
		result["kind"] = "pull_request"
		result["head"], result["base"], result["draft"] = resource.Head.Ref, resource.Base.Ref, *resource.Draft
	} else {
		result["kind"] = "issue"
		result["state_reason"] = resource.StateReason
		result["labels"] = resource.labelNames()
		result["issue_version"] = resource.issueVersion(repo)
	}
	return result, nil
}

func (g *gitHub) ensureLabels(ctx context.Context, repo, token string, labels []string) *bridgeError {
	seen := make(map[string]bool, len(labels))
	for _, name := range labels {
		if seen[name] {
			continue
		}
		seen[name] = true
		exists, problem := g.labelExists(ctx, repo, token, name)
		if problem != nil {
			return problem
		}
		if exists {
			continue
		}
		definition, ok := workflowLabelDefinition(name)
		if !ok {
			return invalidStatus("body.labels", "unknown_workflow_label",
				fmt.Sprintf("Label %q is not defined in the issue label workflow.", name))
		}
		payload := map[string]any{"name": name, "color": definition.Color, "description": definition.Description}
		var created gitHubLabel
		resp, problem := g.call(ctx, http.MethodPost, "/repos/"+repo+"/labels", token, http.StatusCreated, payload, &created, true)
		if problem != nil {
			return problem
		}
		if resp.status == http.StatusCreated {
			continue
		}
		if resp.status == http.StatusUnprocessableEntity {
			exists, verifyProblem := g.labelExists(ctx, repo, token, name)
			if verifyProblem != nil {
				return verifyProblem
			}
			if exists {
				continue
			}
		}
		return g.rejected(resp.status, token, false)
	}
	return nil
}

func (g *gitHub) labelExists(ctx context.Context, repo, token, name string) (bool, *bridgeError) {
	path := "/repos/" + repo + "/labels/" + url.PathEscape(name)
	var label gitHubLabel
	resp, problem := g.call(ctx, http.MethodGet, path, token, http.StatusOK, nil, &label, false)
	if problem != nil {
		return false, problem
	}
	switch resp.status {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, g.rejected(resp.status, token, false)
	}
}

func (g *gitHub) createIssue(ctx context.Context, repo string, spec repository, payload map[string]any) (map[string]any, *bridgeError) {
	token, problem := g.token(ctx, spec, "issues", "write")
	if problem != nil {
		return nil, problem
	}
	if labels, ok := payload["labels"].([]string); ok {
		if problem := g.ensureLabels(ctx, repo, token, labels); problem != nil {
			return nil, problem
		}
	}
	var issue gitHubResource
	resp, problem := g.call(ctx, http.MethodPost, "/repos/"+repo+"/issues", token, http.StatusCreated, payload, &issue, true)
	if problem != nil {
		return nil, problem
	}
	if resp.status != http.StatusCreated {
		return nil, g.rejected(resp.status, token, false)
	}
	return issue.result(repo, false, true)
}

func (g *gitHub) listOpenIssues(ctx context.Context, repo string, spec repository, query url.Values) (map[string]any, *bridgeError) {
	token, problem := g.token(ctx, spec, "issues", "read")
	if problem != nil {
		return nil, problem
	}
	query.Set("sort", "created")
	query.Set("direction", "asc")
	var resources []gitHubResource
	path := "/repos/" + repo + "/issues?" + query.Encode()
	resp, problem := g.call(ctx, http.MethodGet, path, token, http.StatusOK, nil, &resources, false)
	if problem != nil {
		return nil, problem
	}
	if resp.status != http.StatusOK {
		return nil, g.rejected(resp.status, token, false)
	}
	if resources == nil {
		return nil, upstreamFailure(false)
	}
	issues := make([]map[string]any, 0, len(resources))
	for _, resource := range resources {
		if len(resource.PullRequest) != 0 || resource.State == "closed" {
			continue
		}
		issue, problem := resource.result(repo, false, false)
		if problem != nil {
			return nil, problem
		}
		issue["body"] = resource.Body
		issues = append(issues, issue)
	}
	nextPage, problem := nextIssuePage(resp.header)
	if problem != nil {
		return nil, problem
	}
	return map[string]any{"issues": issues, "next_page": nextPage}, nil
}

var nextIssueLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// Return only the page number. The client supplies it on the same ghbridge route.
func nextIssuePage(headers http.Header) (*int32, *bridgeError) {
	for _, header := range headers.Values("Link") {
		match := nextIssueLink.FindStringSubmatch(header)
		if match == nil {
			continue
		}
		next, err := url.Parse(match[1])
		if err != nil {
			return nil, upstreamFailure(false)
		}
		number, err := strconv.ParseInt(next.Query().Get("page"), 10, 32)
		if err != nil || number < 2 {
			return nil, upstreamFailure(false)
		}
		page := int32(number)
		return &page, nil
	}
	return nil, nil
}

func (g *gitHub) changeIssue(ctx context.Context, repo string, spec repository, number int64, payload map[string]any) (map[string]any, *bridgeError) {
	token, problem := g.token(ctx, spec, "issues", "write")
	if problem != nil {
		return nil, problem
	}
	path := fmt.Sprintf("/repos/%s/issues/%d", repo, number)
	current, problem := g.getIssue(ctx, path, token, number)
	if problem != nil {
		return nil, problem
	}
	if payload["state"] == "closed" {
		if current.State == "closed" {
			return current.result(repo, false, false)
		}
		if payload["state_reason"] == "completed" {
			status := currentStatusLabel(current.Labels)
			if status != "" && status != statusVerifiedProd {
				return nil, failure(422, "invalid_request",
					"An issue in the label workflow must reach status:verified-prod before it can be closed as completed.")
			}
		}
	} else {
		if payload["issue_version"] != current.issueVersion(repo) {
			return nil, failure(http.StatusConflict, "issue_conflict", "The issue differs from the supplied issue_version. Fetch the issue again before retrying.")
		}
		delete(payload, "issue_version")
	}
	if labels, ok := payload["labels"].([]string); ok {
		validated, problem := validateUpdateStatus(labels, current)
		if problem != nil {
			return nil, problem
		}
		payload["labels"] = validated
		if problem := g.ensureLabels(ctx, repo, token, validated); problem != nil {
			return nil, problem
		}
	}

	var updated gitHubResource
	resp, problem := g.call(ctx, http.MethodPatch, path, token, http.StatusOK, payload, &updated, true)
	if problem != nil {
		return nil, problem
	}
	if resp.status != http.StatusOK {
		return nil, g.rejected(resp.status, token, true)
	}
	return updated.result(repo, false, true)
}

func (g *gitHub) getIssue(ctx context.Context, path, token string, number int64) (gitHubResource, *bridgeError) {
	var issue gitHubResource
	resp, problem := g.call(ctx, http.MethodGet, path, token, http.StatusOK, nil, &issue, false)
	if problem != nil {
		return issue, problem
	}
	if resp.status != http.StatusOK {
		return issue, g.rejected(resp.status, token, true)
	}
	if len(issue.PullRequest) != 0 {
		return issue, issueNotFound()
	}
	if issue.Number != number || issue.State == "" {
		return issue, upstreamFailure(false)
	}
	return issue, nil
}

func (g *gitHub) createComment(ctx context.Context, repo string, spec repository, number int64, payload map[string]any) (map[string]any, *bridgeError) {
	token, problem := g.token(ctx, spec, "issues", "write")
	if problem != nil {
		return nil, problem
	}
	path := fmt.Sprintf("/repos/%s/issues/%d", repo, number)
	if _, problem := g.getIssue(ctx, path, token, number); problem != nil {
		return nil, problem
	}
	var comment struct {
		ID   int64   `json:"id"`
		URL  string  `json:"html_url"`
		Body *string `json:"body"`
	}
	resp, problem := g.call(ctx, http.MethodPost, path+"/comments", token, http.StatusCreated, payload, &comment, true)
	if problem != nil {
		return nil, problem
	}
	if resp.status != http.StatusCreated {
		return nil, g.rejected(resp.status, token, true)
	}
	if comment.ID <= 0 || comment.URL == "" || comment.Body == nil {
		return nil, upstreamFailure(true)
	}
	return map[string]any{
		"kind": "issue_comment", "repository": repo, "number": number,
		"id": comment.ID, "url": comment.URL, "body": *comment.Body,
	}, nil
}

func (g *gitHub) createPull(ctx context.Context, repo string, spec repository, payload map[string]any) (map[string]any, *bridgeError) {
	token, problem := g.token(ctx, spec, "pull_requests", "write")
	if problem != nil {
		return nil, problem
	}
	path := "/repos/" + repo + "/pulls"
	var pull gitHubResource
	resp, problem := g.call(ctx, http.MethodPost, path, token, http.StatusCreated, payload, &pull, true)
	if problem != nil {
		return nil, problem
	}
	if resp.status == http.StatusCreated {
		return pull.result(repo, true, true)
	}
	if resp.status == http.StatusUnprocessableEntity {
		head, base := payload["head"].(string), payload["base"].(string)
		if problem := g.existingPull(ctx, repo, path, token, spec.ID, head, base); problem != nil {
			return nil, problem
		}
	}
	return nil, g.rejected(resp.status, token, false)
}

func (g *gitHub) existingPull(ctx context.Context, repo, path, token string, repositoryID int64, head, base string) *bridgeError {
	owner, _, _ := strings.Cut(repo, "/")
	query := url.Values{"head": {owner + ":" + head}, "base": {base}, "state": {"open"}, "per_page": {"100"}}
	var pulls []gitHubResource
	resp, problem := g.call(ctx, http.MethodGet, path+"?"+query.Encode(), token, http.StatusOK, nil, &pulls, false)
	if problem != nil {
		return problem
	}
	if resp.status != http.StatusOK {
		return g.rejected(resp.status, token, false)
	}
	if pulls == nil {
		return upstreamFailure(false)
	}
	for _, pull := range pulls {
		if pull.Head.Repo.ID == repositoryID && pull.Head.Ref == head && pull.Base.Ref == base {
			if pull.Number <= 0 || pull.URL == "" {
				return upstreamFailure(false)
			}
			problem := failure(409, "pull_request_already_exists", "An open pull request already uses these branches.")
			problem.details = map[string]any{"number": pull.Number, "url": pull.URL}
			return problem
		}
	}
	return nil
}
