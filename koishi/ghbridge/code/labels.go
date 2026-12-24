package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	labelSourceMuse = "source:muse"
	labelManualOnly = "manual-only"
	labelAttempt1   = "attempt:1"
	labelAttempt2   = "attempt:2"
)

var appLabelPattern = regexp.MustCompile(`^app:[a-z0-9][a-z0-9._-]{0,45}$`)

type labelDefinition struct {
	Color       string
	Description string
}

var workflowLabelNames = []string{
	statusNeedsTriage,
	statusNeedsFix,
	statusInProgress,
	statusInReview,
	statusReadyForQA,
	statusVerified,
	statusNeedsHuman,
	labelSourceMuse,
	labelManualOnly,
	labelAttempt1,
	labelAttempt2,
}

var workflowLabelDefinitions = map[string]labelDefinition{
	statusNeedsTriage: {Color: "fbca04", Description: "Newly created issue awaiting human triage and confirmation"},
	statusNeedsFix:    {Color: "d73a4a", Description: "Open for a coding agent to claim or retry"},
	statusInProgress:  {Color: "1d76db", Description: "Claimed by a coding agent working on a branch"},
	statusInReview:    {Color: "5319e7", Description: "Pull request opened and awaiting deployment to Dev"},
	statusReadyForQA:  {Color: "0e8a16", Description: "Dev deployment passed health checks and awaits Muse"},
	statusVerified:    {Color: "006b75", Description: "Muse verified the fix and the pull request awaits merge"},
	statusNeedsHuman:  {Color: "b60205", Description: "Automation is paused for human intervention"},
	labelSourceMuse:   {Color: "c5def5", Description: "Issue discovered by Muse"},
	labelManualOnly:   {Color: "d93f0b", Description: "High-risk work that must be handled by a human"},
	labelAttempt1:     {Color: "e4e669", Description: "Coding agent claim attempt 1"},
	labelAttempt2:     {Color: "e4e669", Description: "Coding agent claim attempt 2"},
}

func workflowLabelDefinition(name string) (labelDefinition, bool) {
	if definition, ok := workflowLabelDefinitions[name]; ok {
		return definition, true
	}
	if appLabelPattern.MatchString(name) {
		return labelDefinition{Color: "bfdadc", Description: "Routes the issue to the affected monorepo project"}, true
	}
	return labelDefinition{}, false
}

func validateWorkflowLabels(labels []string) *bridgeError {
	allowed := strings.Join(append(slices.Clone(workflowLabelNames), "app:<project>"), ", ")
	for i, label := range labels {
		if _, ok := workflowLabelDefinition(label); !ok {
			return invalidStatus(fmt.Sprintf("body.labels.%d", i), "unknown_workflow_label",
				fmt.Sprintf("Label %q is not defined in the issue label workflow. Allowed labels: %s.", label, allowed))
		}
	}
	return nil
}
