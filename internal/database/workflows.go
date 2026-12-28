package database

import (
	"context"
	"encoding/json"
	"sort"
	"time"
)

// WorkflowSummary describes the job at one successful event. A successful
// transaction can still record a failed step. Keep task payloads on the run.
type WorkflowSummary struct {
	Job        string    `json:"job"`
	RunID      string    `json:"runId"`
	RecordedAt time.Time `json:"recordedAt"`
	State      string    `json:"state"`
	Done       int       `json:"done"`
	Total      int       `json:"total"`
	Focus      []string  `json:"focus,omitempty"`
}

type workflowStep struct {
	Status string   `json:"status"`
	Needs  []string `json:"needs"`
}

// Only link to a snapshot whose steps can be shown in dependency order.
func validDependencies(steps map[string]workflowStep) bool {
	visited := make(map[string]bool)
	var visit func(string) bool
	visit = func(name string) bool {
		if complete, seen := visited[name]; seen {
			return complete
		}
		step, ok := steps[name]
		if !ok || step.Needs == nil || name == "" || len(name) > 96 {
			return false
		}
		visited[name] = false
		for _, parent := range step.Needs {
			if !visit(parent) {
				return false
			}
		}
		visited[name] = true
		return true
	}
	for name := range steps {
		if !visit(name) {
			return false
		}
	}
	return true
}

func (s *Store) recentWorkflows(ctx context.Context, automationID string) ([]WorkflowSummary, error) {
	// Bound the scan by creation time using runs_automation_idx, then use
	// completion order because events can finish out of order.
	rows, err := s.pool.Query(ctx, `
		SELECT id, finished_at, result->'workflow'
		FROM (
			SELECT id, finished_at, result, status FROM runs WHERE automation_id = $1
			ORDER BY created_at DESC, id DESC LIMIT 100
		) recent
		WHERE status = 'succeeded' AND finished_at IS NOT NULL AND result ? 'workflow'
		ORDER BY finished_at DESC, id DESC`, automationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var summaries []WorkflowSummary
	seen := map[string]bool{}
	for rows.Next() {
		var item WorkflowSummary
		var raw []byte
		if err := rows.Scan(&item.RunID, &item.RecordedAt, &raw); err != nil {
			return nil, err
		}
		var workflow struct {
			Job   string                  `json:"job"`
			State string                  `json:"state"`
			Steps map[string]workflowStep `json:"steps"`
		}
		if json.Unmarshal(raw, &workflow) != nil || workflow.Job == "" || len(workflow.Job) > 256 || seen[workflow.Job] {
			continue
		}
		if workflow.State == "superseded" {
			seen[workflow.Job] = true
			continue
		}
		item.Job, item.Total = workflow.Job, len(workflow.Steps)
		if item.Total == 0 || !validDependencies(workflow.Steps) {
			continue
		}
		groups := make(map[string][]string)
		valid := true
		for name, step := range workflow.Steps {
			switch step.Status {
			case "done":
				item.Done++
			case "failed", "retry", "running", "ready", "waiting":
				groups[step.Status] = append(groups[step.Status], name)
			default:
				valid = false
			}
		}
		if !valid {
			continue
		}
		item.State = "complete"
		for _, state := range []string{"failed", "retry", "running", "ready", "waiting"} {
			if names := groups[state]; len(names) != 0 {
				sort.Strings(names)
				item.State, item.Focus = state, names[:min(3, len(names))]
				break
			}
		}
		seen[workflow.Job] = true
		summaries = append(summaries, item)
	}
	return summaries, rows.Err()
}
