package notification

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/rvben/werkt/internal/domain"
)

type Message struct {
	EventType    string     `json:"eventType"`
	AutomationID string     `json:"automationId"`
	SubjectID    string     `json:"subjectId"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	URL          string     `json:"url"`
	URLTitle     string     `json:"urlTitle,omitempty"`
	Priority     string     `json:"priority"`
	Tags         []string   `json:"tags"`
	OccurredAt   time.Time  `json:"occurredAt"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
}

func Render(eventType, automationID, subjectID string, payload json.RawMessage, publicURL string, occurredAt time.Time) (Message, error) {
	var data struct {
		ApprovalID  string    `json:"approvalId"`
		RunID       string    `json:"runId"`
		Title       string    `json:"title"`
		Body        string    `json:"body"`
		Priority    string    `json:"priority"`
		Description string    `json:"description"`
		Status      string    `json:"status"`
		ResolvedBy  string    `json:"resolvedBy"`
		URL         string    `json:"url"`
		URLTitle    string    `json:"urlTitle"`
		ExpiresAt   time.Time `json:"expiresAt"`
		Attempts    int       `json:"attempts"`
		Reason      string    `json:"reason"`
		Failures    int       `json:"failureCount"`
	}
	if err := json.Unmarshal(payload, &data); err != nil {
		return Message{}, fmt.Errorf("decode notification payload: %w", err)
	}
	message := Message{
		EventType: eventType, AutomationID: automationID, SubjectID: subjectID,
		Priority: "default", OccurredAt: occurredAt.UTC(),
	}
	switch eventType {
	case "notification.test":
		message.Title = "Werkt notification test"
		message.Body = "The durable notification delivery path is working."
		message.URL = strings.TrimRight(publicURL, "/") + "/app/"
		message.Tags = []string{"white_check_mark"}
	case "automation.notification":
		message.Title = fallback(data.Title, automationID)
		message.Body = truncateBody(fallback(data.Body, "Open Werkt to inspect this automation run."), 1000)
		message.URL = runURL(publicURL, fallback(data.RunID, subjectID))
		// The stored payload is checked again: a link that does not pass is
		// replaced by the run, never delivered as written.
		if link := strings.TrimSpace(data.URL); link != "" && domain.ValidateNotificationLink(link) == nil {
			message.URL = link
			if label := strings.TrimSpace(data.URLTitle); domain.ValidateNotificationLinkLabel(label, link) == nil {
				message.URLTitle = label
			}
		}
		message.Priority = fallback(data.Priority, "default")
		message.Tags = []string{"automation"}
	case "approval.requested":
		message.Title = "Approval needed: " + fallback(data.Title, automationID)
		message.Body = compactBody(data.Description, "Open Werkt to review this request.")
		if !data.ExpiresAt.IsZero() {
			message.Body += " Expires " + data.ExpiresAt.UTC().Format(time.RFC3339) + "."
		}
		message.URL = approvalURL(publicURL)
		message.Priority = "default"
		message.Tags = []string{"approval", "inbox_tray"}
		if !data.ExpiresAt.IsZero() {
			expiresAt := data.ExpiresAt.UTC()
			message.ExpiresAt = &expiresAt
		}
	case "approval.expiring":
		message.Title = "Approval expiring: " + fallback(data.Title, automationID)
		message.Body = "This request still needs a decision."
		if !data.ExpiresAt.IsZero() {
			message.Body += " It expires " + data.ExpiresAt.UTC().Format(time.RFC3339) + "."
		}
		message.URL = approvalURL(publicURL)
		message.Priority = "high"
		message.Tags = []string{"approval", "hourglass_flowing_sand"}
		if !data.ExpiresAt.IsZero() {
			expiresAt := data.ExpiresAt.UTC()
			message.ExpiresAt = &expiresAt
		}
	case "approval.resolved":
		message.Title = "Approval " + fallback(data.Status, "resolved") + ": " + fallback(data.Title, automationID)
		message.Body = "The decision was recorded in Werkt."
		message.URL = approvalURL(publicURL)
		message.Tags = []string{"approval", "white_check_mark"}
	case "run.failed", "run.recovered":
		message.URL = runURL(publicURL, fallback(data.RunID, subjectID))
		message.URLTitle = "View run diagnostics"
		if eventType == "run.recovered" {
			message.Title = recoveryTitle(data.Reason, automationID)
			message.Body = "Werkt confirmed a successful run."
			if data.Failures > 0 {
				message.Body = fmt.Sprintf("Two runs succeeded after %s.", countPhrase(data.Failures, "failed run"))
			}
			message.Tags = []string{"white_check_mark", "automation"}
			break
		}
		message.Title, message.Body = failureCopy(data.Reason, automationID, data.Attempts)
		message.Priority = "high"
		message.Tags = []string{"warning", "automation"}
	default:
		return Message{}, fmt.Errorf("unsupported notification event %q", eventType)
	}
	return message, nil
}

// LinkLabel is what a provider's link button says: the automation's own label
// for a link it chose, otherwise the Werkt page the message opens.
func (m Message) LinkLabel() string {
	if m.URLTitle != "" {
		return m.URLTitle
	}
	return "Open in Werkt"
}

func approvalURL(publicURL string) string {
	return appURL(publicURL, map[string]string{"view": "approvals", "approvalStatus": "pending"})
}

func runURL(publicURL, runID string) string {
	return appURL(publicURL, map[string]string{"view": "runs", "run": runID})
}

func appURL(publicURL string, values map[string]string) string {
	base, err := url.Parse(strings.TrimRight(publicURL, "/") + "/app/")
	if err != nil {
		return ""
	}
	query := base.Query()
	for key, value := range values {
		if value != "" {
			query.Set(key, value)
		}
	}
	base.RawQuery = query.Encode()
	return base.String()
}

func fallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}

func compactBody(value, fallback string) string {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return fallback
	}
	return truncateBody(value, 500)
}

func truncateBody(value string, maximum int) string {
	runes := []rune(value)
	if len(runes) <= maximum {
		return value
	}
	return string(runes[:maximum-1]) + "…"
}

func failureCopy(reason, automation string, attempts int) (string, string) {
	switch reason {
	case "runner_capacity":
		return "Runner capacity exhausted: " + automation,
			"The runner could not start this automation. Check available host memory and active VM commitments."
	case "runner_unreachable":
		return "Runner unreachable: " + automation,
			"Werkt could not reach the runner to start this automation. Check that the runner is up and the connection to it."
	case "upstream_authentication":
		return "Credential rejected: " + automation,
			"The upstream service rejected the automation credential. Verify the configured secret and its access."
	case "upstream_unavailable":
		return "Dependency unavailable: " + automation,
			"The automation could not complete its upstream request after " + countPhrase(attempts, "attempt") + ". Check the dependency and the run diagnostics."
	case "run_timeout":
		return "Run exceeded time limit: " + automation,
			"The automation reached its execution deadline after " + countPhrase(attempts, "attempt") + ". Check where the work stalled."
	default:
		return "Run needs attention: " + automation,
			"The automation stopped after " + countPhrase(attempts, "attempt") + ". Open the run to inspect its redacted error and logs."
	}
}

func recoveryTitle(reason, automation string) string {
	switch reason {
	case "runner_capacity":
		return "Runner available: " + automation
	case "runner_unreachable":
		return "Runner reachable: " + automation
	case "upstream_authentication":
		return "Upstream access restored: " + automation
	case "upstream_unavailable":
		return "Dependency responding: " + automation
	case "run_timeout":
		return "Runs within time limit: " + automation
	default:
		return "Runs recovered: " + automation
	}
}

func countPhrase(count int, singular string) string {
	if count == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %ss", count, singular)
}
