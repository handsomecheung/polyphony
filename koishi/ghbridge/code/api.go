package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

//go:embed openapi.json
var openAPI []byte

//go:embed docs.html
var swagger []byte

//go:embed redoc.html
var redoc []byte

//go:embed ISSUE-LABEL-WORKFLOW.md
var issueWorkflow []byte

type api struct {
	settings settings
	github   *gitHub
	logger   *slog.Logger
	lockSeed maphash.Seed
	locks    [64]sync.Mutex
}

func newHandler(config settings, github *gitHub, logger *slog.Logger) http.Handler {
	a := &api{settings: config, github: github, logger: logger, lockSeed: maphash.MakeSeed()}
	mux := http.NewServeMux()
	const root = "/v1/repos/{owner}/{repo}"
	mux.HandleFunc("GET "+root+"/issues", a.operation(http.MethodGet, listIssues, http.StatusOK, false))
	mux.HandleFunc("POST "+root+"/issues", a.operation(http.MethodPost, createIssue, http.StatusCreated, false))
	mux.HandleFunc(root+"/issues", func(w http.ResponseWriter, r *http.Request) {
		allowMethod(w, r, http.MethodGet, http.MethodPost)
	})
	mux.HandleFunc(root+"/issues/{number}", a.operation(http.MethodPatch, updateIssue, http.StatusOK, true))
	mux.HandleFunc(root+"/issues/{number}/close", a.operation(http.MethodPost, closeIssue, http.StatusOK, true))
	mux.HandleFunc(root+"/issues/{number}/comments", a.operation(http.MethodPost, createComment, http.StatusCreated, true))
	mux.HandleFunc(root+"/pulls", a.operation(http.MethodPost, createPull, http.StatusCreated, false))
	mux.HandleFunc("/healthz", read("application/json", []byte("{\"status\":\"ok\"}\n")))
	mux.HandleFunc("/openapi.json", read("application/json", openAPI))
	mux.HandleFunc("/docs", read("text/html; charset=utf-8", swagger))
	mux.HandleFunc("/docs/issue-label-workflow", read("text/html; charset=utf-8", workflowPage()))
	mux.HandleFunc("/redoc", read("text/html; charset=utf-8", redoc))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, failure(404, "not_found", "Route not found."))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id [16]byte
		rand.Read(id[:])
		id[6] = id[6]&0x0f | 0x40
		id[8] = id[8]&0x3f | 0x80
		w.Header().Set("X-Request-ID", fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]))
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func workflowPage() []byte {
	var page bytes.Buffer
	page.WriteString(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>GitHub issue label workflow</title>
<style>
body { font: 1rem/1.6 system-ui, sans-serif; max-width: 55rem; margin: 2rem auto; padding: 0 1rem; }
th, td { text-align: left; padding: .5rem; border-bottom: 1px solid #ccc; }
code { overflow-wrap: anywhere; }
</style></head><body><nav><a href="/docs">API documentation</a></nav><main>`)
	if err := goldmark.New(goldmark.WithExtensions(extension.Table)).Convert(issueWorkflow, &page); err != nil {
		panic(err)
	}
	page.WriteString("</main></body></html>")
	return page.Bytes()
}

func read(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

func allowMethod(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, failure(405, "method_not_allowed", "Method not allowed."))
	return false
}

func (a *api) operation(method, operation string, status int, hasNumber bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, method) {
			return
		}

		owner, repo := r.PathValue("owner"), r.PathValue("repo")
		if !validRepoPart(owner) {
			writeError(w, invalid("path.owner", "string_pattern_mismatch"))
			return
		}
		if !validRepoPart(repo) {
			writeError(w, invalid("path.repo", "string_pattern_mismatch"))
			return
		}
		repo = strings.ToLower(owner + "/" + repo)
		var number int64
		if hasNumber {
			var err error
			number, err = strconv.ParseInt(r.PathValue("number"), 10, 64)
			if err != nil || number <= 0 {
				writeError(w, invalid("path.number", "invalid_issue_number"))
				return
			}
		}
		var payload map[string]any
		if method != http.MethodGet {
			var problem *bridgeError
			payload, problem = parsePayload(http.MaxBytesReader(w, r.Body, 1<<20), operation)
			if problem != nil {
				writeError(w, problem)
				return
			}
		}

		agentID := a.authenticate(r.Header.Get("Authorization"))
		result, problem := a.execute(r, agentID, repo, operation, number, payload)
		var auditNumber, auditAgent any
		if agentID != "" {
			auditAgent = agentID
		}
		if hasNumber {
			auditNumber = number
		}
		code := "ok"
		var githubStatus any
		if problem != nil {
			code = problem.code
			if number := problem.details["number"]; number != nil {
				auditNumber = number
			}
			githubStatus = problem.details["github_status"]
			writeError(w, problem)
		} else {
			auditNumber = result["number"]
			writeJSON(w, status, result)
		}
		audit := []any{"request_id", w.Header().Get("X-Request-ID"),
			"agent", auditAgent, "operation", operation, "repository", repo,
			"number", auditNumber, "result", code}
		if githubStatus != nil {
			audit = append(audit, "github_status", githubStatus)
		}
		a.logger.Info("GitHub operation", audit...)
	}
}

func (a *api) authenticate(authorization string) string {
	scheme, token, found := strings.Cut(authorization, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	for id, agent := range a.settings.Agents {
		if subtle.ConstantTimeCompare([]byte(token), []byte(agent.Token)) == 1 {
			return id
		}
	}
	return ""
}

func (a *api) execute(r *http.Request, agentID, repo, operation string, number int64, payload map[string]any) (map[string]any, *bridgeError) {
	if agentID == "" {
		return nil, failure(401, "unauthenticated", "Provide a valid agent token.")
	}
	if !slices.Contains(a.settings.Agents[agentID].Repositories[repo], operation) {
		return nil, failure(403, "forbidden", "This agent cannot perform the operation on this repository.")
	}
	spec := a.settings.Repositories[repo]
	switch operation {
	case createIssue:
		if problem := prepareCreateIssue(payload); problem != nil {
			return nil, problem
		}
		return a.github.createIssue(r.Context(), repo, spec, payload)
	case createPull:
		return a.github.createPull(r.Context(), repo, spec, payload)
	case listIssues:
		query, problem := issueListQuery(r.URL.RawQuery)
		if problem != nil {
			return nil, problem
		}
		return a.github.listOpenIssues(r.Context(), repo, spec, query)
	case createComment:
		return a.github.createComment(r.Context(), repo, spec, number, payload)
	default:
		if operation == updateIssue {
			if labels, ok := payload["labels"].([]string); ok {
				normalizeSourceLabels(labels)
				if _, problem := statusLabel(labels); problem != nil {
					return nil, problem
				}
				if problem := validateWorkflowLabels(labels); problem != nil {
					return nil, problem
				}
			}
		}
		lock := &a.locks[(maphash.String(a.lockSeed, repo)+uint64(number))%uint64(len(a.locks))]
		lock.Lock()
		defer lock.Unlock()
		return a.github.changeIssue(r.Context(), repo, spec, number, payload)
	}
}

func issueListQuery(rawQuery string) (url.Values, *bridgeError) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, invalid("query", "invalid_query")
	}
	for field, values := range query {
		path := "query." + field
		if len(values) != 1 {
			return nil, invalid(path, "multiple_values")
		}
		switch field {
		case "page", "per_page":
			n, err := strconv.ParseInt(values[0], 10, 32)
			if err != nil || n < 1 || (field == "per_page" && n > 100) {
				return nil, invalid(path, "invalid_pagination")
			}
			query.Set(field, strconv.FormatInt(n, 10))
		case "labels":
			for label := range strings.SplitSeq(values[0], ",") {
				if strings.TrimSpace(label) == "" {
					return nil, invalid(path, "value_error")
				}
			}
		default:
			return nil, invalid(path, "extra_forbidden")
		}
	}
	query.Set("state", "open")
	return query, nil
}

func invalid(path, code string) *bridgeError {
	problem := failure(422, "invalid_request", "Request validation failed.")
	problem.details = map[string]any{"fields": []map[string]string{{"path": path, "code": code}}}
	return problem
}

func writeError(w http.ResponseWriter, problem *bridgeError) {
	body := map[string]any{
		"code": problem.code, "message": problem.message, "request_id": w.Header().Get("X-Request-ID"),
	}
	if problem.details != nil {
		body["details"] = problem.details
	}
	if problem.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if problem.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(problem.retryAfter, 10))
	}
	writeJSON(w, problem.status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func parsePayload(body io.Reader, operation string) (map[string]any, *bridgeError) {
	var raw map[string]json.RawMessage
	data, err := io.ReadAll(body)
	if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &raw) != nil || raw == nil {
		return nil, invalid("body", "invalid_json_object")
	}

	required := []string{"title"}
	allowed := []string{"title", "body"}
	payload := make(map[string]any, len(raw))
	switch operation {
	case createIssue:
		allowed = append(allowed, "labels")
		payload["body"] = ""
	case updateIssue:
		allowed = append(allowed, "labels", "old_status")
		required = nil
		_, hasOldStatus := raw["old_status"]
		if len(raw) == 0 || (len(raw) == 1 && hasOldStatus) {
			return nil, invalid("body", "value_error")
		}
		if _, hasLabels := raw["labels"]; hasLabels {
			required = []string{"old_status"}
		}
	case closeIssue:
		required, allowed = []string{"reason"}, []string{"reason"}
	case createComment:
		required, allowed = []string{"body"}, []string{"body"}
	case createPull:
		required = append(required, "head", "base")
		allowed = append(allowed, "head", "base", "draft")
		payload["body"], payload["draft"] = "", true
	}
	for _, field := range required {
		if _, present := raw[field]; !present {
			return nil, invalid("body."+field, "missing")
		}
	}
	for field, rawValue := range raw {
		path := "body." + field
		if !slices.Contains(allowed, field) {
			return nil, invalid(path, "extra_forbidden")
		}
		if field == "labels" {
			var labels []string
			if json.Unmarshal(rawValue, &labels) != nil || labels == nil {
				return nil, invalid(path, "list_type")
			}
			for i, label := range labels {
				if strings.TrimSpace(label) == "" {
					return nil, invalid(fmt.Sprintf("%s.%d", path, i), "value_error")
				}
			}
			payload[field] = labels
			continue
		}
		if field == "draft" {
			var draft *bool
			if json.Unmarshal(rawValue, &draft) != nil || draft == nil {
				return nil, invalid(path, "bool_type")
			}
			payload[field] = *draft
			continue
		}
		var value *string
		if field == "old_status" && bytes.Equal(rawValue, []byte("null")) {
			payload[field] = ""
			continue
		}
		if json.Unmarshal(rawValue, &value) != nil || value == nil {
			return nil, invalid(path, "string_type")
		}
		switch field {
		case "old_status":
			*value = canonicalStatus(*value)
			if !slices.Contains(validStatuses, *value) {
				return nil, invalid("body.old_status", "invalid_status_label")
			}
		case "title":
			*value = strings.TrimSpace(*value)
			if *value == "" || utf8.RuneCountInString(*value) > 256 {
				return nil, invalid(path, "value_error")
			}
		case "body":
			if operation == createComment && strings.TrimSpace(*value) == "" {
				return nil, invalid(path, "value_error")
			}
			if utf8.RuneCountInString(*value) > 65536 {
				return nil, invalid(path, "string_too_long")
			}
		case "head", "base":
			if !validBranch(*value) {
				return nil, invalid(path, "value_error")
			}
		case "reason":
			if *value != "completed" && *value != "not_planned" {
				return nil, invalid(path, "literal_error")
			}
		}
		payload[field] = *value
	}
	if operation == closeIssue {
		return map[string]any{"state": "closed", "state_reason": payload["reason"]}, nil
	}
	if operation == createPull && payload["head"] == payload["base"] {
		return nil, invalid("body", "value_error")
	}
	return payload, nil
}

func validBranch(value string) bool {
	if value == "@" || strings.HasPrefix(value, "-") || strings.HasSuffix(value, ".") ||
		strings.Contains(value, "..") || strings.Contains(value, "@{") || utf8.RuneCountInString(value) > 255 {
		return false
	}
	if strings.ContainsFunc(value, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune(`~^:?*[\`, r)
	}) {
		return false
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
