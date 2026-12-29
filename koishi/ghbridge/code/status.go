package main

import (
	"fmt"
	"slices"
	"strings"
)

const (
	statusNeedsTriage    = "status:needs-triage"
	statusNeedsFix       = "status:needs-fix"
	statusInProgress     = "status:in-progress"
	statusReadyForQADev  = "status:ready-for-qa-dev"
	statusVerifiedDev    = "status:verified-dev"
	statusInReview       = "status:in-review"
	statusReadyForQAProd = "status:ready-for-qa-prod"
	statusVerifiedProd   = "status:verified-prod"
	statusNeedsHuman     = "status:needs-human"
	statusPrefix         = "status:"
)

var validStatuses = []string{
	statusNeedsTriage,
	statusNeedsFix,
	statusInProgress,
	statusReadyForQADev,
	statusVerifiedDev,
	statusInReview,
	statusReadyForQAProd,
	statusVerifiedProd,
	statusNeedsHuman,
}

var allowedTransitions = map[string][]string{
	statusNeedsTriage:    {statusNeedsFix, statusNeedsHuman},
	statusNeedsFix:       {statusInProgress, statusNeedsHuman},
	statusInProgress:     {statusReadyForQADev, statusNeedsFix, statusNeedsHuman},
	statusReadyForQADev:  {statusVerifiedDev, statusNeedsFix, statusNeedsHuman},
	statusVerifiedDev:    {statusInReview, statusNeedsHuman},
	statusInReview:       {statusInProgress, statusReadyForQAProd, statusNeedsHuman},
	statusReadyForQAProd: {statusVerifiedProd, statusNeedsHuman},
	statusVerifiedProd:   {},
	statusNeedsHuman:     {},
}

func invalidStatus(path, code, message string) *bridgeError {
	problem := failure(422, "invalid_request", message)
	problem.details = map[string]any{
		"fields": []map[string]string{{"path": path, "code": code}},
	}
	return problem
}

// statusLabel returns the single status label in labels. Duplicate copies of
// the same status are accepted; unknown or conflicting statuses are rejected.
func statusLabel(labels []string) (string, *bridgeError) {
	var status string
	for _, label := range labels {
		if !strings.HasPrefix(label, statusPrefix) {
			continue
		}
		if !slices.Contains(validStatuses, label) {
			return "", invalidStatus("body.labels", "invalid_status_label",
				fmt.Sprintf("Unknown status label %q. Valid status labels: %s.", label, strings.Join(validStatuses, ", ")))
		}
		if status != "" && status != label {
			return "", invalidStatus("body.labels", "multiple_status_labels",
				"An issue can have only one status:* label. Provide a single status in the labels array.")
		}
		status = label
	}
	return status, nil
}

// normalizeStatusLabels keeps exactly one copy of status and removes any other
// status:* labels while preserving the remaining labels.
func normalizeStatusLabels(labels []string, status string) []string {
	normalized := make([]string, 0, len(labels)+1)
	added := false
	for _, label := range labels {
		if strings.HasPrefix(label, statusPrefix) {
			if !added {
				normalized = append(normalized, status)
				added = true
			}
			continue
		}
		normalized = append(normalized, label)
	}
	if !added {
		normalized = append(normalized, status)
	}
	return normalized
}

func prepareCreateIssue(payload map[string]any) *bridgeError {
	labels, _ := payload["labels"].([]string)
	status, problem := statusLabel(labels)
	if problem != nil {
		return problem
	}
	if problem := validateWorkflowLabels(labels); problem != nil {
		return problem
	}
	if status == statusNeedsFix {
		return invalidStatus("body.labels", "status_needs_fix_not_allowed",
			"New issues must start in status:needs-triage, not status:needs-fix. "+
				"After triage, a human moves the issue to status:needs-fix on GitHub.")
	}
	if status != "" && status != statusNeedsTriage && status != statusNeedsHuman {
		return invalidStatus("body.labels", "invalid_initial_status",
			fmt.Sprintf("New issues must start in status:needs-triage (or status:needs-human for manual-only work), not %s.", status))
	}
	if status == "" {
		status = statusNeedsTriage
	}
	payload["labels"] = normalizeStatusLabels(labels, status)
	return nil
}

func validateUpdateStatus(labels []string, previous string) ([]string, *bridgeError) {
	status, problem := statusLabel(labels)
	if problem != nil {
		return nil, problem
	}
	if status == "" {
		return labels, nil
	}
	if previous == "" || previous == status {
		return normalizeStatusLabels(labels, status), nil
	}
	if !slices.Contains(allowedTransitions[previous], status) {
		return nil, invalidStatus("body.labels", "invalid_status_transition",
			fmt.Sprintf("Cannot move issue from %s to %s. Allowed transitions from %s: %s.",
				previous, status, previous, strings.Join(allowedTransitions[previous], ", ")))
	}
	if previous == statusNeedsTriage && status == statusNeedsFix {
		problem := failure(403, "forbidden",
			"Only a human can move an issue from status:needs-triage to status:needs-fix on GitHub; agents cannot perform this transition through ghbridge.")
		problem.details = map[string]any{"from": previous, "to": status}
		return nil, problem
	}
	return normalizeStatusLabels(labels, status), nil
}

func canonicalStatus(name string) string {
	switch name {
	case "status:awaiting-dev-deploy":
		return statusInProgress
	case "status:ready-for-qa":
		return statusReadyForQADev
	case "status:verified":
		return statusVerifiedDev
	default:
		return name
	}
}

func currentStatusLabel(labels []gitHubLabel) string {
	var unknown string
	for _, label := range labels {
		status := canonicalStatus(label.Name)
		if slices.Contains(validStatuses, status) {
			return status
		}
		// An unrecognized status must not match an explicit null old_status.
		if strings.HasPrefix(status, statusPrefix) {
			unknown = status
		}
	}
	return unknown
}
