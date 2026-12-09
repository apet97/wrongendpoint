package workflow

import (
	"fmt"
	"regexp"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var stepName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,39}$`)

func Validate(d api.WorkflowDefinition) error {
	if len(d.Name) == 0 || len(d.Name) > 100 || len(d.Steps) == 0 || len(d.Steps) > 16 {
		return fmt.Errorf("a workflow requires a name and 1–16 steps")
	}
	seen := make(map[string]bool, len(d.Steps))
	for _, step := range d.Steps {
		if !stepName.MatchString(step.ID) || seen[step.ID] {
			return fmt.Errorf("step IDs must be distinct and start with a letter")
		}
		deps := make(map[string]bool, len(step.After))
		for _, dep := range step.After {
			if !seen[dep] || deps[dep] {
				return fmt.Errorf("step %s must reference distinct earlier steps", step.ID)
			}
			deps[dep] = true
		}
		seen[step.ID] = true
		if step.When != "" {
			if _, err := rules.CompileExpression(step.When, true); err != nil {
				return fmt.Errorf("step %s condition: %w", step.ID, err)
			}
		}
		switch step.Kind {
		case "branch", "join", "approval", "delay", "http", "connector", "publish", "subflow":
		default:
			return fmt.Errorf("step %s has an unknown action", step.ID)
		}
		if step.Mapping != nil && (!mappedKind(step.Kind) || !ids.Valid(step.Mapping.ID) || step.Mapping.Revision < 1) {
			return fmt.Errorf("step %s has an invalid mapping revision", step.ID)
		}
		if (step.Kind == "connector") != (step.Connector != nil) ||
			step.Connector != nil && (!ids.Valid(step.Connector.BindingID) || step.Connector.Action == "" || step.Connector.Version < 1 || step.Mapping == nil) {
			return fmt.Errorf("step %s needs a catalog action, binding and mapping revision", step.ID)
		}
		if (step.Kind == "publish") != (step.Publication != nil) ||
			step.Publication != nil && (!ids.Valid(step.Publication.PublisherID) || !TopicName.MatchString(step.Publication.Topic) || step.Mapping == nil) {
			return fmt.Errorf("step %s needs a publisher, topic and mapping revision", step.ID)
		}
		if step.Kind == "approval" && step.When != "" {
			return fmt.Errorf("approval %s cannot have a condition", step.ID)
		}
		if step.Kind == "branch" && step.When == "" {
			return fmt.Errorf("branch %s needs a condition", step.ID)
		}
		if step.Kind == "join" && len(step.After) < 2 {
			return fmt.Errorf("join %s needs at least two dependencies", step.ID)
		}
		if step.Repeat < 0 || step.Repeat > 8 || (step.Repeat > 1 && step.Kind != "delay" && step.Kind != "http") {
			return fmt.Errorf("step %s has an invalid repeat bound", step.ID)
		}
		if step.Kind == "delay" && (step.Seconds < 1 || step.Seconds > 3600) || step.Kind != "delay" && step.Seconds != 0 {
			return fmt.Errorf("step %s has an invalid delay", step.ID)
		}
		if step.Kind == "http" && !ids.Valid(step.DestinationID) || step.Kind != "http" && (step.DestinationID != "" || step.DestinationRev != 0) {
			return fmt.Errorf("step %s has an invalid destination", step.ID)
		}
		if step.Kind == "subflow" && (!ids.Valid(step.WorkflowID) || step.Revision < 1) ||
			step.Kind != "subflow" && (step.WorkflowID != "" || step.Revision != 0) {
			return fmt.Errorf("step %s has an invalid subflow revision", step.ID)
		}
	}
	return nil
}

var TopicName = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,79}$`)

func mappedKind(kind string) bool {
	return kind == "http" || kind == "connector" || kind == "publish"
}
