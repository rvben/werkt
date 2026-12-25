# Management API

The management API is the stable control-plane surface for operators, external agents, and a future UI. It is distinct from trigger ingress: knowing a webhook URL does not grant access to inventory, run history, lifecycle changes, or manual execution.

The machine-readable OpenAPI 3.1 contract is served at `GET /api/openapi.yaml` and does not require authentication.

`GET /healthz` and `GET /readyz` both return build identity only after the
control plane can reach PostgreSQL. Staging and deployment automation should use
`/readyz`; the explicit name prevents an orchestrator from treating mere process
existence as readiness to accept work.

## Management workspace

`GET /app/` serves the responsive operator workspace embedded in the Werkt binary. It is deliberately a client of this management API rather than a separate administrative backend: deployment progress and diagnosis, inventory, detail, pause/resume, manual runs, run diagnosis, and audit history all use the endpoints documented below.

When OIDC is configured, choose **Connection** and continue with Authelia. Werkt uses authorization code flow with PKCE and nonce validation, verifies the signed ID token and UserInfo subject, requires an explicitly allowed email, and stores only an encrypted `HttpOnly`, `Secure`, `SameSite=Lax` browser session. Session mutations require a session-bound CSRF header, and audit attribution is derived from the verified subject rather than a browser-supplied header.

The connection dialog retains bearer-token access as an explicit agent/troubleshooting fallback. That token is held in `sessionStorage`, is never rendered into the page or embedded asset, and is cleared when the browser tab closes.

The top bar and every mutation confirmation show `WERKT_ENVIRONMENT`, `WERKT_INSTANCE`, and the attributed actor. This makes the operational target explicit before an operator pauses, rolls back, cancels, retries, or queues work. The workspace deliberately keeps secret and retention workflows API/CLI-only because they are safety-sensitive administrative operations; deployments are created by agents or the CLI and then monitored or recovered in the workspace.

The workspace is a convenience for operators, not a requirement for automation or agent access. An API-only deployment remains fully supported.

## Authentication and attribution

Set `WERKT_MANAGEMENT_TOKEN` and send it as a bearer token on every management request:

```http
Authorization: Bearer <token>
X-Werkt-Actor: agent:operator
```

`X-Werkt-Actor` is recorded in the audit trail but is attribution supplied by the authenticated caller, not a separate identity proof. If omitted, it is recorded as `api`. When every full-access and scoped management token is empty, management authentication is disabled for local development and Werkt emits a startup warning. Werkt binds to `127.0.0.1:8080` by default; explicitly configure a token and `WERKT_LISTEN_ADDR` before exposing it beyond the host.

For least privilege, configure scoped tokens instead of the legacy full-access token. `WERKT_MANAGEMENT_READ_TOKEN` grants reads; `WERKT_MANAGEMENT_OPERATE_TOKEN` adds pause/resume, rollback, and manual runs; `WERKT_MANAGEMENT_DEPLOY_TOKEN` adds deployment lifecycle; `WERKT_MANAGEMENT_SECRETS_TOKEN` adds secret lifecycle; and `WERKT_MANAGEMENT_RETENTION_TOKEN` adds retention plan/apply. Each non-read token also receives read access so its caller can verify outcomes. A valid token that lacks the required scope receives `403` with problem code `insufficient_scope` and the required scope in `context`.

Every error response contains stable `code`, human-readable `message`, backwards-compatible `error`, `retryable`, and an `X-Request-ID` echoed as `requestId`. Some conflicts include machine-readable context such as the deployment, automation, revision, secret, or required scope.

The embedded workspace may instead use the OIDC session cookie. Configure all of `WERKT_OIDC_ISSUER`, `WERKT_OIDC_CLIENT_ID`, `WERKT_OIDC_CLIENT_SECRET`, `WERKT_OIDC_REDIRECT_URL`, `WERKT_OIDC_ALLOWED_EMAILS`, and `WERKT_OIDC_SESSION_SECRET`. The issuer and redirect must use HTTPS, the session secret must be at least 32 bytes, and allowed emails are a comma-separated allowlist. Browser sessions default to 12 hours and can be adjusted with `WERKT_OIDC_SESSION_TTL`. OIDC discovery is retried on a later login if the provider is temporarily unavailable; bearer-token access remains available.

Health checks and trigger ingress (`/hooks/...` and `/email/...`) do not accept the management token as authority and remain outside this middleware. Trigger ingress has independent per-trigger credentials described in [security.md](security.md).

## Investigation registry

Issue investigations have a read-scoped lookup and operate-scoped reservation
and versioned update API. Records retain cloud task identity, starting revision,
findings and patch references independently of automation state and run
retention. See [supervised investigations](investigations.md) for commands,
state transitions, failure recovery, authorization and storage limits.

## Secrets

The management surface exposes encrypted-secret lifecycle without a reveal operation:

- `GET /api/v1/secrets` lists safe metadata.
- `GET /api/v1/secrets/{name}` returns safe metadata for one name.
- `PUT /api/v1/secrets/{name}` with `{"value":"...","description":"..."}` creates or rotates a value.
- `DELETE /api/v1/secrets/{name}` deletes only when no retained runnable revision references it.

Hierarchical names contain `/`; clients must percent-encode the name as one path segment. The Werkt client and CLI do this automatically. Responses contain only the name, optional description, monotonically increasing version, and timestamps. They never contain plaintext or ciphertext.

```bash
werkt secret set --from-env GITHUB_TOKEN infrastructure/process-alert/github
werkt secret list
werkt secret get infrastructure/process-alert/github
werkt secret delete infrastructure/process-alert/github
```

Create and rotation return `201` and `200` respectively. Invalid names or values return `400`; missing names return `404`; and a retained revision binding returns `409`. The control plane refuses to start without a valid persistent `WERKT_SECRET_KEY`. Mutations emit `secret.created`, `secret.rotated`, and `secret.deleted` audit events.

## Deployments

`POST /api/v1/deployments` accepts a gzip-compressed tar package and creates a durable asynchronous deployment. Supply all of these headers:

```http
Authorization: Bearer <token>
Content-Type: application/gzip
X-Werkt-Content-SHA256: <lowercase SHA-256 of the exact compressed body>
Idempotency-Key: <stable key for this intended deployment>
X-Werkt-Actor: agent:deployer
```

A new upload returns `202 Accepted`; an idempotent retry returns `200 OK` and the original deployment. The response includes `Location` for `GET /api/v1/deployments/{id}` and `Retry-After: 1` while the deployment is not terminal.

An idempotency key names the package, not the archive that carried it. `packageDigest` is the digest of the exact compressed body and stays the integrity check for the upload, while `contentDigest` covers the extracted tree: paths, permission bits, sizes, and contents. The same package compressed a second time can produce different bytes, so it is `contentDigest` the key promises is unchanged. Reusing a key for different package contents returns `409 Conflict`; reusing it for the same contents replays the original deployment. A key recorded before deployments carried a content digest is answered from the source it retained, and a key whose retained source has since been pruned returns `409 Conflict` as unverifiable rather than being treated as a match.

The lifecycle is `queued` → `validating` → optional `building` → optional `checking` → `activating` → `succeeded`. Any active stage can become `failed` or `cancelled`. The deployment detail includes ordered validation, build, check, and activation steps with bounded logs, errors, and timings. A successful response includes the automation, source content hash, immutable revision, and `provenance`: the signed artifact digest, effective digest-pinned images or resolved tool environment, signature algorithm, public key, and installation signing-key fingerprint. Revision activation, provenance persistence, and the transition to `succeeded` commit in the same database transaction.

`GET /api/v1/deployments` returns newest first and accepts `automation`, `status`, `limit`, and opaque `cursor` filters. When more history exists, the response includes `X-Werkt-Next-Cursor` and a relative `Link` with `rel="next"`. Agents should poll the resource named by `Location` until `succeeded`, `failed`, or `cancelled`; the CLI implements this contract:

```bash
WERKT_API_URL=https://werkt.example \
WERKT_MANAGEMENT_TOKEN="$WERKT_MANAGEMENT_TOKEN" \
werkt deploy --idempotency-key release-2026-08-22 ./automation
```

Cancel active work or retry the exact retained source of a failed/cancelled deployment:

```bash
werkt deployment cancel dep_...
werkt deployment retry dep_... --idempotency-key repair-2026-08-22
werkt deployment get dep_...
```

`POST /api/v1/deployments/{id}/cancel` is safe only for nonterminal work. `POST /api/v1/deployments/{id}/retry` requires `Idempotency-Key`, returns a new deployment linked by `retryOf`, and rejects successful or active jobs. A pruned source returns `409 Conflict` rather than silently accepting a retry that cannot run.

### Deployments and pending approvals

An approval can be answered only while the revision that opened it is active (see [Approvals](#approvals)), so activating a new revision would leave every pending approval unanswerable until it expires. Activation therefore refuses while the automation has a pending, unexpired approval on its active revision: the deployment fails, and its `error` names each approval with its title and expiry. Redeploying the active revision (unchanged content) is never refused, and resolved or expired approvals never block.

Answer the approvals and retry, or decide they can be abandoned and retry with the override:

```bash
werkt deployment retry dep_... -strand-approvals
```

The CLI flag sends `X-Werkt-Strand-Approvals: true` on `POST /api/v1/deployments/{id}/retry`; the header accepts only `true` or `false`, and anything else returns `400`. The override is recorded on the deployment as `strandApprovals` and, when it strands anything, in the `automation.deployed` audit event as `strandedApprovals`. An idempotency key belongs to one answer: reusing a key with the other value returns `409 idempotency_conflict`, which is why the CLI's default key for an override retry is `retry-ID-strand`.

Rollback is not guarded: it is the recovery path and must not be blocked by the requests it may strand. An approval requested by a run that finishes after the activation is opened on the revision that run started on, so it is unanswerable from the start; drain running work before deploying when that matters.

Package intake is streamed and bounded. Werkt rejects traversal paths, links, special files, duplicate case-insensitive names, the reserved `.werkt` metadata directory, excessive entries, and compressed or expanded bodies over the configured limits before any build runs. A Husker manifest may request exact versions through `runtime.tools`, or use `runtime.image` and `runtime.buildImage` as digest-pinned OCI escape hatches. Tools and image fields are mutually exclusive.

## Retention plans

Retention is an explicit plan/apply workflow. Create a persisted dry run with `POST /api/v1/retention/plans`; the policy uses positive Go duration strings and per-automation count floors:

```json
{
  "sourceMaxAge": "720h",
  "artifactMaxAge": "2160h",
  "keepRetryableSources": 3,
  "keepInactiveRevisions": 5
}
```

An item is eligible only when it is older than its age limit and outside its count floor. Active deployment sources, active revision artifacts, artifacts being reused by an in-progress deployment, and artifacts referenced by queued or running runs are always protected. Successful deployment sources use the age limit because they are not retryable; failed and cancelled sources receive both protections.

Plans expire after 15 minutes and expose only relative `storageKey` values, never host filesystem paths. Applying `POST /api/v1/retention/plans/{id}/apply` re-evaluates every candidate before detaching database references and deleting storage. Items that became protected are recorded as `skipped`; deletion errors are recorded as `failed`. Apply is lease-protected and idempotent, and both planning and final outcomes emit audit events.

```bash
werkt retention plan --source-max-age 720h --artifact-max-age 2160h
werkt retention get ret_...
werkt retention apply ret_...
```

Artifact retention intentionally makes sufficiently old inactive revisions unavailable for rollback. A rollback to a pruned revision returns `409 Conflict`; its immutable metadata and history remain available.

## Automations

`GET /api/v1/automations` returns the organized inventory. Each summary includes the authoritative latest run identity, status, and creation time when the automation has run, so clients do not need to infer health from a bounded global history window. Optional filters are `project`, `folder`, `label`, `q`, and `enabled`.

`GET /api/v1/automations/{id}` returns metadata, the active manifest, effective trigger state, and revision history. Each attested revision includes its complete `provenance` object; legacy metadata without retained storage remains explicitly unattested.

`PATCH /api/v1/automations/{id}` accepts one strict JSON shape:

```json
{"enabled": false}
```

Pausing blocks schedule, webhook, email, and ntfy ingestion. Manual runs remain available for diagnosis. Resuming recalculates each schedule from the next future occurrence, so missed intervals are not replayed as a backlog. Redeployment preserves the paused state.

Validation refuses a schedule whose cron expression cannot be read or whose date never occurs, such as `0 8 31 2 *`. If an active automation still holds one, Werkt stops only that schedule: a run that was already planned still starts, but Werkt plans no new one, omits `nextFireAt`, and records a `schedule.stopped` audit event with the trigger, the expression, and the reason. The other triggers keep working, also after a resume or a rollback. Deploy a corrected package to start the schedule again.

A schedule that cannot be handled for another reason, such as a time zone this host does not have, stays due. Werkt logs the problem with the name of the automation and the trigger, tries again in every round, and runs the other schedules as usual.

`POST /api/v1/automations/{id}/rollback` with `{"revisionId":"rev_..."}` first verifies the retained artifact digest and Ed25519 signature, then atomically reactivates that revision and reconstructs its effective triggers. Verification failure returns `409` without changing active state. Repeating a rollback to the active revision is a no-op. The equivalent CLI is `werkt rollback AUTOMATION_ID REVISION_ID`.

## Manual runs

`POST /api/v1/automations/{id}/runs` queues the request body as the event data for a synthetic `manual` trigger. The body must be JSON and is limited to 2 MiB. Use `Idempotency-Key` to make retries safe; the same key for the same automation returns the original run with `created: false`. An optional `X-Werkt-Expected-Revision` header makes the active revision an atomic precondition; a mismatch returns `409` without queueing work, while a replay of an already-used idempotency key still returns its original run.

```bash
curl -H "Authorization: Bearer $WERKT_MANAGEMENT_TOKEN" \
  -H 'X-Werkt-Actor: agent:operator' \
  -H 'Idempotency-Key: diagnostic-2026-08-18' \
  -H 'Content-Type: application/json' \
  -d '{"reason":"diagnostic"}' \
  http://127.0.0.1:8080/api/v1/automations/process-alert/runs
```

Manual runs use the active immutable revision and the manifest's retry and concurrency policies, even while the automation is paused.

## Approvals

`GET /api/v1/approvals` lists typed operator requests and accepts `automation`,
`status`, `limit`, and opaque `cursor` filters. `GET /api/v1/approvals/{id}`
returns the declared fields, allowed actions, expiry, requesting run, and exact
immutable revision.

`POST /api/v1/approvals/{id}/actions` requires `Idempotency-Key` and
`X-Werkt-Expected-Revision`. The strict body is
`{"action":"approve","fields":{...}}`. Werkt validates the response against
the request, atomically records actor attribution and the decision, and queues
an `approval` continuation pinned to the reviewed revision. A resolved or
expired request, or an automation whose active revision changed during review,
returns `409` without queueing work. An idempotent replay returns the original
decision and run. A deployment that would change the active revision while an
approval is pending is refused for this reason; see
[Deployments and pending approvals](#deployments-and-pending-approvals).

## Runs and audit history

`GET /api/v1/runs` accepts `automation`, `status`, `limit`, and opaque `cursor` filters. `limit` must be from 1 to 500. Listings return log-free summaries; `GET /api/v1/runs/{id}` returns the full event identity, sanitized logs, error, and structured result. A next page is advertised with `X-Werkt-Next-Cursor` and a relative `Link`.

`GET /api/v1/audit` accepts `automation`, `action`, `actor`, RFC 3339 `since`/`until`, `limit`, and opaque `cursor`. Deployments, pause/resume changes, stopped schedules, newly created manual runs, secret lifecycle changes, retention plans, and retention outcomes are recorded transactionally with their database state change. Idempotent no-ops do not create duplicate audit events.
