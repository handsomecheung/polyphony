package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	createIssue   = "create_issue"
	listIssues    = "list_issues"
	updateIssue   = "update_issue"
	closeIssue    = "close_issue"
	createComment = "create_issue_comment"
	createPull    = "create_pull_request"
)

var (
	repoPartPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)
	agentIDPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	tokenPattern    = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{32,256}$`)
)

type repository struct {
	ID             int64 `json:"repository_id,string"`
	InstallationID int64 `json:"installation_id,string"`
}

type agent struct {
	Token        string              `json:"token"`
	Repositories map[string][]string `json:"repositories"`
}

type settings struct {
	ClientID     string                `json:"github_app_client_id"`
	Repositories map[string]repository `json:"repositories"`
	Agents       map[string]agent      `json:"agents"`
}

func loadSettings(path string) (settings, error) {
	var config settings
	file, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return config, errors.New("invalid ghbridge configuration JSON")
	}
	return config, config.validate()
}

func (s settings) validate() error {
	if !clientIDPattern.MatchString(s.ClientID) || len(s.Repositories) == 0 || len(s.Agents) == 0 {
		return errors.New("configure a GitHub App client ID, at least one repository, and at least one agent")
	}
	ids := make(map[int64]bool)
	for name, repo := range s.Repositories {
		owner, repoName, found := strings.Cut(name, "/")
		if !found || name != strings.ToLower(name) || !validRepoPart(owner) || !validRepoPart(repoName) {
			return errors.New("repository keys must be lowercase owner/name pairs")
		}
		if repo.ID <= 0 || repo.InstallationID <= 0 || ids[repo.ID] {
			return errors.New("repositories must have unique positive repository IDs and positive installation IDs")
		}
		ids[repo.ID] = true
	}
	tokens := make(map[string]bool)
	for name, agent := range s.Agents {
		if !agentIDPattern.MatchString(name) || !tokenPattern.MatchString(agent.Token) || tokens[agent.Token] {
			return errors.New("configure valid agent IDs and unique tokens of 32–256 bearer characters")
		}
		tokens[agent.Token] = true
		if len(agent.Repositories) == 0 {
			return errors.New("configure at least one grant for each agent")
		}
		for repo, operations := range agent.Repositories {
			if _, found := s.Repositories[repo]; !found || len(operations) == 0 {
				return errors.New("agent grants must reference configured repositories and operations")
			}
			for _, operation := range operations {
				if !slices.Contains([]string{createIssue, listIssues, updateIssue, closeIssue, createComment, createPull}, operation) {
					return errors.New("unknown operation in agent grant")
				}
			}
		}
	}
	return nil
}

func validRepoPart(value string) bool {
	return value != "." && value != ".." && repoPartPattern.MatchString(value)
}
