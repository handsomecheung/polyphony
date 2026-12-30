package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testIssuePath = "/v1/repos/example/project/issues"
	testPullPath  = "/v1/repos/example/project/pulls"
	testUpstream  = "/repos/example/project"
	testAgent     = "test-agent-token-with-at-least-32-characters"
	testClientID  = "Iv1.example"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type upstreamCall struct {
	method string
	path   string
	body   map[string]any
}

type fixture struct {
	handler        http.Handler
	calls          []upstreamCall
	issue          map[string]any
	pull           map[string]any
	labels         map[string]bool
	upstream       func(*http.Request, map[string]any) (*http.Response, error)
	tokenRejection int
	audit          bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	config := settings{
		ClientID:     testClientID,
		Repositories: map[string]repository{"example/project": {ID: 123, InstallationID: 456}},
		Agents: map[string]agent{
			"writer": {Token: testAgent, Repositories: map[string][]string{
				"example/project": {createIssue, updateIssue, closeIssue, createPull, listIssues, createComment},
			}},
			"editor": {Token: testAgent + "-editor", Repositories: map[string][]string{
				"example/project": {updateIssue},
			}},
		},
	}
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}

	f := &fixture{
		issue: map[string]any{
			"number": 7, "html_url": "https://github.com/example/project/issues/7",
			"title": "Example", "state": "open", "state_reason": nil,
		},
		pull: map[string]any{
			"number": 8, "html_url": "https://github.com/example/project/pull/8",
			"title": "Example", "state": "open", "draft": true,
			"head": map[string]any{"ref": "topic/foo", "repo": map[string]any{"id": 123}},
			"base": map[string]any{"ref": "main"},
		},
		labels: make(map[string]bool),
	}
	f.upstream = func(r *http.Request, body map[string]any) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, testUpstream+"/labels/") {
			name := strings.TrimPrefix(r.URL.Path, testUpstream+"/labels/")
			if f.labels[name] {
				return response(200, map[string]any{"name": name}), nil
			}
			return response(404, map[string]string{"message": "Not Found"}), nil
		}
		if r.Method == http.MethodPost && r.URL.Path == testUpstream+"/labels" {
			name, _ := body["name"].(string)
			if name == "" {
				t.Fatal("label creation is missing a name")
			}
			f.labels[name] = true
			return response(201, body), nil
		}
		switch r.URL.Path {
		case testUpstream + "/issues":
			if r.Method == http.MethodGet {
				return response(200, []any{f.issue}), nil
			}
			f.issue["title"] = body["title"]
			f.issue["body"] = body["body"]
			if labels, ok := body["labels"]; ok {
				f.issue["labels"] = labels
			}
			return response(201, f.issue), nil
		case testUpstream + "/issues/7":
			if r.Method == http.MethodPatch {
				for k, v := range body {
					f.issue[k] = v
				}
			}
			return response(200, f.issue), nil
		case testUpstream + "/pulls":
			f.pull["draft"] = body["draft"]
			return response(201, f.pull), nil
		default:
			t.Fatalf("unexpected upstream request %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if r.Body != nil {
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
		}
		f.calls = append(f.calls, upstreamCall{r.Method, r.URL.Path, body})
		if r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" {
			t.Fatal("missing pinned GitHub API version")
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/app/installations/456/access_tokens" {
			if f.tokenRejection != 0 {
				return response(f.tokenRejection, map[string]string{"message": "private upstream details"}), nil
			}
			claims := &jwt.RegisteredClaims{}
			_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
				return &key.PublicKey, nil
			}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(testClientID), jwt.WithIssuedAt(), jwt.WithExpirationRequired())
			if err != nil || claims.IssuedAt == nil || claims.ExpiresAt == nil {
				t.Fatalf("invalid GitHub App JWT: %v", err)
			}
			if !reflect.DeepEqual(body["repository_ids"], []any{float64(123)}) {
				t.Fatalf("incorrect installation token scope: %v", body)
			}
			permissions, ok := body["permissions"].(map[string]any)
			if !ok || len(permissions) != 1 {
				t.Fatalf("incorrect installation token permissions: %v", body)
			}
			for permission, access := range permissions {
				if (access != "write" && !(permission == "issues" && access == "read")) || (permission != "issues" && permission != "pull_requests") {
					t.Fatalf("unexpected permission: %v", permissions)
				}
				return response(201, map[string]any{
					"token": fmt.Sprintf("token-for-%s-%s", permission, access), "expires_at": time.Now().Add(time.Hour),
				}), nil
			}
		}
		permission := "issues"
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			permission = "pull_requests"
		}
		access := "write"
		if r.Method == "GET" && r.URL.Path == testUpstream+"/issues" {
			access = "read"
		}
		if token != "token-for-"+permission+"-"+access {
			t.Fatalf("wrong installation token for %s", r.URL.Path)
		}
		return f.upstream(r, body)
	})
	github := newGitHub(&http.Client{Transport: transport}, "https://github.example", testClientID, key)
	f.handler = newHandler(config, github, slog.New(slog.NewJSONHandler(&f.audit, nil)))
	return f
}

func response(status int, body any) *http.Response {
	w := httptest.NewRecorder()
	writeJSON(w, status, body)
	return w.Result()
}

func (f *fixture) send(method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

func (f *fixture) listedVersion(t *testing.T) string {
	t.Helper()
	page := checkResponse(t, f.send("GET", testIssuePath, "", testAgent), 200)
	issue := page["issues"].([]any)[0].(map[string]any)
	return issue["issue_version"].(string)
}

func checkResponse(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if status >= 400 {
		if id := w.Header().Get("X-Request-ID"); id == "" || id != body["request_id"] {
			t.Fatalf("missing or mismatched request ID: %s, %v", id, body)
		}
	}
	return body
}

func TestCreateIssueResendsAndReusesInstallationToken(t *testing.T) {
	f := newFixture(t)
	for range 2 {
		body := checkResponse(t, f.send("POST", "/v1/repos/Example/Project/issues", `{"title":" Test "}`, testAgent), 201)
		if body["kind"] != "issue" || body["number"] != float64(7) || body["title"] != "Test" {
			t.Fatalf("unexpected issue: %v", body)
		}
		if reason, ok := body["state_reason"]; !ok || reason != nil {
			t.Fatalf("expected nullable state_reason: %v", body)
		}
	}
	tokenCalls, issueWrites := 0, 0
	for _, call := range f.calls {
		switch {
		case call.path == "/app/installations/456/access_tokens":
			tokenCalls++
		case call.method == http.MethodPost && call.path == testUpstream+"/issues":
			issueWrites++
		}
	}
	if tokenCalls != 1 || issueWrites != 2 {
		t.Fatalf("expected one token request and two issue writes, got %v", f.calls)
	}
}

func TestCloseCompletedWorkflowIssue(t *testing.T) {
	f := newFixture(t)
	path := testIssuePath + "/7/close"
	for _, status := range []string{"status:verified", statusVerifiedDev, statusReadyForQAProd} {
		f.issue["labels"] = []string{status}
		checkResponse(t, f.send("POST", path, `{"reason":"completed"}`, testAgent), 422)
		if f.issue["state"] != "open" {
			t.Fatalf("issue closed prematurely at %s", status)
		}
	}
	f.issue["labels"] = []string{"status:verified-prod"}
	closed := checkResponse(t, f.send("POST", path, `{"reason":"completed"}`, testAgent), 200)
	if closed["state"] != "closed" || closed["state_reason"] != "completed" {
		t.Fatalf("unexpected closure: %v", closed)
	}
}

func TestEditAndCloseIssue(t *testing.T) {
	f := newFixture(t)
	path := testIssuePath + "/7"
	payload := fmt.Sprintf(`{"issue_version":%q,"body":""}`, f.listedVersion(t))
	checkResponse(t, f.send("PATCH", path, payload, testAgent+"-editor"), 200)
	if call := f.calls[len(f.calls)-1]; !reflect.DeepEqual(call.body, map[string]any{"body": ""}) {
		t.Fatalf("unexpected patch: %v", call)
	}
	checkResponse(t, f.send("POST", path+"/close", `{"reason":"completed"}`, testAgent+"-editor"), 403)
	checkResponse(t, f.send("POST", path+"/close", `{"reason":"not_planned"}`, testAgent), 200)
	closed := checkResponse(t, f.send("POST", path+"/close", `{"reason":"completed"}`, testAgent), 200)
	if closed["state"] != "closed" || closed["state_reason"] != "not_planned" || f.calls[len(f.calls)-1].method != "GET" {
		t.Fatalf("closed issue unexpectedly changed: %v, calls %v", closed, f.calls)
	}
}

func TestIssueLabels(t *testing.T) {
	f := newFixture(t)
	upstream := f.upstream
	f.upstream = func(r *http.Request, body map[string]any) (*http.Response, error) {
		if labels, ok := body["labels"].([]any); ok {
			assigned := make([]any, 0, len(labels))
			for _, name := range labels {
				assigned = append(assigned, map[string]any{"name": name})
			}
			f.issue["labels"] = assigned
			delete(body, "labels")
		}
		return upstream(r, body)
	}
	var version string
	for _, check := range []struct {
		method, path, payload string
		status                int
		labels                []any
	}{
		{"POST", testIssuePath, `{"title":"Label example","labels":["source:checker-agent","app:web"]}`, 201, []any{"source:checker-agent", "app:web", "status:needs-triage"}},
		{"PATCH", testIssuePath + "/7", `{"issue_version":%q,"labels":["manual-only"]}`, 200, []any{"manual-only"}},
		{"PATCH", testIssuePath + "/7", `{"issue_version":%q,"title":"New title"}`, 200, []any{"manual-only"}},
		{"PATCH", testIssuePath + "/7", `{"issue_version":%q,"labels":[]}`, 200, []any{}},
	} {
		payload := check.payload
		if check.method == http.MethodPatch {
			payload = fmt.Sprintf(payload, version)
		}
		body := checkResponse(t, f.send(check.method, check.path, payload, testAgent), check.status)
		version = body["issue_version"].(string)
		if !reflect.DeepEqual(body["labels"], check.labels) {
			t.Fatalf("%s %s: got labels %v, want %v", check.method, check.payload, body["labels"], check.labels)
		}
	}
}

func TestCreateIssueDefaultStatusAndNeedsFixRejection(t *testing.T) {
	f := newFixture(t)
	upstream := f.upstream
	f.upstream = func(r *http.Request, body map[string]any) (*http.Response, error) {
		if labels, ok := body["labels"].([]any); ok {
			assigned := make([]any, 0, len(labels))
			for _, name := range labels {
				assigned = append(assigned, map[string]any{"name": name})
			}
			f.issue["labels"] = assigned
		}
		return upstream(r, body)
	}

	for _, check := range []struct {
		payload string
		labels  []any
	}{
		{`{"title":"No labels"}`, []any{"status:needs-triage"}},
		{`{"title":"Bug","labels":["source:checker-agent"]}`, []any{"source:checker-agent", "status:needs-triage"}},
		{`{"title":"Explicit","labels":["status:needs-triage","source:checker-agent"]}`, []any{"status:needs-triage", "source:checker-agent"}},
		{`{"title":"Manual","labels":["status:needs-human","manual-only"]}`, []any{"status:needs-human", "manual-only"}},
	} {
		body := checkResponse(t, f.send("POST", testIssuePath, check.payload, testAgent), 201)
		if !reflect.DeepEqual(body["labels"], check.labels) {
			t.Fatalf("POST %s: got labels %v, want %v", check.payload, body["labels"], check.labels)
		}
	}

	callsBefore := len(f.calls)
	for _, payload := range []string{
		`{"title":"Skip triage","labels":["source:checker-agent","status:needs-fix"]}`,
		`{"title":"Two statuses","labels":["status:needs-triage","status:needs-human"]}`,
		`{"title":"Invalid initial","labels":["status:in-progress"]}`,
		`{"title":"Unknown status","labels":["status:unknown"]}`,
		`{"title":"Undefined label","labels":["bug"]}`,
		`{"title":"Legacy source","labels":["source:muse"]}`,
	} {
		w := f.send("POST", testIssuePath, payload, testAgent)
		body := checkResponse(t, w, 422)
		if payload == `{"title":"Skip triage","labels":["source:checker-agent","status:needs-fix"]}` {
			message, _ := body["message"].(string)
			if body["code"] != "invalid_request" || !strings.Contains(message, "status:needs-triage") {
				t.Fatalf("expected a status:needs-triage hint: %v", body)
			}
		}
		if payload == `{"title":"Undefined label","labels":["bug"]}` {
			message, _ := body["message"].(string)
			if body["code"] != "invalid_request" || !strings.Contains(message, "issue label workflow") {
				t.Fatalf("expected a workflow label hint: %v", body)
			}
		}
	}
	if len(f.calls) != callsBefore {
		t.Fatalf("rejected issue creation reached GitHub: %v", f.calls[callsBefore:])
	}
}

func TestAutoCreatesMissingWorkflowLabels(t *testing.T) {
	f := newFixture(t)
	created := checkResponse(t, f.send("POST", testIssuePath,
		`{"title":"Labels","labels":["source:checker-agent","status:needs-triage","app:web","attempt:1"]}`, testAgent), 201)
	wantLabels := []any{"source:checker-agent", "status:needs-triage", "app:web", "attempt:1"}
	if !reflect.DeepEqual(created["labels"], wantLabels) {
		t.Fatalf("unexpected created issue labels: %v", created["labels"])
	}
	createdLabels := make(map[string]bool)
	for _, call := range f.calls {
		if call.method == http.MethodPost && call.path == testUpstream+"/labels" {
			name, _ := call.body["name"].(string)
			createdLabels[name] = true
			if color, _ := call.body["color"].(string); len(color) != 6 {
				t.Fatalf("label %q has invalid color: %v", name, call.body)
			}
			if description, _ := call.body["description"].(string); description == "" {
				t.Fatalf("label %q is missing a description: %v", name, call.body)
			}
		}
	}
	for _, label := range []string{"source:checker-agent", "status:needs-triage", "app:web", "attempt:1"} {
		if !createdLabels[label] {
			t.Fatalf("missing label creation for %q: %v", label, f.calls)
		}
	}

	f.calls = nil
	created = checkResponse(t, f.send("POST", testIssuePath,
		`{"title":"Existing labels","labels":["source:checker-agent","status:needs-triage","app:web","attempt:1"]}`, testAgent), 201)
	for _, call := range f.calls {
		if call.method == http.MethodPost && call.path == testUpstream+"/labels" {
			t.Fatalf("existing labels were recreated: %v", call)
		}
	}

	f.calls = nil
	payload := fmt.Sprintf(`{"issue_version":%q,"labels":["source:checker-agent","status:needs-human","manual-only"]}`, created["issue_version"])
	updated := checkResponse(t, f.send("PATCH", testIssuePath+"/7", payload, testAgent), 200)
	if !reflect.DeepEqual(updated["labels"], []any{"source:checker-agent", "status:needs-human", "manual-only"}) {
		t.Fatalf("unexpected updated issue labels: %v", updated["labels"])
	}
	createdDuringUpdate := make(map[string]bool)
	for _, call := range f.calls {
		if call.method == http.MethodPost && call.path == testUpstream+"/labels" {
			name, _ := call.body["name"].(string)
			createdDuringUpdate[name] = true
		}
	}
	if !createdDuringUpdate["status:needs-human"] || !createdDuringUpdate["manual-only"] || createdDuringUpdate["source:checker-agent"] {
		t.Fatalf("unexpected labels created during update: %v", createdDuringUpdate)
	}
}

func TestConcurrentIssueClaims(t *testing.T) {
	f := newFixture(t)
	f.issue["labels"] = []string{statusNeedsFix}
	claim := fmt.Sprintf(`{"issue_version":%q,"labels":["status:in-progress","attempt:1"]}`, f.listedVersion(t))
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, agent := range []string{testAgent, testAgent + "-editor"} {
		go func() {
			<-start
			results <- f.send("PATCH", testIssuePath+"/7", claim, agent)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.Code == http.StatusConflict {
		first, second = second, first
	}
	checkResponse(t, first, 200)
	conflict := checkResponse(t, second, 409)
	if conflict["code"] != "issue_conflict" {
		t.Fatalf("unexpected claim conflict: %v", conflict)
	}
	patches := 0
	for _, call := range f.calls {
		if call.method == http.MethodPatch {
			patches++
			if _, sent := call.body["issue_version"]; sent {
				t.Fatal("issue_version leaked into the GitHub request")
			}
		}
	}
	if patches != 1 {
		t.Fatalf("expected one GitHub PATCH, got %d", patches)
	}
}

func TestIssueConflictBeforeWrites(t *testing.T) {
	f := newFixture(t)
	f.issue["labels"] = []string{statusNeedsFix, "app:web"}
	version := f.listedVersion(t)
	for _, check := range []struct {
		field string
		value any
		patch string
	}{
		{"title", "Changed", `"body":"Stale"`},
		{"body", "", `"title":"Stale"`},
		{"state", "closed", `"title":"Stale"`},
		{"state_reason", "not_planned", `"body":"Stale"`},
		{"labels", []string{statusInProgress, "app:web"}, `"labels":[]`},
		{"labels", []string{statusNeedsFix, "app:api"}, `"labels":["manual-only"]`},
		{"labels", []string{statusNeedsFix, "app:web", "manual-only"}, `"title":"Stale"`},
		{"labels", []string{statusNeedsFix}, `"body":"Stale"`},
	} {
		original := f.issue[check.field]
		f.issue[check.field] = check.value
		f.calls = nil
		payload := fmt.Sprintf(`{"issue_version":%q,%s}`, version, check.patch)
		body := checkResponse(t, f.send("PATCH", testIssuePath+"/7", payload, testAgent), 409)
		if body["code"] != "issue_conflict" {
			t.Fatalf("unexpected conflict: %v", body)
		}
		for _, call := range f.calls {
			if call.path != "/app/installations/456/access_tokens" && (call.method != http.MethodGet || call.path != testUpstream+"/issues/7") {
				t.Fatalf("unexpected GitHub call on conflict: %v", call)
			}
		}
		f.issue[check.field] = original
	}
}

func TestStaleClaimAfterRetry(t *testing.T) {
	f := newFixture(t)
	f.issue["labels"] = []string{statusNeedsFix, "app:web"}
	version := f.listedVersion(t)
	f.issue["labels"] = []string{"app:web", statusNeedsFix}
	f.issue["comments"] = 1
	claim := fmt.Sprintf(`{"issue_version":%q,"labels":["status:in-progress","app:web","attempt:1"]}`, version)
	claimed := checkResponse(t, f.send("PATCH", testIssuePath+"/7", claim, testAgent), 200)
	retry := fmt.Sprintf(`{"issue_version":%q,"labels":["status:needs-fix","app:web","attempt:1"]}`, claimed["issue_version"])
	checkResponse(t, f.send("PATCH", testIssuePath+"/7", retry, testAgent), 200)
	checkResponse(t, f.send("PATCH", testIssuePath+"/7", claim, testAgent+"-editor"), 409)
}

func TestStatusTransitions(t *testing.T) {
	f := newFixture(t)
	upstream := f.upstream
	f.upstream = func(r *http.Request, body map[string]any) (*http.Response, error) {
		if labels, ok := body["labels"].([]any); ok {
			assigned := make([]any, 0, len(labels))
			for _, name := range labels {
				assigned = append(assigned, map[string]any{"name": name})
			}
			f.issue["labels"] = assigned
			delete(body, "labels")
		}
		return upstream(r, body)
	}

	type transitionCase struct {
		from, to string
		status   int
	}
	cases := []transitionCase{
		{statusNeedsTriage, statusNeedsHuman, 200},
		{statusNeedsTriage, statusNeedsFix, 403},
		{statusNeedsTriage, statusInProgress, 422},
		{statusNeedsTriage, statusVerifiedDev, 422},
		{statusNeedsFix, statusInProgress, 200},
		{statusNeedsFix, statusNeedsTriage, 422},
		{statusInProgress, "status:awaiting-dev-deploy", 422},
		{statusInProgress, statusInReview, 422},
		{statusInProgress, statusNeedsFix, 200},
		{statusInProgress, statusReadyForQADev, 200},
		{statusInProgress, statusVerifiedDev, 422},
		{"status:awaiting-dev-deploy", statusReadyForQADev, 200},
		{"status:awaiting-dev-deploy", statusInReview, 422},
		{statusReadyForQADev, statusVerifiedDev, 200},
		{statusReadyForQADev, statusNeedsFix, 200},
		{statusVerifiedDev, statusNeedsFix, 422},
		{statusVerifiedDev, statusInReview, 200},
		{statusVerifiedDev, statusReadyForQAProd, 422},
		{statusVerifiedDev, statusVerifiedProd, 422},
		{statusInReview, statusInProgress, 200},
		{statusInReview, statusReadyForQAProd, 200},
		{statusInReview, statusNeedsHuman, 200},
		{statusInReview, statusReadyForQADev, 422},
		{statusInReview, statusNeedsFix, 422},
		{statusReadyForQAProd, statusVerifiedProd, 200},
		{statusReadyForQAProd, statusNeedsHuman, 200},
		{statusReadyForQAProd, statusNeedsFix, 422},
		{statusVerifiedProd, statusNeedsHuman, 422},
		{"status:ready-for-qa", statusVerifiedDev, 200},
		{"status:verified", statusInReview, 200},
		{"status:verified", statusReadyForQAProd, 422},
		{"status:verified", statusVerifiedProd, 422},
		{statusNeedsHuman, statusInProgress, 422},
	}
	for _, check := range cases {
		f.issue["labels"] = []any{check.from, labelSourceCheckerAgent}
		payload := fmt.Sprintf(`{"issue_version":%q,"labels":["%s","%s"]}`, f.listedVersion(t), labelSourceCheckerAgent, check.to)
		f.calls = nil
		body := checkResponse(t, f.send("PATCH", testIssuePath+"/7", payload, testAgent), check.status)
		if check.status == 200 {
			if !reflect.DeepEqual(body["labels"], []any{labelSourceCheckerAgent, check.to}) {
				t.Fatalf("%s -> %s: unexpected labels %v", check.from, check.to, body["labels"])
			}
		} else {
			if check.status == 403 && body["code"] != "forbidden" {
				t.Fatalf("%s -> %s: unexpected error %v", check.from, check.to, body)
			}
			for _, call := range f.calls {
				if call.method == http.MethodPatch {
					t.Fatalf("%s -> %s: rejected transition reached GitHub: %v", check.from, check.to, call)
				}
			}
		}
	}

	f.issue["labels"] = []any{"status:needs-fix", "source:muse"}
	f.calls = nil
	payload := fmt.Sprintf(`{"issue_version":%q,"labels":["status:in-progress","source:muse","status:in-progress"]}`, f.listedVersion(t))
	body := checkResponse(t, f.send("PATCH", testIssuePath+"/7", payload, testAgent), 200)
	if !reflect.DeepEqual(body["labels"], []any{"status:in-progress", labelSourceCheckerAgent}) {
		t.Fatalf("expected a single status and the updated source label: %v", body["labels"])
	}
	for _, payload := range []string{
		`{"issue_version":%q,"labels":["source:checker-agent","status:in-progress","status:in-review"]}`,
		`{"issue_version":%q,"labels":["source:checker-agent","status:future"]}`,
		`{"issue_version":%q,"labels":["status:ready-for-qa"]}`,
		`{"issue_version":%q,"labels":["status:verified"]}`,
	} {
		f.calls = nil
		checkResponse(t, f.send("PATCH", testIssuePath+"/7", fmt.Sprintf(payload, body["issue_version"]), testAgent), 422)
		for _, call := range f.calls {
			if call.method == http.MethodPatch {
				t.Fatalf("invalid status labels reached GitHub: %v", call)
			}
		}
	}
}

func TestListOpenIssuesPreservesPaginationAfterFilteringPRs(t *testing.T) {
	f := newFixture(t)
	f.issue["body"] = "Fingerprint: sample-id"
	f.issue["labels"] = []string{"status:ready-for-qa-dev"}
	f.upstream = func(r *http.Request, _ map[string]any) (*http.Response, error) {
		query := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != testUpstream+"/issues" || query.Get("state") != "open" ||
			query.Get("labels") != "status:ready-for-qa-dev,help wanted" || query.Get("per_page") != "2" {
			t.Fatalf("unexpected GitHub issue list request: %s %s", r.Method, r.URL)
		}
		pr := map[string]any{"pull_request": map[string]any{}}
		switch query.Get("page") {
		case "":
			resp := response(200, []any{pr, f.issue})
			resp.Header.Set("Link", `<https://api.github.com/repositories/123/issues?labels=bug,enhancement&page=2>; rel="next"`)
			return resp, nil
		case "2":
			resp := response(200, []any{pr, pr})
			resp.Header.Set("Link", `<https://api.github.com/repositories/123/issues?page=1>; rel="prev", <https://api.github.com/repositories/123/issues?page=3>; rel="next"`)
			return resp, nil
		case "3":
			resp := response(200, []any{})
			resp.Header.Set("Link", `<https://api.github.com/repositories/123/issues?page=2>; rel="prev"`)
			return resp, nil
		default:
			t.Fatalf("unexpected page: %s", query.Get("page"))
			return nil, nil
		}
	}
	path := testIssuePath + "?labels=status%3Aready-for-qa-dev%2Chelp+wanted&per_page=2"
	page := checkResponse(t, f.send("GET", path, "", testAgent), 200)
	issues, ok := page["issues"].([]any)
	if !ok || len(issues) != 1 || page["next_page"] != float64(2) {
		t.Fatalf("unexpected issue page: %v", page)
	}
	issue := issues[0].(map[string]any)
	if issue["body"] != f.issue["body"] || !reflect.DeepEqual(issue["labels"], []any{"status:ready-for-qa-dev"}) {
		t.Fatalf("missing fingerprint or labels: %v", issue)
	}
	for _, check := range []struct {
		query string
		next  any
	}{{"&page=2", float64(3)}, {"&page=3", nil}} {
		page := checkResponse(t, f.send("GET", path+check.query, "", testAgent), 200)
		if !reflect.DeepEqual(page["issues"], []any{}) || page["next_page"] != check.next {
			t.Fatalf("unexpected issue page: %v", page)
		}
	}
	if len(f.calls) != 4 {
		t.Fatalf("expected one read token and three list requests, got %v", f.calls)
	}
}

func TestCreateIssueComment(t *testing.T) {
	f := newFixture(t)
	upstream := f.upstream
	const markdown = "Dev QA passed\n\nEnvironment: https://preview.example"
	const commentURL = "https://github.com/example/project/issues/7#issuecomment-456"
	f.upstream = func(r *http.Request, body map[string]any) (*http.Response, error) {
		if r.Method == "GET" && r.URL.Path == testUpstream+"/issues" {
			if r.URL.Query().Get("state") != "open" || r.URL.Query().Has("labels") {
				t.Fatalf("expected unfiltered open issue listing, got %s", r.URL)
			}
			return response(200, []any{}), nil
		}
		if r.URL.Path != testUpstream+"/issues/7/comments" {
			return upstream(r, body)
		}
		if r.Method != "POST" || !reflect.DeepEqual(body, map[string]any{"body": markdown}) {
			t.Fatalf("unexpected GitHub comment write: %s %v", r.Method, body)
		}
		return response(201, map[string]any{"id": 456, "html_url": commentURL, "body": markdown}), nil
	}
	path := testIssuePath + "/7/comments"
	payload := `{"body":"Dev QA passed\n\nEnvironment: https://preview.example"}`
	checkResponse(t, f.send("GET", testIssuePath, "", testAgent), 200)
	comment := checkResponse(t, f.send("POST", path, payload, testAgent), 201)
	if comment["kind"] != "issue_comment" || comment["id"] != float64(456) ||
		comment["number"] != float64(7) || comment["body"] != markdown || comment["url"] != commentURL {
		t.Fatalf("unexpected comment response: %v", comment)
	}
	if len(f.calls) != 5 || f.calls[2].path != "/app/installations/456/access_tokens" ||
		f.calls[3].method != "GET" || f.calls[4].method != "POST" {
		t.Fatalf("expected a separate write token, issue lookup, then comment creation, got %v", f.calls)
	}
}

func TestPRNumberCannotBeUpdatedAsIssue(t *testing.T) {
	f := newFixture(t)
	f.issue["pull_request"] = map[string]any{}
	for _, w := range []*httptest.ResponseRecorder{
		f.send("PATCH", testIssuePath+"/7", fmt.Sprintf(`{"issue_version":%q,"title":"Updated"}`, strings.Repeat("0", 64)), testAgent),
		f.send("POST", testIssuePath+"/7/close", `{"reason":"completed"}`, testAgent),
		f.send("POST", testIssuePath+"/7/comments", `{"body":"QA passed"}`, testAgent),
	} {
		if body := checkResponse(t, w, 404); body["code"] != "issue_not_found" {
			t.Fatalf("unexpected error: %v", body)
		}
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call.path, testUpstream) && call.method != "GET" {
			t.Fatalf("unexpected mutation: %v", call)
		}
	}
}

func TestCreatePullAndReportDuplicate(t *testing.T) {
	f := newFixture(t)
	payload := `{"title":"PR","head":"topic/foo","base":"main"}`
	created := checkResponse(t, f.send("POST", testPullPath, payload, testAgent), 201)
	if created["draft"] != true || created["head"] != "topic/foo" {
		t.Fatalf("unexpected PR: %v", created)
	}
	f.upstream = func(r *http.Request, _ map[string]any) (*http.Response, error) {
		if r.Method == "POST" {
			return response(422, map[string]string{"message": "Validation failed"}), nil
		}
		query := r.URL.Query()
		if query.Get("head") != "example:topic/foo" || query.Get("base") != "main" || query.Get("state") != "open" {
			t.Fatalf("incorrect duplicate lookup: %v", query)
		}
		fork := map[string]any{
			"head": map[string]any{"ref": "topic/foo", "repo": map[string]any{"id": 999}},
			"base": map[string]any{"ref": "main"},
		}
		return response(200, []any{fork, f.pull}), nil
	}
	duplicate := checkResponse(t, f.send("POST", testPullPath, payload, testAgent), 409)
	details, ok := duplicate["details"].(map[string]any)
	if duplicate["code"] != "pull_request_already_exists" || !ok || details["number"] != float64(8) || details["url"] != f.pull["html_url"] {
		t.Fatalf("unexpected duplicate response: %v", duplicate)
	}
}

func TestRejectUnauthenticatedAndInvalidRequests(t *testing.T) {
	f := newFixture(t)
	w := f.send("POST", testIssuePath, `{"title":"Issue"}`, "wrong")
	checkResponse(t, w, 401)
	if w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("missing authentication challenge")
	}

	for _, check := range []struct{ method, path, body string }{
		{"POST", testIssuePath, `{"title":null}`},
		{"POST", testIssuePath, `{"title":"Hello"}{}`},
		{"PATCH", testIssuePath + "/7", `{}`},
		{"PATCH", testIssuePath + "/7", `{"title":"Edit"}`},
		{"PATCH", testIssuePath + "/7", `{"body":""}`},
		{"PATCH", testIssuePath + "/7", `{"labels":[]}`},
		{"PATCH", testIssuePath + "/7", `{"old_status":null,"labels":[]}`},
		{"PATCH", testIssuePath + "/7", `{"issue_version":null,"labels":[]}`},
		{"PATCH", testIssuePath + "/7", `{"issue_version":123,"labels":[]}`},
		{"PATCH", testIssuePath + "/7", `{"issue_version":"bad","labels":[]}`},
		{"PATCH", testIssuePath + "/7", fmt.Sprintf(`{"issue_version":%q,"labels":[]}`, strings.Repeat("x", 64))},
		{"POST", testIssuePath, `{"title":"Undefined label","labels":["bug"]}`},
		{"POST", testPullPath, `{"title":"PR","head":"topic","base":"main","labels":["bug"]}`},
		{"GET", testIssuePath + "?page=0", ""},
		{"GET", testIssuePath + "?per_page=101", ""},
		{"GET", testIssuePath + "?page=1&page=2", ""},
		{"GET", testIssuePath + "?labels=bug,,help+wanted", ""},
		{"POST", testIssuePath + "/7/comments", `{"body":"  "}`},
		{"POST", testIssuePath + "/7/comments", `{"body":"QA passed","title":"Extra"}`},
		{"PATCH", testIssuePath + "/0", fmt.Sprintf(`{"issue_version":%q,"title":"Edit"}`, strings.Repeat("0", 64))},
		{"POST", testIssuePath + "/7/close", `{"reason":"completed","title":"Edit"}`},
		{"POST", testPullPath, `{"title":"PR","head":"fork:feature","base":"main"}`},
		{"POST", testPullPath, `{"title":"PR","head":"main","base":"main"}`},
		{"POST", testPullPath, `{"title":"PR","head":"topic","base":"main","draft":"true"}`},
	} {
		checkResponse(t, f.send(check.method, check.path, check.body, testAgent), 422)
	}
	for _, fields := range []string{
		`"body":null`, `"state":"closed"`, `"labels":null`, `"labels":"bug"`,
		`"labels":[null]`, `"labels":[" "]`, `"labels":[123]`, `"labels":["bug"]`,
		`"old_status":null,"labels":[]`,
	} {
		payload := fmt.Sprintf(`{"issue_version":%q,%s}`, strings.Repeat("0", 64), fields)
		checkResponse(t, f.send("PATCH", testIssuePath+"/7", payload, testAgent), 422)
	}
	checkResponse(t, f.send("PATCH", testIssuePath+"/7", fmt.Sprintf(`{"issue_version":%q}`, strings.Repeat("0", 64)), testAgent), 422)
	checkResponse(t, f.send("POST", "/v1/repos/example/other/issues", `{"title":"Denied"}`, testAgent), 403)
	checkResponse(t, f.send("GET", testIssuePath, "", ""), 401)
	checkResponse(t, f.send("GET", testIssuePath, "", testAgent+"-editor"), 403)
	checkResponse(t, f.send("POST", testIssuePath+"/7/comments", `{"body":"Denied"}`, testAgent+"-editor"), 403)
	checkResponse(t, f.send("DELETE", testIssuePath, "", testAgent), 405)
	checkResponse(t, f.send("GET", "/missing", "", testAgent), 404)
	if len(f.calls) != 0 {
		t.Fatalf("unexpected GitHub traffic: %v", f.calls)
	}
}

func TestInstallationTokenRejectionReportsGitHubStatus(t *testing.T) {
	f := newFixture(t)
	f.tokenRejection = http.StatusUnprocessableEntity
	w := f.send("POST", testIssuePath, `{"title":"Example"}`, testAgent)
	body := checkResponse(t, w, http.StatusBadGateway)
	if body["code"] != "github_auth_failed" || len(f.calls) != 1 || f.calls[0].path != "/app/installations/456/access_tokens" {
		t.Fatalf("expected a token rejection before the issue write: %v, %v", body, f.calls)
	}
	details, _ := body["details"].(map[string]any)
	if details["github_status"] != float64(http.StatusUnprocessableEntity) {
		t.Fatalf("missing GitHub status in API response: %v", body)
	}
	var log map[string]any
	if err := json.Unmarshal(f.audit.Bytes(), &log); err != nil || log["github_status"] != details["github_status"] {
		t.Fatalf("missing GitHub status in audit log: %s", &f.audit)
	}
	if strings.Contains(w.Body.String(), "private upstream details") || strings.Contains(f.audit.String(), "private upstream details") {
		t.Fatal("upstream response body was exposed")
	}
}

func TestAmbiguousWriteDoesNotRetry(t *testing.T) {
	f := newFixture(t)
	f.labels[statusNeedsTriage] = true
	f.upstream = func(r *http.Request, _ map[string]any) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, testUpstream+"/labels/") {
			return response(200, map[string]any{"name": statusNeedsTriage}), nil
		}
		return nil, errors.New("connection dropped")
	}
	body := checkResponse(t, f.send("POST", testIssuePath, `{"title":"May have been written"}`, testAgent), 503)
	if body["code"] != "outcome_unknown" || len(f.calls) != 3 {
		t.Fatalf("unexpected error or calls: %v, %v", body, f.calls)
	}
}

func TestRateLimit(t *testing.T) {
	f := newFixture(t)
	f.upstream = func(*http.Request, map[string]any) (*http.Response, error) {
		r := response(403, nil)
		r.Header.Set("Retry-After", "20")
		return r, nil
	}
	w := f.send("POST", testIssuePath, `{"title":"Issue"}`, testAgent)
	body := checkResponse(t, w, 429)
	if w.Header().Get("Retry-After") != "20" || body["code"] != "rate_limited" || len(f.calls) != 2 {
		t.Fatalf("unexpected rate-limit response: %v, %v, %v", w.Header(), body, f.calls)
	}
}

func TestOpenAPIRoutes(t *testing.T) {
	f := newFixture(t)
	const prefix = "/v1/repos/{owner}/{repo}"
	w := f.send("GET", "/openapi.json", "", "")
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string             `json:"operationId"`
			Security    []map[string][]any `json:"security"`
			Parameters  []struct{ Name string }
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &spec) != nil || len(spec.Paths) != 5 {
		t.Fatal("expected OpenAPI JSON with five paths")
	}
	for _, check := range []struct{ path, method, operation string }{
		{"/issues", "post", createIssue},
		{"/issues", "get", listIssues},
		{"/issues/{number}", "patch", updateIssue},
		{"/issues/{number}/close", "post", closeIssue},
		{"/issues/{number}/comments", "post", createComment},
		{"/pulls", "post", createPull},
	} {
		op := spec.Paths[prefix+check.path][check.method]
		if op.OperationID != check.operation || !reflect.DeepEqual(op.Security, []map[string][]any{{"HTTPBearer": {}}}) {
			t.Fatalf("unexpected OpenAPI operation: %+v", op)
		}
		for _, parameter := range op.Parameters {
			if strings.EqualFold(parameter.Name, "Idempotency-Key") {
				t.Fatalf("unexpected idempotency header in %s", check.operation)
			}
		}
	}
}

func TestWorkflowDocumentation(t *testing.T) {
	f := newFixture(t)
	const path = "/docs/issue-label-workflow"
	docs := f.send("GET", "/docs", "", "")
	if docs.Code != http.StatusOK || !strings.Contains(docs.Body.String(), path) {
		t.Fatal("Swagger UI is missing the workflow link")
	}
	page := f.send("GET", path, "", "")
	if page.Code != http.StatusOK || page.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		!strings.Contains(page.Body.String(), "<table>") || !strings.Contains(page.Body.String(), "status:needs-fix") ||
		!strings.Contains(page.Body.String(), "status:needs-triage") {
		t.Fatal("expected the rendered issue label workflow")
	}
}
