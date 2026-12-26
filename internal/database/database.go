package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rvben/werkt/internal/domain"
	provenancepkg "github.com/rvben/werkt/internal/provenance"
	"github.com/rvben/werkt/internal/schedule"
)

var (
	ErrRunLeaseLost                  = errors.New("run lease ownership was lost")
	ErrDeploymentLeaseLost           = errors.New("deployment lease ownership was lost")
	ErrDeploymentIdempotencyConflict = errors.New("deployment idempotency key was already used for another package")
	ErrDeploymentContentUnverifiable = errors.New("deployment idempotency key predates content digests and the package it recorded is no longer readable")
	ErrDeploymentNotRetryable        = errors.New("deployment is not failed or cancelled")
	ErrDeploymentSourceUnavailable   = errors.New("deployment source is unavailable")
	ErrDeploymentNotCancellable      = errors.New("deployment is already terminal")
	ErrDeploymentCancelled           = errors.New("deployment cancellation was requested")
	ErrAutomationNotFound            = errors.New("automation not found")
	ErrAutomationRevisionChanged     = errors.New("automation active revision changed")
	ErrRevisionNotFound              = errors.New("revision not found for automation")
	ErrRevisionArtifactUnavailable   = errors.New("revision artifact is no longer retained")
	ErrRunNotFound                   = errors.New("run not found")
	ErrDeploymentNotFound            = errors.New("deployment not found")
	ErrTriggerNotFound               = errors.New("enabled trigger not found")
	ErrRetentionPlanNotFound         = errors.New("retention plan not found")
	ErrRetentionPlanExpired          = errors.New("retention plan expired")
	ErrRetentionPlanBusy             = errors.New("retention plan is already being applied")
	ErrSecretNotFound                = errors.New("secret not found")
	ErrSecretInUse                   = errors.New("secret is in use")
	ErrAutomationStateConflict       = errors.New("automation state changed after the run started")
	ErrArtifactProvenanceRequired    = errors.New("valid artifact provenance is required")
	ErrApprovalNotFound              = errors.New("approval not found")
	ErrApprovalResolved              = errors.New("approval is already resolved")
	ErrApprovalExpired               = errors.New("approval has expired")
	ErrApprovalInvalidResponse       = errors.New("approval response is invalid")
	ErrNotificationLeaseLost         = errors.New("notification delivery lease ownership was lost")
	ErrPendingApprovals              = errors.New("automation has pending approvals that a new revision would strand")
)

// PendingApproval names an approval that activating a new revision would make
// unanswerable.
type PendingApproval struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// PendingApprovalsError refuses an activation that would strand approvals. An
// approval is answered only while the revision that opened it is active, so a
// new active revision leaves each one pending until it expires.
type PendingApprovalsError struct {
	AutomationID   string
	ActiveRevision string
	NewRevision    string
	Approvals      []PendingApproval
}

func (e *PendingApprovalsError) Error() string {
	names := make([]string, 0, len(e.Approvals))
	for _, approval := range e.Approvals {
		names = append(names, fmt.Sprintf("%s (%q, expires %s)", approval.ID, approval.Title, approval.ExpiresAt.UTC().Format(time.RFC3339)))
	}
	return fmt.Sprintf(
		"%s has %d pending approval(s) on %s that activating %s would make unanswerable: %s; answer them and retry the deployment, or retry it with strand approvals set to activate anyway",
		e.AutomationID, len(e.Approvals), e.ActiveRevision, e.NewRevision, strings.Join(names, ", "),
	)
}

func (e *PendingApprovalsError) Is(target error) bool { return target == ErrPendingApprovals }

// guardPendingApprovals refuses to replace the active revision while approvals
// opened on it are still answerable, unless the deployment records the
// operator's decision to strand them. Redeploying the active revision changes
// nothing an approval depends on and always passes. The automation row is
// locked so a run cannot open a new approval between this check and the
// activation; CompleteRun takes the matching shared lock. It returns the IDs of
// approvals the deployment strands, for the audit record.
func guardPendingApprovals(ctx context.Context, tx pgx.Tx, automationID, revisionID, deploymentID string) ([]string, error) {
	var active string
	err := tx.QueryRow(ctx, `SELECT COALESCE(active_revision_id, '') FROM automations WHERE id = $1 FOR UPDATE`, automationID).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock automation: %w", err)
	}
	if active == "" || active == revisionID {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, title, expires_at FROM approvals
		WHERE automation_id = $1 AND revision_id = $2 AND status = 'pending' AND expires_at > now()
		ORDER BY created_at, id`, automationID, active)
	if err != nil {
		return nil, fmt.Errorf("list pending approvals: %w", err)
	}
	pending, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PendingApproval, error) {
		var value PendingApproval
		return value, row.Scan(&value.ID, &value.Title, &value.ExpiresAt)
	})
	if err != nil {
		return nil, fmt.Errorf("list pending approvals: %w", err)
	}
	if len(pending) == 0 {
		return nil, nil
	}
	strand := false
	if deploymentID != "" {
		if err := tx.QueryRow(ctx, `SELECT strand_approvals FROM deployments WHERE id = $1`, deploymentID).Scan(&strand); err != nil {
			return nil, fmt.Errorf("read deployment approval override: %w", err)
		}
	}
	if !strand {
		return nil, &PendingApprovalsError{AutomationID: automationID, ActiveRevision: active, NewRevision: revisionID, Approvals: pending}
	}
	ids := make([]string, 0, len(pending))
	for _, approval := range pending {
		ids = append(ids, approval.ID)
	}
	return ids, nil
}

//go:embed migrations/*.sql
var migrationFiles embed.FS

type Store struct {
	pool *pgxpool.Pool
	// dataDir is the root every recorded storage location is relative to. See
	// paths.go for why the store, rather than each caller, owns the join.
	dataDir string
}

type AutomationSummary struct {
	ID               string      `json:"id"`
	Project          string      `json:"project"`
	Folder           string      `json:"folder,omitempty"`
	Description      string      `json:"description,omitempty"`
	Labels           []string    `json:"labels"`
	Enabled          bool        `json:"enabled"`
	ActiveRevisionID string      `json:"activeRevisionId"`
	UpdatedAt        time.Time   `json:"updatedAt"`
	LatestRun        *RunSummary `json:"latestRun,omitempty"`
}

type RunSummary struct {
	ID         string    `json:"id"`
	Status     string    `json:"status"`
	WaitReason string    `json:"waitReason,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

type AutomationFilter struct {
	Project string
	Folder  string
	Label   string
	Query   string
	Enabled *bool
}

type TriggerSummary struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Enabled    bool            `json:"enabled"`
	Config     json.RawMessage `json:"config"`
	NextFireAt *time.Time      `json:"nextFireAt,omitempty"`
}

type RevisionSummary struct {
	ID          string                     `json:"id"`
	ContentHash string                     `json:"contentHash"`
	Active      bool                       `json:"active"`
	Provenance  *domain.ArtifactProvenance `json:"provenance,omitempty"`
	CreatedAt   time.Time                  `json:"createdAt"`
}

type RevisionArtifact struct {
	AutomationID string
	RevisionID   string
	ContentHash  string
	Path         string
	Manifest     domain.Manifest
	Provenance   domain.ArtifactProvenance
}

type AutomationDetail struct {
	AutomationSummary
	Workflows []WorkflowSummary `json:"workflows,omitempty"`
	Manifest  domain.Manifest   `json:"manifest"`
	Triggers  []TriggerSummary  `json:"triggers"`
	Revisions []RevisionSummary `json:"revisions"`
}

type AuditEvent struct {
	ID           string          `json:"id"`
	Action       string          `json:"action"`
	AutomationID string          `json:"automationId"`
	Actor        string          `json:"actor"`
	Details      json.RawMessage `json:"details"`
	CreatedAt    time.Time       `json:"createdAt"`
}

type ListCursor struct {
	CreatedAt time.Time
	ID        string
}

type AuditFilter struct {
	AutomationID string
	Action       string
	Actor        string
	Since        *time.Time
	Until        *time.Time
}

type TriggerIngressPolicy struct {
	Config json.RawMessage
}

// Open connects the control plane to its database and binds it to the data
// directory holding artifacts and deployment sources. The directory is
// required: recorded storage locations are relative to it, and resolving them
// against an empty string would silently produce paths relative to the process
// working directory.
func Open(ctx context.Context, databaseURL, dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("data directory is required to resolve stored artifact and deployment source locations")
	}
	absoluteDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory %q: %w", dataDir, err)
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return &Store{pool: pool, dataDir: absoluteDataDir}, nil
}

// DataDir reports the directory recorded storage locations resolve against.
func (s *Store) DataDir() string {
	return s.dataDir
}

func (s *Store) Close() {
	s.pool.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			name TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("create migration table: %w", err)
	}
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		contents, err := migrationFiles.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return err
		}
		var applied bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, entry.Name()).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(contents)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", entry.Name(), err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, entry.Name()); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", entry.Name(), err)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Deploy(ctx context.Context, value domain.Manifest, contentHash, artifactPath string, provenance domain.ArtifactProvenance) (string, error) {
	return s.deploy(ctx, value, contentHash, artifactPath, provenance, "cli", "", "")
}

func (s *Store) DeployAs(ctx context.Context, value domain.Manifest, contentHash, artifactPath string, provenance domain.ArtifactProvenance, actor string) (string, error) {
	return s.deploy(ctx, value, contentHash, artifactPath, provenance, actor, "", "")
}

// ActivateDeployment publishes an immutable revision and completes its durable
// deployment job in one transaction. A worker that lost its lease cannot
// activate an artifact.
func (s *Store) ActivateDeployment(ctx context.Context, deploymentID, workerID string, value domain.Manifest, contentHash, artifactPath string, provenance domain.ArtifactProvenance, actor string) (string, error) {
	return s.deploy(ctx, value, contentHash, artifactPath, provenance, actor, deploymentID, workerID)
}

func (s *Store) deploy(ctx context.Context, value domain.Manifest, contentHash, artifactPath string, provenance domain.ArtifactProvenance, actor, deploymentID, workerID string) (string, error) {
	validVersion := provenance.Version == 1 && provenance.ToolEnvironment == nil ||
		provenance.Version == 2 && provenancepkg.ValidToolEnvironment(provenance.ToolEnvironment)
	if !validSHA256Hex(contentHash) || !validVersion || provenance.Algorithm != "ed25519" ||
		!validSHA256Digest(provenance.ArtifactDigest) || !validSHA256Digest(provenance.SigningKeyID) ||
		provenance.PublicKey == "" || provenance.Signature == "" ||
		provenance.ContentHash != contentHash || provenance.AutomationID != value.Metadata.Name ||
		!reflect.DeepEqual(provenance.ToolEnvironment, value.Runtime.ResolvedTools) {
		return "", ErrArtifactProvenanceRequired
	}
	manifestJSON, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode manifest: %w", err)
	}
	labelsJSON, err := json.Marshal(value.Metadata.Labels)
	if err != nil {
		return "", fmt.Errorf("encode labels: %w", err)
	}
	recordedArtifactPath, err := s.relativeStorageLocation(artifactPath)
	if err != nil {
		return "", err
	}
	provenanceJSON, err := json.Marshal(provenance)
	if err != nil {
		return "", fmt.Errorf("encode artifact provenance: %w", err)
	}
	revisionID := "rev_" + contentHash[:24]

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	stranded, err := guardPendingApprovals(ctx, tx, value.Metadata.Name, revisionID, deploymentID)
	if err != nil {
		return "", err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO automations (id, project, folder, description, labels)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET
			project = EXCLUDED.project,
			folder = EXCLUDED.folder,
			description = EXCLUDED.description,
			labels = EXCLUDED.labels,
			updated_at = now()`,
		value.Metadata.Name, value.Metadata.Project, value.Metadata.Folder, value.Metadata.Description, labelsJSON)
	if err != nil {
		return "", fmt.Errorf("upsert automation: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO revisions (id, automation_id, content_hash, manifest, artifact_path, provenance)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (automation_id, content_hash) DO UPDATE SET
			artifact_path = EXCLUDED.artifact_path, provenance = EXCLUDED.provenance`,
		revisionID, value.Metadata.Name, contentHash, manifestJSON, recordedArtifactPath, provenanceJSON)
	if err != nil {
		return "", fmt.Errorf("insert revision: %w", err)
	}

	if err := replaceTriggers(ctx, tx, value.Metadata.Name, revisionID, value.Triggers); err != nil {
		return "", err
	}
	if err := replaceSecretReferences(ctx, tx, revisionID, value.SecretReferences()); err != nil {
		return "", err
	}

	if _, err := tx.Exec(ctx, `UPDATE automations SET active_revision_id = $2, updated_at = now() WHERE id = $1`, value.Metadata.Name, revisionID); err != nil {
		return "", fmt.Errorf("activate revision: %w", err)
	}
	deployedDetails := map[string]any{
		"revisionId":   revisionID,
		"contentHash":  contentHash,
		"deploymentId": deploymentID,
		"provenance":   provenanceAuditDetails(provenance),
	}
	if len(stranded) > 0 {
		deployedDetails["strandedApprovals"] = stranded
	}
	if err := insertAuditEvent(ctx, tx, "automation.deployed", value.Metadata.Name, actor, deployedDetails); err != nil {
		return "", fmt.Errorf("audit deployment: %w", err)
	}
	if deploymentID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE deployment_steps
			SET status = $3, finished_at = now()
			WHERE deployment_id = $1 AND id = 'activate' AND status = $2`,
			deploymentID, domain.DeploymentStepRunning, domain.DeploymentStepSucceeded); err != nil {
			return "", fmt.Errorf("complete activation step: %w", err)
		}
		command, err := tx.Exec(ctx, `
			UPDATE deployments
			SET status = $3, revision_id = $4, provenance = $6, error = '', updated_at = now(), finished_at = now(),
				lease_owner = NULL, lease_expires_at = NULL
			WHERE id = $1 AND lease_owner = $2 AND status = $5 AND cancel_requested_at IS NULL`,
			deploymentID, workerID, domain.DeploymentSucceeded, revisionID, domain.DeploymentActivating, provenanceJSON)
		if err != nil {
			return "", fmt.Errorf("complete deployment: %w", err)
		}
		if command.RowsAffected() != 1 {
			return "", deploymentLeaseOrCancellation(ctx, tx, deploymentID)
		}
		if err := insertAuditEvent(ctx, tx, "deployment.succeeded", value.Metadata.Name, actor, map[string]any{
			"deploymentId": deploymentID,
			"revisionId":   revisionID,
			"contentHash":  contentHash,
			"provenance":   provenanceAuditDetails(provenance),
		}); err != nil {
			return "", fmt.Errorf("audit successful deployment: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return revisionID, nil
}

func validSHA256Digest(value string) bool {
	return strings.HasPrefix(value, "sha256:") && validSHA256Hex(strings.TrimPrefix(value, "sha256:"))
}

func validSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func provenanceAuditDetails(value domain.ArtifactProvenance) map[string]any {
	if value.ArtifactDigest == "" {
		return nil
	}
	return map[string]any{
		"artifactDigest":  value.ArtifactDigest,
		"signingKeyId":    value.SigningKeyID,
		"runtimeImage":    value.RuntimeImage,
		"buildImage":      value.BuildImage,
		"toolEnvironment": value.ToolEnvironment,
	}
}

func replaceTriggers(ctx context.Context, tx pgx.Tx, automationID, revisionID string, triggers []domain.Trigger) error {
	if _, err := tx.Exec(ctx, `DELETE FROM triggers WHERE automation_id = $1`, automationID); err != nil {
		return fmt.Errorf("replace triggers: %w", err)
	}
	for _, trigger := range triggers {
		configJSON := []byte("{}")
		var err error
		if trigger.Config != nil {
			configJSON, err = json.Marshal(trigger.Config)
			if err != nil {
				return fmt.Errorf("encode trigger %s: %w", trigger.ID, err)
			}
		}
		var nextFireAt *time.Time
		if trigger.Type == "schedule" && trigger.IsEnabled() {
			nextFireAt, err = planSchedule(ctx, tx, automationID, trigger.ID, trigger.Config, time.Now())
			if err != nil {
				return fmt.Errorf("calculate schedule %s: %w", trigger.ID, err)
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO triggers (automation_id, id, revision_id, type, config, enabled, next_fire_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			automationID, trigger.ID, revisionID, trigger.Type, configJSON, trigger.IsEnabled(), nextFireAt); err != nil {
			return fmt.Errorf("insert trigger %s: %w", trigger.ID, err)
		}
	}
	return nil
}

// RollbackAutomation atomically reactivates an existing immutable revision and
// reconstructs its trigger set. Repeating the same rollback is a safe no-op.
func (s *Store) RollbackAutomation(ctx context.Context, automationID, revisionID, actor string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var currentRevision string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(active_revision_id, '') FROM automations WHERE id = $1 FOR UPDATE`, automationID).Scan(&currentRevision); errors.Is(err, pgx.ErrNoRows) {
		return false, ErrAutomationNotFound
	} else if err != nil {
		return false, err
	}
	var manifestJSON []byte
	var artifactPath string
	if err := tx.QueryRow(ctx, `
		SELECT manifest, artifact_path FROM revisions
		WHERE id = $1 AND automation_id = $2 FOR UPDATE`, revisionID, automationID).
		Scan(&manifestJSON, &artifactPath); errors.Is(err, pgx.ErrNoRows) {
		return false, ErrRevisionNotFound
	} else if err != nil {
		return false, err
	}
	if artifactPath == "" {
		return false, ErrRevisionArtifactUnavailable
	}
	if currentRevision == revisionID {
		return false, tx.Commit(ctx)
	}
	var value domain.Manifest
	if err := json.Unmarshal(manifestJSON, &value); err != nil {
		return false, fmt.Errorf("decode revision manifest: %w", err)
	}
	if err := replaceTriggers(ctx, tx, automationID, revisionID, value.Triggers); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE automations SET active_revision_id = $2, updated_at = now() WHERE id = $1`, automationID, revisionID); err != nil {
		return false, err
	}
	if err := insertAuditEvent(ctx, tx, "automation.rolled_back", automationID, actor, map[string]any{
		"fromRevisionId": currentRevision,
		"toRevisionId":   revisionID,
	}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s *Store) IngestEvent(ctx context.Context, automationID, triggerID, expectedType, externalID string, occurredAt time.Time, data json.RawMessage, metadata map[string]any) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	runID, created, err := enqueueEvent(ctx, tx, automationID, triggerID, expectedType, externalID, occurredAt, data, metadata)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return runID, created, nil
}

func (s *Store) GetTriggerIngressPolicy(ctx context.Context, automationID, triggerID, expectedType string) (TriggerIngressPolicy, error) {
	var policy TriggerIngressPolicy
	err := s.pool.QueryRow(ctx, `
		SELECT t.config
		FROM triggers t
		JOIN automations a ON a.id = t.automation_id AND a.active_revision_id = t.revision_id
		WHERE t.automation_id = $1 AND t.id = $2 AND t.type = $3
			AND t.enabled = true AND a.enabled = true`, automationID, triggerID, expectedType).
		Scan(&policy.Config)
	if errors.Is(err, pgx.ErrNoRows) {
		return TriggerIngressPolicy{}, ErrTriggerNotFound
	}
	return policy, err
}

func enqueueEvent(ctx context.Context, tx pgx.Tx, automationID, triggerID, expectedType, externalID string, occurredAt time.Time, data json.RawMessage, metadata map[string]any) (string, bool, error) {
	var revisionID, triggerType string
	var manifestJSON, triggerConfigJSON []byte
	err := tx.QueryRow(ctx, `
		SELECT t.revision_id, t.type, t.config, r.manifest
		FROM triggers t
		JOIN automations a ON a.id = t.automation_id AND a.active_revision_id = t.revision_id
		JOIN revisions r ON r.id = t.revision_id
		WHERE t.automation_id = $1 AND t.id = $2 AND t.type = $3
			AND t.enabled = true AND a.enabled = true`, automationID, triggerID, expectedType).
		Scan(&revisionID, &triggerType, &triggerConfigJSON, &manifestJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("enabled %s trigger %s/%s not found", expectedType, automationID, triggerID)
	}
	if err != nil {
		return "", false, err
	}
	if externalID == "" {
		externalID = newID("external")
	}
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	eventID := newID("evt")
	runID := newID("run")
	envelope := domain.EventEnvelope{
		ID:         eventID,
		OccurredAt: occurredAt.UTC(),
		ReceivedAt: time.Now().UTC(),
		Trigger: domain.EventTrigger{
			Automation: automationID,
			ID:         triggerID,
			Type:       triggerType,
		},
		Data:     data,
		Metadata: metadata,
	}
	envelopeJSON, err := json.Marshal(envelope)
	if err != nil {
		return "", false, err
	}
	command, err := tx.Exec(ctx, `
		INSERT INTO events (id, trigger_key, external_id, envelope, occurred_at, received_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (trigger_key, external_id) DO NOTHING`,
		eventID, automationID+":"+triggerID, externalID, envelopeJSON, envelope.OccurredAt, envelope.ReceivedAt)
	if err != nil {
		return "", false, err
	}
	if command.RowsAffected() == 0 {
		var existingRunID string
		err := tx.QueryRow(ctx, `
			SELECT r.id FROM runs r
			JOIN events e ON e.id = r.event_id
			WHERE e.trigger_key = $1 AND e.external_id = $2`, automationID+":"+triggerID, externalID).Scan(&existingRunID)
		return existingRunID, false, err
	}

	var value domain.Manifest
	if err := json.Unmarshal(manifestJSON, &value); err != nil {
		return "", false, err
	}
	policy := value.Execution.Concurrency
	if policy == "" {
		policy = "allow"
	}
	availableAt := time.Now().UTC()
	if triggerType == "webhook" {
		var triggerConfig struct {
			DeliveryDelay string `json:"deliveryDelay"`
		}
		if err := json.Unmarshal(triggerConfigJSON, &triggerConfig); err != nil {
			return "", false, err
		}
		if triggerConfig.DeliveryDelay != "" {
			delay, err := time.ParseDuration(triggerConfig.DeliveryDelay)
			if err != nil || delay <= 0 || delay > 24*time.Hour {
				return "", false, errors.New("webhook trigger has invalid delivery delay")
			}
			availableAt = availableAt.Add(delay)
		}
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO runs (id, automation_id, revision_id, event_id, status, max_attempts, concurrency_policy, available_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		runID, automationID, revisionID, eventID, domain.RunQueued, value.Execution.Retries+1, policy, availableAt)
	if err != nil {
		return "", false, err
	}
	return runID, true, nil
}

// EnqueueDueSchedules queues a run for every due schedule and plans its next
// time. A schedule that cannot be handled stays due and is named in the error;
// the count covers the others, which are queued all the same.
func (s *Store) EnqueueDueSchedules(ctx context.Context, now time.Time, limit int) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	rows, err := tx.Query(ctx, `
		SELECT t.automation_id, t.id, t.config, t.next_fire_at
		FROM triggers t
		JOIN automations a ON a.id = t.automation_id
		WHERE t.type = 'schedule' AND t.enabled = true AND a.enabled = true
			AND t.next_fire_at <= $1
		ORDER BY t.next_fire_at
		FOR UPDATE SKIP LOCKED
		LIMIT $2`, now, limit)
	if err != nil {
		return 0, err
	}
	var dueTriggers []dueSchedule
	for rows.Next() {
		var item dueSchedule
		if err := rows.Scan(&item.automationID, &item.triggerID, &item.configJSON, &item.fireAt); err != nil {
			rows.Close()
			return 0, err
		}
		dueTriggers = append(dueTriggers, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	created := 0
	var failures []error
	for _, item := range dueTriggers {
		wasCreated, err := enqueueDueSchedule(ctx, tx, item)
		if err != nil {
			failures = append(failures, fmt.Errorf("schedule %s/%s: %w", item.automationID, item.triggerID, err))
		} else if wasCreated {
			created++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, errors.Join(append(failures, err)...)
	}
	return created, errors.Join(failures...)
}

type dueSchedule struct {
	automationID string
	triggerID    string
	configJSON   []byte
	fireAt       time.Time
}

// enqueueDueSchedule works in a savepoint, so a schedule that fails leaves the
// round's transaction usable and keeps the time it was due.
func enqueueDueSchedule(ctx context.Context, round pgx.Tx, item dueSchedule) (bool, error) {
	tx, err := round.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var config map[string]any
	if err := json.Unmarshal(item.configJSON, &config); err != nil {
		return false, fmt.Errorf("decode config: %w", err)
	}
	next, err := planSchedule(ctx, tx, item.automationID, item.triggerID, config, item.fireAt)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE triggers SET next_fire_at = $3, updated_at = now() WHERE automation_id = $1 AND id = $2`, item.automationID, item.triggerID, next); err != nil {
		return false, err
	}
	created := false
	// The zero time stands for a date that never occurs, so nothing is due.
	if !item.fireAt.IsZero() {
		data, _ := json.Marshal(map[string]any{"scheduledAt": item.fireAt.UTC()})
		externalID := item.fireAt.UTC().Format(time.RFC3339Nano)
		if _, created, err = enqueueEvent(ctx, tx, item.automationID, item.triggerID, "schedule", externalID, item.fireAt, data, map[string]any{"source": "scheduler"}); err != nil {
			return false, err
		}
	}
	return created, tx.Commit(ctx)
}

func (s *Store) AcquireRun(ctx context.Context, workerID string, leaseDuration time.Duration) (*domain.RunnableRun, error) {
	var run domain.RunnableRun
	var manifestJSON, eventJSON, stateJSON, provenanceJSON []byte
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Two claims at the same moment do not see each other, so both could start
	// a run of an automation that forbids overlap. The lock is a statement of
	// its own because a claim sees only what was committed before it began.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('run-claim', 0))`); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `
		WITH candidate AS (
			SELECT r.id, r.automation_id, r.wait_reason IS NOT NULL AS waited
			FROM runs r
			WHERE (
				(r.status = 'queued' AND r.available_at <= now())
				OR (r.status = 'running' AND r.lease_expires_at < now())
			)
			AND NOT (
				r.concurrency_policy = 'forbid'
				AND EXISTS (
					SELECT 1 FROM runs active
					WHERE active.automation_id = r.automation_id
					AND active.id <> r.id
					AND active.status = 'running'
					AND active.lease_expires_at >= now()
				)
			)
			ORDER BY r.available_at, r.created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		), claimed AS (
			UPDATE runs r
			SET status = 'running', attempt = attempt + 1, lease_owner = $1,
				lease_expires_at = now() + $2::interval,
				started_at = COALESCE(started_at, now()), error = '',
				capacity_deadline = CASE WHEN candidate.waited THEN r.capacity_deadline END,
				unreachable_deadline = CASE WHEN candidate.waited THEN r.unreachable_deadline END,
				replay_state = CASE WHEN r.automation_id = $3 THEN COALESCE(snapshot.value, '{}'::jsonb) END,
				replay_state_version = CASE WHEN r.automation_id = $3 THEN COALESCE(snapshot.version, 0) END
			FROM candidate
			LEFT JOIN automation_state snapshot ON snapshot.automation_id = candidate.automation_id
			WHERE r.id = candidate.id
			RETURNING r.*, snapshot.value AS assigned_state, snapshot.version AS assigned_state_version
		)
		SELECT c.id, c.automation_id, c.revision_id, c.event_id, c.status,
			c.attempt, c.max_attempts, c.created_at, c.started_at, c.finished_at,
			c.error, c.result, c.unreachable_deadline IS NOT NULL, rev.artifact_path, rev.provenance, rev.manifest, e.envelope,
			COALESCE(c.assigned_state, '{}'::jsonb), COALESCE(c.assigned_state_version, 0)
		FROM claimed c
		JOIN revisions rev ON rev.id = c.revision_id
		JOIN events e ON e.id = c.event_id`, workerID, leaseDuration.String(), ReplayAutomationID).Scan(
		&run.ID, &run.AutomationID, &run.RevisionID, &run.EventID, &run.Status,
		&run.Attempt, &run.MaxAttempts, &run.CreatedAt, &run.StartedAt, &run.FinishedAt,
		&run.Error, &run.Result, &run.LostRunner, &run.ArtifactPath, &provenanceJSON, &manifestJSON, &eventJSON,
		&stateJSON, &run.StateVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	run.State = stateJSON
	if err := s.readClaimedRun(&run, manifestJSON, provenanceJSON, eventJSON); err != nil {
		// The claim is committed, so a run nobody can read would be claimed
		// again at every lease expiry. It fails like any other attempt.
		err = fmt.Errorf("read run %s: %w", run.ID, err)
		return nil, errors.Join(err, s.FailRun(ctx, run.Run, workerID, "", err))
	}
	return &run, nil
}

func (s *Store) readClaimedRun(run *domain.RunnableRun, manifestJSON, provenanceJSON, eventJSON []byte) error {
	// The executor runs the automation with this as its working directory.
	artifactPath, err := s.resolveStorageLocation(run.ArtifactPath)
	if err != nil {
		return err
	}
	run.ArtifactPath = artifactPath
	if err := json.Unmarshal(manifestJSON, &run.Manifest); err != nil {
		return fmt.Errorf("decode manifest: %w", err)
	}
	if err := json.Unmarshal(provenanceJSON, &run.Provenance); err != nil {
		return fmt.Errorf("decode provenance: %w", err)
	}
	if err := json.Unmarshal(eventJSON, &run.Event); err != nil {
		return fmt.Errorf("decode event: %w", err)
	}
	return nil
}

// RenewRunLease extends a running claim only while it is still owned by the
// same worker. A false result means another worker may have reclaimed it and
// the caller must stop executing the automation.
func (s *Store) RenewRunLease(ctx context.Context, runID, workerID string, leaseDuration time.Duration) (bool, error) {
	command, err := s.pool.Exec(ctx, `
		UPDATE runs
		SET lease_expires_at = now() + $3::interval
		WHERE id = $1 AND status = 'running' AND lease_owner = $2`,
		runID, workerID, leaseDuration.String())
	if err != nil {
		return false, err
	}
	return command.RowsAffected() == 1, nil
}

func (s *Store) CompleteRun(ctx context.Context, run domain.RunnableRun, workerID, logs string, result, state json.RawMessage, control domain.RunControl) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	command, err := tx.Exec(ctx, `
		UPDATE runs SET status = 'succeeded', logs = $2, result = $3, error = '',
			finished_at = now(), lease_owner = NULL, lease_expires_at = NULL,
			replay_state = NULL, replay_state_version = NULL
		WHERE id = $1 AND status = 'running' AND lease_owner = $4`,
		run.ID, StorableText(logs), nullableJSON(result), workerID)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrRunLeaseLost
	}
	if run.Manifest.Execution.State.Enabled {
		if !validStateObject(state) {
			return errors.New("automation state is not a JSON object")
		}
		if run.StateVersion == 0 {
			command, err = tx.Exec(ctx, `
				INSERT INTO automation_state (automation_id, version, value, updated_by_run_id)
				VALUES ($1, 1, $2, $3)
				ON CONFLICT (automation_id) DO NOTHING`, run.AutomationID, state, run.ID)
		} else {
			command, err = tx.Exec(ctx, `
				UPDATE automation_state
				SET version = version + 1, value = $3, updated_by_run_id = $4, updated_at = now()
				WHERE automation_id = $1 AND version = $2`, run.AutomationID, run.StateVersion, state, run.ID)
		}
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return ErrAutomationStateConflict
		}
	}
	if control.Defer != nil {
		if err := enqueueDeferredRun(ctx, tx, run, *control.Defer); err != nil {
			return err
		}
	}
	if control.Approval != nil {
		approvalID := newID("approval")
		// An approval may ask nothing but a decision, and the column holds an
		// array, which a nil slice would marshal as null instead of.
		requested := control.Approval.Fields
		if requested == nil {
			requested = []domain.ApprovalField{}
		}
		fields, err := json.Marshal(requested)
		if err != nil {
			return err
		}
		actions, err := json.Marshal(control.Approval.Actions)
		if err != nil {
			return err
		}
		// A deployment holds the automation row exclusively while it checks for
		// pending approvals and activates, so this lock keeps a new approval
		// from landing between that check and the activation.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM automations WHERE id = $1 FOR SHARE`, run.AutomationID); err != nil {
			return fmt.Errorf("lock automation for approval: %w", err)
		}
		command, err := tx.Exec(ctx, `
			INSERT INTO approvals (id, automation_id, revision_id, requested_by_run_id,
				approval_key, title, description, fields, actions, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (automation_id, approval_key) DO NOTHING`,
			approvalID, run.AutomationID, run.RevisionID, run.ID,
			control.Approval.Key, strings.TrimSpace(control.Approval.Title),
			strings.TrimSpace(control.Approval.Description), fields, actions, control.Approval.ExpiresAt)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return errors.New("approval key was already used by this automation")
		}
		if err := insertAuditEvent(ctx, tx, "approval.requested", run.AutomationID, "run:"+run.ID, map[string]any{"approvalId": approvalID, "revisionId": run.RevisionID, "key": control.Approval.Key}); err != nil {
			return err
		}
		if err := enqueueNotificationEvent(ctx, tx, "approval.requested", run.AutomationID, approvalID, map[string]any{
			"approvalId": approvalID, "title": strings.TrimSpace(control.Approval.Title),
			"description": strings.TrimSpace(control.Approval.Description),
			"expiresAt":   control.Approval.ExpiresAt,
		}); err != nil {
			return err
		}
	}
	for _, notification := range control.Notifications {
		subjectID := run.ID + ":" + notification.Key
		payload := map[string]any{
			"runId": run.ID, "key": notification.Key, "title": notification.Title,
			"body": notification.Body, "priority": notification.Priority,
		}
		if notification.URL != "" {
			payload["url"] = notification.URL
		}
		if notification.URLTitle != "" {
			payload["urlTitle"] = notification.URLTitle
		}
		if err := enqueueNotificationEvent(ctx, tx, "automation.notification", run.AutomationID, subjectID, payload); err != nil {
			return err
		}
		if err := insertAuditEvent(ctx, tx, "notification.requested", run.AutomationID, "run:"+run.ID, map[string]any{
			"runId": run.ID, "key": notification.Key,
		}); err != nil {
			return err
		}
	}
	if err := lockRunCapacityIncident(ctx, tx, run.AutomationID); err != nil {
		return err
	}
	recovered, err := tx.Exec(ctx, `DELETE FROM run_capacity_incidents WHERE automation_id = $1`, run.AutomationID)
	if err != nil {
		return err
	}
	if recovered.RowsAffected() == 1 {
		if err := insertAuditEvent(ctx, tx, "run.capacity_recovered", run.AutomationID, "run:"+run.ID, map[string]any{"runId": run.ID}); err != nil {
			return err
		}
		if err := enqueueRecovery(ctx, tx, run.Run, domain.WaitRunnerCapacity, 0); err != nil {
			return err
		}
	}
	if !control.SkipRecovery {
		if err := recoverRunFailures(ctx, tx, run.Run); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func enqueueDeferredRun(ctx context.Context, tx pgx.Tx, parent domain.RunnableRun, request domain.DeferredRunRequest) error {
	now := time.Now().UTC()
	eventID := newID("evt")
	runID := newID("run")
	externalID := parent.ID + ":" + request.Key
	envelope := domain.EventEnvelope{
		ID: eventID, OccurredAt: request.Until.UTC(), ReceivedAt: now,
		Trigger:  domain.EventTrigger{Automation: parent.AutomationID, ID: "deferred", Type: "deferred"},
		Data:     request.Data,
		Metadata: map[string]any{"source": "deferred", "parentRunId": parent.ID, "continuationKey": request.Key},
	}
	envelopeJSON, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO events (id, trigger_key, external_id, envelope, occurred_at, received_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, eventID, parent.AutomationID+":deferred", externalID, envelopeJSON, request.Until.UTC(), now); err != nil {
		return err
	}
	policy := parent.Manifest.Execution.Concurrency
	if policy == "" {
		policy = "allow"
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO runs (id, automation_id, revision_id, event_id, status, max_attempts, concurrency_policy, available_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, runID, parent.AutomationID,
		parent.RevisionID, eventID, domain.RunQueued, parent.Manifest.Execution.Retries+1, policy, request.Until.UTC())
	return err
}

func validStateObject(value json.RawMessage) bool {
	var object map[string]any
	return len(value) > 0 && json.Unmarshal(value, &object) == nil && object != nil
}

func (s *Store) FailRun(ctx context.Context, run domain.Run, workerID, logs string, runErr error) error {
	wait, waits := runnerWaitFor(runErr)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	status := domain.RunFailed
	if waits {
		status, run.Attempt, err = waitForRunner(ctx, tx, run.ID, workerID, StorableText(logs), StorableText(runErr.Error()), wait)
		if err != nil {
			return err
		}
	} else {
		var delay time.Duration
		if run.Attempt < run.MaxAttempts && !errors.Is(runErr, domain.ErrUpstreamAuthentication) {
			status = domain.RunQueued
			delay = retryDelay(run.Attempt)
		}
		command, err := tx.Exec(ctx, `
			UPDATE runs SET status = $2, logs = $3, error = $4, available_at = now() + $5::interval,
				finished_at = CASE WHEN $2 = 'failed' THEN now() END,
				lease_owner = NULL, lease_expires_at = NULL
			WHERE id = $1 AND status = 'running' AND lease_owner = $6`,
			run.ID, status, StorableText(logs), StorableText(runErr.Error()), delay.String(), workerID)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return ErrRunLeaseLost
		}
	}
	if status == domain.RunFailed {
		details := map[string]any{
			"runId": run.ID, "attempts": run.Attempt,
		}
		notify := true
		if wait.reason == domain.WaitRunnerCapacity {
			details["reason"] = wait.reason
			if err := lockRunCapacityIncident(ctx, tx, run.AutomationID); err != nil {
				return err
			}
			opened, err := tx.Exec(ctx, `INSERT INTO run_capacity_incidents (automation_id) VALUES ($1) ON CONFLICT DO NOTHING`, run.AutomationID)
			if err != nil {
				return err
			}
			notify = opened.RowsAffected() == 1
		} else {
			reason := runFailureReason(runErr)
			details["reason"] = reason
			notify, err = recordRunFailure(ctx, tx, run, reason)
			if err != nil {
				return err
			}
		}
		if notify {
			if err := enqueueNotificationEvent(ctx, tx, "run.failed", run.AutomationID, run.ID, details); err != nil {
				return err
			}
		}
		if err := insertAuditEvent(ctx, tx, "run.failed", run.AutomationID, "run:"+run.ID, details); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func lockRunCapacityIncident(ctx context.Context, tx pgx.Tx, automationID string) error {
	// Serialize opening and recovering one incident, including when it has no row yet.
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('run-capacity:' || $1, 0))`, automationID)
	return err
}

// ReleaseRun hands a run the worker could not finish back to the queue for
// immediate pickup, as when the control plane stops mid-run. The attempt was
// interrupted rather than failed, so the run is picked up again even when it
// has no retries left. The next acquire still numbers a new attempt, which
// keeps VM names unique and counts toward the retry limit as a reclaimed lease
// does.
func (s *Store) ReleaseRun(ctx context.Context, run domain.Run, workerID, logs, reason string) error {
	command, err := s.pool.Exec(ctx, `
		UPDATE runs SET status = 'queued', logs = $3, error = $4, available_at = now(),
			lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND status = 'running' AND lease_owner = $2`,
		run.ID, workerID, StorableText(logs), StorableText(reason))
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrRunLeaseLost
	}
	return nil
}

func (s *Store) ListAutomations(ctx context.Context, filter AutomationFilter) ([]AutomationSummary, error) {
	var enabled any
	if filter.Enabled != nil {
		enabled = *filter.Enabled
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.project, a.folder, a.description, a.labels, a.enabled,
			COALESCE(a.active_revision_id, ''), a.updated_at,
			COALESCE(latest_run.id, ''), COALESCE(latest_run.status, ''),
			COALESCE(latest_run.wait_reason, ''), latest_run.created_at
		FROM automations a
		LEFT JOIN LATERAL (
			SELECT id, status, wait_reason, created_at
			FROM runs
			WHERE automation_id = a.id
			ORDER BY created_at DESC, id DESC
			LIMIT 1
		) latest_run ON true
		WHERE ($1 = '' OR a.project = $1)
			AND ($2 = '' OR a.folder = $2)
			AND ($3 = '' OR a.labels ? $3)
			AND ($4 = '' OR a.id ILIKE '%' || $4 || '%' OR a.description ILIKE '%' || $4 || '%')
			AND ($5::boolean IS NULL OR a.enabled = $5)
		ORDER BY a.project, a.folder, a.id`,
		filter.Project, filter.Folder, filter.Label, filter.Query, enabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]AutomationSummary, 0)
	for rows.Next() {
		var item AutomationSummary
		var labelsJSON []byte
		var latestRunID, latestRunStatus, latestRunWaitReason string
		var latestRunCreatedAt *time.Time
		if err := rows.Scan(&item.ID, &item.Project, &item.Folder, &item.Description,
			&labelsJSON, &item.Enabled, &item.ActiveRevisionID, &item.UpdatedAt,
			&latestRunID, &latestRunStatus, &latestRunWaitReason, &latestRunCreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(labelsJSON, &item.Labels); err != nil {
			return nil, err
		}
		if latestRunCreatedAt != nil {
			item.LatestRun = &RunSummary{ID: latestRunID, Status: latestRunStatus, WaitReason: latestRunWaitReason, CreatedAt: *latestRunCreatedAt}
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) GetAutomation(ctx context.Context, automationID string) (AutomationDetail, error) {
	var value AutomationDetail
	var labelsJSON, manifestJSON []byte
	var latestRunID, latestRunStatus, latestRunWaitReason string
	var latestRunCreatedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT a.id, a.project, a.folder, a.description, a.labels, a.enabled,
			a.active_revision_id, a.updated_at, r.manifest,
			COALESCE(latest_run.id, ''), COALESCE(latest_run.status, ''),
			COALESCE(latest_run.wait_reason, ''), latest_run.created_at
		FROM automations a
		JOIN revisions r ON r.id = a.active_revision_id
		LEFT JOIN LATERAL (
			SELECT id, status, wait_reason, created_at
			FROM runs
			WHERE automation_id = a.id
			ORDER BY created_at DESC, id DESC
			LIMIT 1
		) latest_run ON true
		WHERE a.id = $1`, automationID).Scan(
		&value.ID, &value.Project, &value.Folder, &value.Description, &labelsJSON,
		&value.Enabled, &value.ActiveRevisionID, &value.UpdatedAt, &manifestJSON,
		&latestRunID, &latestRunStatus, &latestRunWaitReason, &latestRunCreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AutomationDetail{}, ErrAutomationNotFound
	}
	if err != nil {
		return AutomationDetail{}, err
	}
	if err := json.Unmarshal(labelsJSON, &value.Labels); err != nil {
		return AutomationDetail{}, err
	}
	if err := json.Unmarshal(manifestJSON, &value.Manifest); err != nil {
		return AutomationDetail{}, err
	}
	if latestRunCreatedAt != nil {
		value.LatestRun = &RunSummary{ID: latestRunID, Status: latestRunStatus, WaitReason: latestRunWaitReason, CreatedAt: *latestRunCreatedAt}
	}

	triggerRows, err := s.pool.Query(ctx, `
		SELECT id, type, enabled, config, next_fire_at
		FROM triggers WHERE automation_id = $1 ORDER BY id`, automationID)
	if err != nil {
		return AutomationDetail{}, err
	}
	value.Triggers = make([]TriggerSummary, 0)
	for triggerRows.Next() {
		var trigger TriggerSummary
		if err := triggerRows.Scan(&trigger.ID, &trigger.Type, &trigger.Enabled, &trigger.Config, &trigger.NextFireAt); err != nil {
			triggerRows.Close()
			return AutomationDetail{}, err
		}
		value.Triggers = append(value.Triggers, trigger)
	}
	if err := triggerRows.Err(); err != nil {
		triggerRows.Close()
		return AutomationDetail{}, err
	}
	triggerRows.Close()

	revisionRows, err := s.pool.Query(ctx, `
		SELECT id, content_hash, id = $2, provenance, created_at
		FROM revisions WHERE automation_id = $1 ORDER BY created_at DESC, id DESC`,
		automationID, value.ActiveRevisionID)
	if err != nil {
		return AutomationDetail{}, err
	}
	defer revisionRows.Close()
	value.Revisions = make([]RevisionSummary, 0)
	for revisionRows.Next() {
		var revision RevisionSummary
		var provenanceJSON []byte
		if err := revisionRows.Scan(&revision.ID, &revision.ContentHash, &revision.Active, &provenanceJSON, &revision.CreatedAt); err != nil {
			return AutomationDetail{}, err
		}
		var artifactProvenance domain.ArtifactProvenance
		if err := json.Unmarshal(provenanceJSON, &artifactProvenance); err != nil {
			return AutomationDetail{}, err
		}
		if artifactProvenance.ArtifactDigest != "" {
			revision.Provenance = &artifactProvenance
		}
		value.Revisions = append(value.Revisions, revision)
	}
	if err := revisionRows.Err(); err != nil {
		return AutomationDetail{}, err
	}
	value.Workflows, err = s.recentWorkflows(ctx, automationID)
	return value, err
}

func (s *Store) GetRevisionArtifact(ctx context.Context, automationID, revisionID string) (RevisionArtifact, error) {
	var value RevisionArtifact
	var manifestJSON, provenanceJSON []byte
	err := s.pool.QueryRow(ctx, `
		SELECT automation_id, id, content_hash, artifact_path, manifest, provenance
		FROM revisions WHERE automation_id = $1 AND id = $2`, automationID, revisionID).
		Scan(&value.AutomationID, &value.RevisionID, &value.ContentHash, &value.Path, &manifestJSON, &provenanceJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionArtifact{}, ErrRevisionNotFound
	}
	if err != nil {
		return RevisionArtifact{}, err
	}
	if value.Path == "" {
		return RevisionArtifact{}, ErrRevisionArtifactUnavailable
	}
	if value.Path, err = s.resolveStorageLocation(value.Path); err != nil {
		return RevisionArtifact{}, err
	}
	if err := json.Unmarshal(manifestJSON, &value.Manifest); err != nil {
		return RevisionArtifact{}, err
	}
	if err := json.Unmarshal(provenanceJSON, &value.Provenance); err != nil {
		return RevisionArtifact{}, err
	}
	return value, nil
}

func (s *Store) ListRevisionArtifacts(ctx context.Context) ([]RevisionArtifact, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT automation_id, id, content_hash, artifact_path, manifest, provenance
		FROM revisions WHERE artifact_path <> '' ORDER BY automation_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []RevisionArtifact
	for rows.Next() {
		var value RevisionArtifact
		var manifestJSON, provenanceJSON []byte
		if err := rows.Scan(&value.AutomationID, &value.RevisionID, &value.ContentHash, &value.Path, &manifestJSON, &provenanceJSON); err != nil {
			return nil, err
		}
		if value.Path, err = s.resolveStorageLocation(value.Path); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(manifestJSON, &value.Manifest); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(provenanceJSON, &value.Provenance); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Store) AdoptRevisionProvenance(ctx context.Context, artifact RevisionArtifact, value domain.ArtifactProvenance) (bool, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	command, err := tx.Exec(ctx, `
		UPDATE revisions SET provenance = $3
		WHERE automation_id = $1 AND id = $2 AND provenance = '{}'::jsonb`,
		artifact.AutomationID, artifact.RevisionID, encoded)
	if err != nil {
		return false, err
	}
	if command.RowsAffected() == 0 {
		return false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `UPDATE deployments SET provenance = $2 WHERE revision_id = $1`, artifact.RevisionID, encoded); err != nil {
		return false, err
	}
	if err := insertAuditEvent(ctx, tx, "artifact.adopted", artifact.AutomationID, "system:upgrade", map[string]any{
		"revisionId": artifact.RevisionID, "provenance": provenanceAuditDetails(value),
	}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// SetAutomationEnabled pauses or resumes automatic trigger ingestion. Manual
// runs remain available while paused. Resuming schedules starts from the next
// future occurrence instead of replaying every occurrence missed while paused.
func (s *Store) SetAutomationEnabled(ctx context.Context, automationID string, enabled bool, actor string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var current bool
	err = tx.QueryRow(ctx, `SELECT enabled FROM automations WHERE id = $1 FOR UPDATE`, automationID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrAutomationNotFound
	}
	if err != nil {
		return false, err
	}
	if current == enabled {
		return false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `UPDATE automations SET enabled = $2, updated_at = now() WHERE id = $1`, automationID, enabled); err != nil {
		return false, err
	}
	if enabled {
		rows, err := tx.Query(ctx, `
			SELECT id, config FROM triggers
			WHERE automation_id = $1 AND type = 'schedule' AND enabled = true
			FOR UPDATE`, automationID)
		if err != nil {
			return false, err
		}
		type scheduleTrigger struct {
			id     string
			config map[string]any
		}
		var schedules []scheduleTrigger
		for rows.Next() {
			var item scheduleTrigger
			var configJSON []byte
			if err := rows.Scan(&item.id, &configJSON); err != nil {
				rows.Close()
				return false, err
			}
			if err := json.Unmarshal(configJSON, &item.config); err != nil {
				rows.Close()
				return false, err
			}
			schedules = append(schedules, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, err
		}
		rows.Close()
		now := time.Now()
		for _, schedule := range schedules {
			next, err := planSchedule(ctx, tx, automationID, schedule.id, schedule.config, now)
			if err != nil {
				return false, err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE triggers SET next_fire_at = $3, updated_at = now()
				WHERE automation_id = $1 AND id = $2`, automationID, schedule.id, next); err != nil {
				return false, err
			}
		}
	}
	action := "automation.paused"
	if enabled {
		action = "automation.resumed"
	}
	if err := insertAuditEvent(ctx, tx, action, automationID, actor, map[string]any{"enabled": enabled}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) EnqueueManualRun(ctx context.Context, automationID, externalID, expectedRevisionID string, data json.RawMessage, actor string) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if externalID != "" {
		var existingRunID string
		err := tx.QueryRow(ctx, `
			SELECT r.id FROM runs r JOIN events e ON e.id = r.event_id
			WHERE e.trigger_key = $1 AND e.external_id = $2`, automationID+":manual", externalID).Scan(&existingRunID)
		if err == nil {
			if err := tx.Commit(ctx); err != nil {
				return "", false, err
			}
			return existingRunID, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, err
		}
	}
	var revisionID string
	err = tx.QueryRow(ctx, `
		SELECT active_revision_id
		FROM automations
		WHERE id = $1
		FOR UPDATE`, automationID).Scan(&revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrAutomationNotFound
	}
	if err != nil {
		return "", false, err
	}
	var manifestJSON []byte
	err = tx.QueryRow(ctx, `SELECT manifest FROM revisions WHERE id = $1`, revisionID).Scan(&manifestJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrRevisionNotFound
	}
	if err != nil {
		return "", false, err
	}
	if externalID != "" {
		var existingRunID string
		err := tx.QueryRow(ctx, `
			SELECT r.id FROM runs r JOIN events e ON e.id = r.event_id
			WHERE e.trigger_key = $1 AND e.external_id = $2`, automationID+":manual", externalID).Scan(&existingRunID)
		if err == nil {
			if err := tx.Commit(ctx); err != nil {
				return "", false, err
			}
			return existingRunID, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, err
		}
	}
	if expectedRevisionID != "" && revisionID != expectedRevisionID {
		return "", false, ErrAutomationRevisionChanged
	}
	if externalID == "" {
		externalID = newID("external")
	}
	eventID := newID("evt")
	runID := newID("run")
	now := time.Now().UTC()
	envelope := domain.EventEnvelope{
		ID:         eventID,
		OccurredAt: now,
		ReceivedAt: now,
		Trigger: domain.EventTrigger{
			Automation: automationID,
			ID:         "manual",
			Type:       "manual",
		},
		Data:     data,
		Metadata: map[string]any{"source": "manual", "actor": actor},
	}
	envelopeJSON, err := json.Marshal(envelope)
	if err != nil {
		return "", false, err
	}
	triggerKey := automationID + ":manual"
	command, err := tx.Exec(ctx, `
		INSERT INTO events (id, trigger_key, external_id, envelope, occurred_at, received_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (trigger_key, external_id) DO NOTHING`,
		eventID, triggerKey, externalID, envelopeJSON, now, now)
	if err != nil {
		return "", false, err
	}
	if command.RowsAffected() == 0 {
		var existingRunID string
		err := tx.QueryRow(ctx, `
			SELECT r.id FROM runs r JOIN events e ON e.id = r.event_id
			WHERE e.trigger_key = $1 AND e.external_id = $2`, triggerKey, externalID).Scan(&existingRunID)
		if err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return existingRunID, false, nil
	}
	var value domain.Manifest
	if err := json.Unmarshal(manifestJSON, &value); err != nil {
		return "", false, err
	}
	policy := value.Execution.Concurrency
	if policy == "" {
		policy = "allow"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO runs (id, automation_id, revision_id, event_id, status, max_attempts, concurrency_policy)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		runID, automationID, revisionID, eventID, domain.RunQueued, value.Execution.Retries+1, policy); err != nil {
		return "", false, err
	}
	if err := insertAuditEvent(ctx, tx, "run.queued_manually", automationID, actor, map[string]any{
		"runId": runID, "externalId": externalID,
	}); err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return runID, true, nil
}

func (s *Store) CreateDeployment(ctx context.Context, deploymentID, idempotencyKey, packageDigest, contentDigest, sourcePath, actor string) (domain.Deployment, bool, error) {
	recordedSourcePath, err := s.relativeStorageLocation(sourcePath)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	command, err := s.pool.Exec(ctx, `
		INSERT INTO deployments (id, idempotency_key, package_digest, content_digest, source_path, status, actor)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		deploymentID, idempotencyKey, packageDigest, contentDigest, recordedSourcePath,
		domain.DeploymentQueued, actor)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	if command.RowsAffected() != 1 {
		recorded, err := s.deploymentContentDigest(ctx, idempotencyKey)
		if err != nil {
			return domain.Deployment{}, false, err
		}
		if recorded != contentDigest {
			return domain.Deployment{}, false, ErrDeploymentIdempotencyConflict
		}
	}
	value, err := s.getDeploymentByIdempotencyKey(ctx, idempotencyKey)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	if command.RowsAffected() == 1 {
		return value, true, nil
	}
	if value.Status == domain.DeploymentFailed || value.Status == domain.DeploymentCancelled {
		retry, found, err := s.liveRetryOf(ctx, value.ID)
		if err != nil {
			return domain.Deployment{}, false, err
		}
		if found {
			return retry, false, nil
		}
	}
	return value, false, nil
}

// liveRetryOf finds what became of a failed or cancelled deployment after it
// was retried. A retry deploys the same package as the deployment it repeats,
// so a replay of the original key is answered by the retry: the newest one that
// succeeded, else the newest one still under way. Retries of retries count,
// since each repeats the same package. Failed and cancelled retries are passed
// over; when nothing else is left the caller reports the original as it is.
func (s *Store) liveRetryOf(ctx context.Context, deploymentID string) (domain.Deployment, bool, error) {
	var value domain.Deployment
	err := scanDeployment(s.pool.QueryRow(ctx, `
		WITH RECURSIVE chain AS (
			SELECT id FROM deployments WHERE retry_of = $1
			UNION
			SELECT d.id FROM deployments d JOIN chain c ON d.retry_of = c.id
		)
		SELECT d.id, d.status, d.automation_id, d.package_digest, d.content_digest, d.content_hash,
			COALESCE(d.revision_id, ''), COALESCE(d.retry_of, ''), d.actor, d.error, d.provenance,
			d.created_at, d.updated_at, d.started_at, d.finished_at, d.cancel_requested_at, d.strand_approvals
		FROM deployments d JOIN chain c ON d.id = c.id
		WHERE d.status NOT IN ($2, $3)
		ORDER BY (d.status = $4) DESC, d.created_at DESC, d.id DESC
		LIMIT 1`,
		deploymentID, domain.DeploymentFailed, domain.DeploymentCancelled, domain.DeploymentSucceeded), &value)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Deployment{}, false, nil
	}
	if err != nil {
		return domain.Deployment{}, false, err
	}
	return value, true, nil
}

// deploymentContentDigest reports the package content already recorded under an
// idempotency key. Rows written before deployments carried a content digest are
// digested from the source tree they kept and the answer is stored, so a key
// stays usable across the upgrade. A row whose source is gone is unverifiable
// rather than equal: the package it named cannot be compared to anything.
func (s *Store) deploymentContentDigest(ctx context.Context, idempotencyKey string) (string, error) {
	var recorded, sourcePath string
	if err := s.pool.QueryRow(ctx, `
		SELECT content_digest, source_path FROM deployments WHERE idempotency_key = $1`,
		idempotencyKey).Scan(&recorded, &sourcePath); err != nil {
		return "", err
	}
	if recorded != "" {
		return recorded, nil
	}
	if sourcePath == "" {
		return "", ErrDeploymentContentUnverifiable
	}
	resolvedSourcePath, err := s.resolveStorageLocation(sourcePath)
	if err != nil {
		return "", err
	}
	digest, err := provenancepkg.DigestDirectory(resolvedSourcePath)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrDeploymentContentUnverifiable, err)
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE deployments SET content_digest = $2
		WHERE idempotency_key = $1 AND content_digest = ''`, idempotencyKey, digest); err != nil {
		return "", err
	}
	return digest, nil
}

func (s *Store) ListDeploymentsFiltered(ctx context.Context, automationID, status string, limit int) ([]domain.Deployment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, status, automation_id, package_digest, content_digest, content_hash,
			COALESCE(revision_id, ''), COALESCE(retry_of, ''), actor, error, provenance,
			created_at, updated_at, started_at, finished_at, cancel_requested_at, strand_approvals
		FROM deployments
		WHERE ($1 = '' OR automation_id = $1) AND ($2 = '' OR status = $2)
		ORDER BY created_at DESC, id DESC LIMIT $3`, automationID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]domain.Deployment, 0)
	for rows.Next() {
		var value domain.Deployment
		if err := scanDeployment(rows, &value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Store) ListDeploymentsPage(ctx context.Context, automationID, status string, cursor ListCursor, limit int) ([]domain.Deployment, error) {
	if limit <= 0 || limit > 501 {
		limit = 101
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, status, automation_id, package_digest, content_digest, content_hash,
			COALESCE(revision_id, ''), COALESCE(retry_of, ''), actor, error, provenance,
			created_at, updated_at, started_at, finished_at, cancel_requested_at, strand_approvals
		FROM deployments
		WHERE ($1 = '' OR automation_id = $1) AND ($2 = '' OR status = $2)
			AND ($3 = '' OR (created_at, id) < ($4, $3))
		ORDER BY created_at DESC, id DESC LIMIT $5`, automationID, status, cursor.ID, cursor.CreatedAt, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]domain.Deployment, 0)
	for rows.Next() {
		var value domain.Deployment
		if err := scanDeployment(rows, &value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Store) GetDeployment(ctx context.Context, deploymentID string) (domain.Deployment, error) {
	var value domain.Deployment
	err := scanDeployment(s.pool.QueryRow(ctx, `
		SELECT id, status, automation_id, package_digest, content_digest, content_hash,
			COALESCE(revision_id, ''), COALESCE(retry_of, ''), actor, error, provenance,
			created_at, updated_at, started_at, finished_at, cancel_requested_at, strand_approvals
		FROM deployments WHERE id = $1`, deploymentID), &value)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Deployment{}, ErrDeploymentNotFound
	}
	if err != nil {
		return domain.Deployment{}, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, kind, status, logs, error, started_at, finished_at
		FROM deployment_steps WHERE deployment_id = $1 ORDER BY position`, deploymentID)
	if err != nil {
		return domain.Deployment{}, err
	}
	defer rows.Close()
	value.Steps = make([]domain.DeploymentStep, 0)
	for rows.Next() {
		var step domain.DeploymentStep
		if err := rows.Scan(&step.ID, &step.Kind, &step.Status, &step.Logs, &step.Error, &step.StartedAt, &step.FinishedAt); err != nil {
			return domain.Deployment{}, err
		}
		value.Steps = append(value.Steps, step)
	}
	return value, rows.Err()
}

func (s *Store) getDeploymentByIdempotencyKey(ctx context.Context, idempotencyKey string) (domain.Deployment, error) {
	var value domain.Deployment
	err := scanDeployment(s.pool.QueryRow(ctx, `
		SELECT id, status, automation_id, package_digest, content_digest, content_hash,
			COALESCE(revision_id, ''), COALESCE(retry_of, ''), actor, error, provenance,
			created_at, updated_at, started_at, finished_at, cancel_requested_at, strand_approvals
		FROM deployments WHERE idempotency_key = $1`, idempotencyKey), &value)
	return value, err
}

// AcquireDeployment claims the oldest deployment that is queued, or whose worker
// let the lease expire. That includes one being cancelled: every step of it
// returns ErrDeploymentCancelled, and the caller finishes the cancellation.
func (s *Store) AcquireDeployment(ctx context.Context, workerID string, leaseDuration time.Duration) (*domain.RunnableDeployment, error) {
	var value domain.RunnableDeployment
	var provenanceJSON []byte
	err := s.pool.QueryRow(ctx, `
		WITH candidate AS (
			SELECT id FROM deployments
			WHERE status = $3 OR (
				status IN ($4, $5, $6, $7) AND lease_expires_at < now()
			)
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		), claimed AS (
			UPDATE deployments d
			SET status = $4, started_at = COALESCE(started_at, now()), updated_at = now(),
				lease_owner = $1, lease_expires_at = now() + $2::interval, error = ''
			FROM candidate WHERE d.id = candidate.id
			RETURNING d.*
		)
		SELECT id, status, automation_id, package_digest, content_digest, content_hash,
			COALESCE(revision_id, ''), COALESCE(retry_of, ''), actor, error, provenance,
			created_at, updated_at, started_at, finished_at, cancel_requested_at, strand_approvals,
			source_path
		FROM claimed`, workerID, leaseDuration.String(), domain.DeploymentQueued,
		domain.DeploymentValidating, domain.DeploymentBuilding, domain.DeploymentChecking, domain.DeploymentActivating).Scan(
		&value.ID, &value.Status, &value.AutomationID, &value.PackageDigest, &value.ContentDigest, &value.ContentHash,
		&value.RevisionID, &value.RetryOf, &value.Actor, &value.Error, &provenanceJSON, &value.CreatedAt, &value.UpdatedAt,
		&value.StartedAt, &value.FinishedAt, &value.CancelRequestedAt, &value.StrandApprovals, &value.SourcePath)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The deployment worker builds the artifact from this directory.
	value.SourcePath, err = s.resolveStorageLocation(value.SourcePath)
	if err == nil {
		err = setDeploymentProvenance(&value.Deployment, provenanceJSON)
	}
	if err != nil {
		// The claim is committed, so a deployment nobody can read would be
		// claimed again at every lease expiry.
		err = fmt.Errorf("read deployment %s: %w", value.ID, err)
		if value.CancelRequestedAt != nil {
			return nil, errors.Join(err, s.CompleteDeploymentCancellation(ctx, value.ID, workerID))
		}
		return nil, errors.Join(err, s.FailDeployment(ctx, value.ID, workerID, err))
	}
	return &value, nil
}

func (s *Store) RenewDeploymentLease(ctx context.Context, deploymentID, workerID string, leaseDuration time.Duration) (bool, error) {
	command, err := s.pool.Exec(ctx, `
		UPDATE deployments SET lease_expires_at = now() + $3::interval, updated_at = now()
		WHERE id = $1 AND lease_owner = $2 AND cancel_requested_at IS NULL AND status IN ($4, $5, $6, $7)`,
		deploymentID, workerID, leaseDuration.String(), domain.DeploymentValidating,
		domain.DeploymentBuilding, domain.DeploymentChecking, domain.DeploymentActivating)
	if err != nil {
		return false, err
	}
	return command.RowsAffected() == 1, nil
}

func (s *Store) SetDeploymentStage(ctx context.Context, deploymentID, workerID, status, automationID, contentHash string) error {
	if status != domain.DeploymentBuilding && status != domain.DeploymentChecking && status != domain.DeploymentActivating {
		return fmt.Errorf("unsupported deployment stage %q", status)
	}
	command, err := s.pool.Exec(ctx, `
		UPDATE deployments
		SET status = $3, automation_id = $4, content_hash = $5, updated_at = now()
		WHERE id = $1 AND lease_owner = $2 AND cancel_requested_at IS NULL AND status IN ($6, $7, $8)`,
		deploymentID, workerID, status, automationID, contentHash,
		domain.DeploymentValidating, domain.DeploymentBuilding, domain.DeploymentChecking)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrDeploymentLeaseLost
	}
	return nil
}

// RecordDeploymentStep persists an ordered promotion stage. Starting a step
// advances the deployment status in the same transaction; finishing it retains
// bounded diagnostics for agents and operators.
func (s *Store) RecordDeploymentStep(ctx context.Context, deploymentID, workerID string, update domain.DeploymentStepUpdate) error {
	logs := truncateDiagnostic(update.Logs, "logs")
	message := truncateDiagnostic(update.Error, "error")
	if update.Status == domain.DeploymentStepRunning {
		stage, err := deploymentStatusForStep(update.Kind)
		if err != nil {
			return err
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		command, err := tx.Exec(ctx, `
			UPDATE deployments SET status = $3, updated_at = now()
			WHERE id = $1 AND lease_owner = $2 AND cancel_requested_at IS NULL
				AND status IN ($4, $5, $6, $7)`,
			deploymentID, workerID, stage, domain.DeploymentValidating, domain.DeploymentBuilding,
			domain.DeploymentChecking, domain.DeploymentActivating)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return deploymentLeaseOrCancellation(ctx, tx, deploymentID)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO deployment_steps (deployment_id, position, id, kind, status, logs, error, started_at, finished_at)
			VALUES ($1, COALESCE((SELECT max(position) + 1 FROM deployment_steps WHERE deployment_id = $1), 0),
				$2, $3, $4, '', '', now(), NULL)
			ON CONFLICT (deployment_id, id) DO UPDATE SET
				kind = EXCLUDED.kind, status = EXCLUDED.status, logs = '', error = '', started_at = now(), finished_at = NULL`,
			deploymentID, update.ID, update.Kind, domain.DeploymentStepRunning)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if update.Status != domain.DeploymentStepSucceeded && update.Status != domain.DeploymentStepFailed {
		return fmt.Errorf("unsupported deployment step status %q", update.Status)
	}
	command, err := s.pool.Exec(ctx, `
		UPDATE deployment_steps SET status = $4, logs = $5, error = $6, finished_at = now()
		WHERE deployment_id = $1 AND id = $2 AND status = $3
			AND EXISTS (
				SELECT 1 FROM deployments
				WHERE id = $1 AND lease_owner = $7
					AND status IN ($8, $9, $10, $11)
			)`, deploymentID, update.ID, domain.DeploymentStepRunning, update.Status, logs, message,
		workerID, domain.DeploymentValidating, domain.DeploymentBuilding,
		domain.DeploymentChecking, domain.DeploymentActivating)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrDeploymentLeaseLost
	}
	return nil
}

func deploymentStatusForStep(kind string) (string, error) {
	switch kind {
	case "validate":
		return domain.DeploymentValidating, nil
	case "build":
		return domain.DeploymentBuilding, nil
	case "check":
		return domain.DeploymentChecking, nil
	case "activate":
		return domain.DeploymentActivating, nil
	default:
		return "", fmt.Errorf("unsupported deployment step kind %q", kind)
	}
}

func deploymentLeaseOrCancellation(ctx context.Context, tx pgx.Tx, deploymentID string) error {
	var requested bool
	err := tx.QueryRow(ctx, `SELECT cancel_requested_at IS NOT NULL FROM deployments WHERE id = $1`, deploymentID).Scan(&requested)
	if err == nil && requested {
		return ErrDeploymentCancelled
	}
	return ErrDeploymentLeaseLost
}

func truncateDiagnostic(value, label string) string {
	const limit = 1 << 20
	if len(value) <= limit {
		return StorableText(value)
	}
	return StorableText(value[:limit]) + "\n[" + label + " truncated]"
}

// IsTemporary reports whether an error says something about the database at
// that moment rather than about the statement, so the same one may succeed
// later: the connection failed, or the server was busy, full or stopping.
func IsTemporary(err error) bool {
	if refused, ok := errors.AsType[*pgconn.PgError](err); ok {
		for _, class := range []string{"08", "40", "53", "55", "57", "58"} {
			if strings.HasPrefix(refused.Code, class) {
				return true
			}
		}
		return false
	}
	_, connecting := errors.AsType[*pgconn.ConnectError](err)
	_, network := errors.AsType[net.Error](err)
	return connecting || network || pgconn.SafeToRetry(err) || errors.Is(err, io.ErrUnexpectedEOF)
}

// StorableText replaces what a PostgreSQL text column refuses: bytes that are
// not UTF-8, which includes a letter cut in half by a length limit, and NUL.
// Automations print whatever they like, and what they print must not decide
// whether the outcome of a run or deployment can be recorded. Recorded logs
// and errors have passed through it, so text compared with them must too.
func StorableText(value string) string {
	const replacement = "\uFFFD"
	return strings.ReplaceAll(strings.ToValidUTF8(value, replacement), "\x00", replacement)
}

// IsUnstorableData reports whether the database refused the data itself, such
// as JSON text with the escape \u0000. Storing the same data again would fail
// in the same way.
func IsUnstorableData(err error) bool {
	refused, ok := errors.AsType[*pgconn.PgError](err)
	return ok && strings.HasPrefix(refused.Code, "22") // SQLSTATE class 22, data exception
}

func (s *Store) DeploymentCancellationRequested(ctx context.Context, deploymentID, workerID string) (bool, error) {
	var owner string
	var requested bool
	var status string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(lease_owner, ''), cancel_requested_at IS NOT NULL, status
		FROM deployments WHERE id = $1`, deploymentID).Scan(&owner, &requested, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrDeploymentLeaseLost
	}
	if err != nil {
		return false, err
	}
	if status == domain.DeploymentSucceeded || status == domain.DeploymentFailed || status == domain.DeploymentCancelled {
		return false, nil
	}
	if owner != workerID {
		return false, ErrDeploymentLeaseLost
	}
	return requested, nil
}

func (s *Store) RequestDeploymentCancellation(ctx context.Context, deploymentID, actor string) (domain.Deployment, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Deployment{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var automationID string
	err = tx.QueryRow(ctx, `
		UPDATE deployments
		SET cancel_requested_at = COALESCE(cancel_requested_at, now()),
			status = CASE WHEN status = $2 THEN $3 ELSE status END,
			finished_at = CASE WHEN status = $2 THEN now() ELSE finished_at END,
			updated_at = now()
		WHERE id = $1 AND status IN ($2, $4, $5, $6, $7)
		RETURNING automation_id`,
		deploymentID, domain.DeploymentQueued, domain.DeploymentCancelled,
		domain.DeploymentValidating, domain.DeploymentBuilding, domain.DeploymentChecking, domain.DeploymentActivating).Scan(&automationID)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.GetDeployment(ctx, deploymentID); errors.Is(err, ErrDeploymentNotFound) {
			return domain.Deployment{}, err
		}
		return domain.Deployment{}, ErrDeploymentNotCancellable
	}
	if err != nil {
		return domain.Deployment{}, err
	}
	if err := insertAuditEvent(ctx, tx, "deployment.cancel_requested", automationID, actor, map[string]any{"deploymentId": deploymentID}); err != nil {
		return domain.Deployment{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Deployment{}, err
	}
	return s.GetDeployment(ctx, deploymentID)
}

func (s *Store) CompleteDeploymentCancellation(ctx context.Context, deploymentID, workerID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `
		UPDATE deployment_steps SET status = $3, error = 'deployment cancelled', finished_at = now()
		WHERE deployment_id = $1 AND status = $2`,
		deploymentID, domain.DeploymentStepRunning, domain.DeploymentStepFailed); err != nil {
		return err
	}
	command, err := tx.Exec(ctx, `
		UPDATE deployments
		SET status = $3, error = 'deployment cancelled', updated_at = now(), finished_at = now(),
			lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND lease_owner = $2 AND cancel_requested_at IS NOT NULL
			AND status IN ($4, $5, $6, $7)`,
		deploymentID, workerID, domain.DeploymentCancelled, domain.DeploymentValidating,
		domain.DeploymentBuilding, domain.DeploymentChecking, domain.DeploymentActivating)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrDeploymentLeaseLost
	}
	return tx.Commit(ctx)
}

// RetryDeployment queues another attempt at a failed or cancelled deployment.
// strandApprovals records the operator's decision to activate even though
// pending approvals on the active revision would become unanswerable.
func (s *Store) RetryDeployment(ctx context.Context, originalID, deploymentID, idempotencyKey, actor string, strandApprovals bool) (domain.Deployment, bool, error) {
	if existing, err := s.getDeploymentByIdempotencyKey(ctx, idempotencyKey); err == nil {
		if existing.RetryOf != originalID || existing.StrandApprovals != strandApprovals {
			return domain.Deployment{}, false, ErrDeploymentIdempotencyConflict
		}
		return existing, false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Deployment{}, false, err
	}
	var originalStatus, sourcePath string
	if err := s.pool.QueryRow(ctx, `SELECT status, source_path FROM deployments WHERE id = $1`, originalID).Scan(&originalStatus, &sourcePath); errors.Is(err, pgx.ErrNoRows) {
		return domain.Deployment{}, false, ErrDeploymentNotFound
	} else if err != nil {
		return domain.Deployment{}, false, err
	}
	if originalStatus != domain.DeploymentFailed && originalStatus != domain.DeploymentCancelled {
		return domain.Deployment{}, false, ErrDeploymentNotRetryable
	}
	resolvedSourcePath, err := s.resolveStorageLocation(sourcePath)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	if info, err := os.Stat(resolvedSourcePath); err != nil || !info.IsDir() {
		return domain.Deployment{}, false, ErrDeploymentSourceUnavailable
	}
	command, err := s.pool.Exec(ctx, `
		INSERT INTO deployments (id, idempotency_key, package_digest, content_digest, source_path, status, actor, retry_of, strand_approvals)
		SELECT $2, $3, package_digest, content_digest, source_path, $4, $5, id, $8
		FROM deployments
		WHERE id = $1 AND status IN ($6, $7) AND source_path <> ''
		ON CONFLICT (idempotency_key) DO NOTHING`,
		originalID, deploymentID, idempotencyKey, domain.DeploymentQueued, actor,
		domain.DeploymentFailed, domain.DeploymentCancelled, strandApprovals)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	value, err := s.getDeploymentByIdempotencyKey(ctx, idempotencyKey)
	if err != nil {
		return domain.Deployment{}, false, err
	}
	if value.RetryOf != originalID || value.StrandApprovals != strandApprovals {
		return domain.Deployment{}, false, ErrDeploymentIdempotencyConflict
	}
	return value, command.RowsAffected() == 1, nil
}

func (s *Store) FailDeployment(ctx context.Context, deploymentID, workerID string, deploymentErr error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	message := truncateDiagnostic(deploymentErr.Error(), "error")
	var automationID, actor, packageDigest, contentHash string
	err = tx.QueryRow(ctx, `
		UPDATE deployments
		SET status = $3, error = $4, updated_at = now(), finished_at = now(),
			lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND lease_owner = $2 AND cancel_requested_at IS NULL AND status IN ($5, $6, $7, $8)
		RETURNING automation_id, actor, package_digest, content_hash`,
		deploymentID, workerID, domain.DeploymentFailed, message,
		domain.DeploymentValidating, domain.DeploymentBuilding, domain.DeploymentChecking, domain.DeploymentActivating).
		Scan(&automationID, &actor, &packageDigest, &contentHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDeploymentLeaseLost
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE deployment_steps SET status = $3, error = $4, finished_at = now()
		WHERE deployment_id = $1 AND status = $2`,
		deploymentID, domain.DeploymentStepRunning, domain.DeploymentStepFailed, message); err != nil {
		return err
	}
	if automationID != "" {
		if err := insertAuditEvent(ctx, tx, "deployment.failed", automationID, actor, map[string]any{
			"deploymentId":  deploymentID,
			"packageDigest": packageDigest,
			"contentHash":   contentHash,
			"error":         message,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type rowScanner interface {
	Scan(...any) error
}

func scanDeployment(row rowScanner, value *domain.Deployment) error {
	var provenanceJSON []byte
	if err := row.Scan(&value.ID, &value.Status, &value.AutomationID, &value.PackageDigest,
		&value.ContentDigest, &value.ContentHash, &value.RevisionID, &value.RetryOf, &value.Actor, &value.Error,
		&provenanceJSON, &value.CreatedAt, &value.UpdatedAt, &value.StartedAt, &value.FinishedAt,
		&value.CancelRequestedAt, &value.StrandApprovals); err != nil {
		return err
	}
	return setDeploymentProvenance(value, provenanceJSON)
}

func setDeploymentProvenance(value *domain.Deployment, encoded []byte) error {
	var artifactProvenance domain.ArtifactProvenance
	if err := json.Unmarshal(encoded, &artifactProvenance); err != nil {
		return err
	}
	if artifactProvenance.ArtifactDigest != "" {
		value.Provenance = &artifactProvenance
	}
	return nil
}

func (s *Store) ListRuns(ctx context.Context, limit int) ([]domain.Run, error) {
	return s.ListRunsFiltered(ctx, "", "", limit)
}

func (s *Store) ListRunsFiltered(ctx context.Context, automationID, status string, limit int) ([]domain.Run, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, automation_id, revision_id, event_id, status, COALESCE(wait_reason, ''), attempt, max_attempts,
			created_at, started_at, finished_at, logs, error, result
		FROM runs
		WHERE ($1 = '' OR automation_id = $1) AND ($2 = '' OR status = $2)
		ORDER BY created_at DESC LIMIT $3`, automationID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]domain.Run, 0)
	for rows.Next() {
		var item domain.Run
		if err := rows.Scan(&item.ID, &item.AutomationID, &item.RevisionID, &item.EventID,
			&item.Status, &item.WaitReason, &item.Attempt, &item.MaxAttempts, &item.CreatedAt, &item.StartedAt,
			&item.FinishedAt, &item.Logs, &item.Error, &item.Result); err != nil {
			return nil, err
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) ListRunSummariesPage(ctx context.Context, automationID, status string, cursor ListCursor, limit int) ([]domain.RunSummary, error) {
	if limit <= 0 || limit > 501 {
		limit = 101
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, automation_id, revision_id, status, COALESCE(wait_reason, ''), attempt, max_attempts,
			created_at, started_at, finished_at
		FROM runs
		WHERE ($1 = '' OR automation_id = $1) AND ($2 = '' OR status = $2)
			AND ($3 = '' OR (created_at, id) < ($4, $3))
		ORDER BY created_at DESC, id DESC LIMIT $5`, automationID, status, cursor.ID, cursor.CreatedAt, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]domain.RunSummary, 0)
	for rows.Next() {
		var item domain.RunSummary
		if err := rows.Scan(&item.ID, &item.AutomationID, &item.RevisionID, &item.Status, &item.WaitReason,
			&item.Attempt, &item.MaxAttempts, &item.CreatedAt, &item.StartedAt, &item.FinishedAt); err != nil {
			return nil, err
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) GetRun(ctx context.Context, runID string) (domain.Run, error) {
	var item domain.Run
	var eventJSON []byte
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, r.automation_id, r.revision_id, r.event_id, r.status, COALESCE(r.wait_reason, ''),
			r.attempt, r.max_attempts, r.created_at, r.started_at, r.finished_at, r.logs, r.error, r.result, e.envelope
		FROM runs r JOIN events e ON e.id = r.event_id WHERE r.id = $1`, runID).Scan(
		&item.ID, &item.AutomationID, &item.RevisionID, &item.EventID, &item.Status, &item.WaitReason,
		&item.Attempt, &item.MaxAttempts, &item.CreatedAt, &item.StartedAt,
		&item.FinishedAt, &item.Logs, &item.Error, &item.Result, &eventJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Run{}, ErrRunNotFound
	}
	if err != nil {
		return domain.Run{}, err
	}
	var event domain.EventEnvelope
	if err := json.Unmarshal(eventJSON, &event); err != nil {
		return domain.Run{}, err
	}
	item.Event = &domain.RunEvent{
		ID:         event.ID,
		OccurredAt: event.OccurredAt,
		ReceivedAt: event.ReceivedAt,
		Trigger:    event.Trigger,
		Metadata:   runEventMetadata(event.Metadata),
	}
	return item, nil
}

func runEventMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	value := make(map[string]any)
	for _, key := range []string{"source", "actor", "approvalId", "parentRunId", "continuationKey"} {
		if item, exists := metadata[key]; exists {
			value[key] = item
		}
	}
	if len(value) == 0 {
		return nil
	}
	return value
}

func (s *Store) ListAuditEvents(ctx context.Context, automationID string, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, action, automation_id, actor, details, created_at
		FROM audit_events
		WHERE ($1 = '' OR automation_id = $1)
		ORDER BY created_at DESC, id DESC LIMIT $2`, automationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]AuditEvent, 0)
	for rows.Next() {
		var item AuditEvent
		if err := rows.Scan(&item.ID, &item.Action, &item.AutomationID, &item.Actor, &item.Details, &item.CreatedAt); err != nil {
			return nil, err
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) ListAuditEventsPage(ctx context.Context, filter AuditFilter, cursor ListCursor, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 501 {
		limit = 101
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, action, automation_id, actor, details, created_at
		FROM audit_events
		WHERE ($1 = '' OR automation_id = $1)
			AND ($2 = '' OR action = $2)
			AND ($3 = '' OR actor = $3)
			AND ($4::timestamptz IS NULL OR created_at >= $4)
			AND ($5::timestamptz IS NULL OR created_at <= $5)
			AND ($6 = '' OR (created_at, id) < ($7, $6))
		ORDER BY created_at DESC, id DESC LIMIT $8`, filter.AutomationID, filter.Action, filter.Actor,
		filter.Since, filter.Until, cursor.ID, cursor.CreatedAt, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]AuditEvent, 0)
	for rows.Next() {
		var item AuditEvent
		if err := rows.Scan(&item.ID, &item.Action, &item.AutomationID, &item.Actor, &item.Details, &item.CreatedAt); err != nil {
			return nil, err
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) ListNtfyTriggers(ctx context.Context) ([]domain.TriggerDefinition, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.automation_id, t.id, t.revision_id, t.type, t.config
		FROM triggers t
		JOIN automations a ON a.id = t.automation_id
		WHERE t.type = 'ntfy' AND t.enabled = true AND a.enabled = true
		ORDER BY t.automation_id, t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []domain.TriggerDefinition
	for rows.Next() {
		var item domain.TriggerDefinition
		if err := rows.Scan(&item.AutomationID, &item.TriggerID, &item.RevisionID, &item.Type, &item.Config); err != nil {
			return nil, err
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

// planSchedule returns when a stored schedule fires next. For an expression that
// never fires it returns nil and records that in the audit trail: that schedule
// stops, and the others keep running.
func planSchedule(ctx context.Context, tx pgx.Tx, automationID, triggerID string, config map[string]any, after time.Time) (*time.Time, error) {
	next, err := nextSchedule(config, after)
	if invalid, ok := errors.AsType[schedule.InvalidError](err); ok {
		return nil, insertAuditEvent(ctx, tx, "schedule.stopped", automationID, "system:scheduler", map[string]any{
			"triggerId": triggerID, "cron": config["cron"], "reason": invalid.Error(),
		})
	}
	if err != nil {
		return nil, err
	}
	return &next, nil
}

func nextSchedule(config map[string]any, after time.Time) (time.Time, error) {
	expression, _ := config["cron"].(string)
	timezone, _ := config["timezone"].(string)
	location := time.UTC
	if timezone != "" {
		loaded, err := time.LoadLocation(timezone)
		if err != nil {
			return time.Time{}, err
		}
		location = loaded
	}
	return schedule.Next(expression, after.In(location))
}

func retryDelay(attempt int) time.Duration {
	delay := time.Second * time.Duration(1<<min(attempt-1, 8))
	return min(delay, 5*time.Minute)
}

func nullableJSON(value json.RawMessage) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func insertAuditEvent(ctx context.Context, tx pgx.Tx, action, automationID, actor string, details map[string]any) error {
	if actor == "" {
		actor = "unknown"
	}
	detailsJSON, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_events (id, action, automation_id, actor, details)
		VALUES ($1, $2, $3, $4, $5)`, newID("audit"), action, automationID, actor, detailsJSON)
	return err
}

func newID(prefix string) string {
	bytes := make([]byte, 12)
	if _, err := rand.Read(bytes); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(bytes)
}
