# Execution boundary

Werkt owns automation definitions, triggers, durable events, revision history, queueing, retries, concurrency, and run results. Executors own the mechanics and isolation of one attempt. Husker is an execution plane, not a second scheduler.

## Deployment lifecycle

Agents upload a deterministic package to the management API. Werkt verifies the digest while streaming the bounded body to disk, safely extracts it into private staging, and records an idempotent `queued` deployment. A lease-backed worker then advances it through `validating`, `building`, and `activating`. Expired leases can be reacquired after a worker crash.

The source package stays private to the control plane and is retained after a terminal result so an operator or agent can retry the exact same bytes without uploading a subtly different package. Policy-driven retention later expires old material through a persisted dry-run/apply workflow. Before publication, Werkt hashes the artifact tree and signs a statement binding it to the source and effective execution environment. Activation stores that provenance with the immutable revision, replaces effective triggers, and marks the deployment successful in one transaction, so clients cannot observe an active revision paired with a failed or unfinished job.

When `runtime.tools` is present, validation resolves its exact versions through
the built-in catalog. Werkt verifies a local Husker base-image digest and a
host-provisioned mise binary digest, uploads mise into a secret-free preparation
VM, installs only catalogued tools with filtered egress, verifies the guest
platform and tool capabilities, stops the VM, and promotes its root filesystem
through Husker's image API. The logical inputs and resulting image digest are
folded into the revision hash and signed provenance before activation. A repeat
deployment reuses only an image with the expected parent and digest.

## Build lifecycle

When a manifest defines `runtime.build` or `deployment.checks`, deployment copies the source into a private staging directory before invoking the selected builder. Checks are ordered command arrays with stable IDs and independent timeouts. They run after the optional build and must all pass before activation. The process backend invokes these commands on the Werkt host for trusted local development only. The Husker backend instead:

1. Verifies the revision's prepared `runtime.tools` image digest, or ensures the digest-pinned image escape hatch is present, then creates a fresh VM from it.
2. Gives the VM an independent hard expiration and `owner: werkt/build/<automation-id>`.
3. Uploads and extracts the source, then invokes the build and check arrays directly without a shell in the same disposable VM.
4. Archives the completed guest workspace and downloads it using bounded ranged reads.
5. Extracts into a second staging directory, rejecting absolute paths, traversal, links, and special files.
6. Atomically replaces the unbuilt staging tree and destroys the builder VM. Only then can deployment publish the content-addressed revision.

Builder networking defaults to `nat` because dependency resolution commonly needs outbound access. Runtime networking remains independently set to `none`. Fully vendored builds can set `WERKT_HUSKER_BUILD_NETWORK=none`. `runtime.buildImage` should contain the compiler and `/bin/tar`; `runtime.image` only needs the final runtime and `/bin/tar`.

Validation, build, every check, and activation are durable deployment steps with timestamps, bounded logs, and a terminal error. Cancellation is immediate for queued work and cooperative for active commands; the worker context terminates the local process or guest request. If that worker is gone, the next one finishes the cancellation once the lease has expired. Failed and cancelled jobs can be retried from their retained source. Rollback is different: it atomically makes an already-published immutable revision active again and reconstructs its trigger set without rebuilding code.

## Storage retention

Werkt stores extracted deployment sources under `deployment-sources` and content-addressed runtime artifacts under `artifacts`. Retention plans group shared paths before making decisions, so a retry chain that references one source is treated as one storage item. Age and per-automation count rules are additive protections: storage must exceed both before it becomes a candidate.

Apply re-runs candidate selection and then performs a final database-side protection check. Database references are detached before an owned direct-child path is removed, preventing future work from discovering storage during deletion. Active sources, active revisions, artifacts being reused by in-progress deployments, and artifacts needed by queued or running runs cannot be detached. Historical rows, deployment diagnostics, revision manifests, and audit events remain in PostgreSQL after their filesystem material is pruned.

Each runnable revision also owns immutable bindings to its named secrets. Artifact pruning releases those bindings only after the same final protection checks, because a revision without an artifact can no longer execute or be rolled back. This lets operators delete credentials that are referenced only by pruned history without weakening active revision safety.

## Stable automation contract

Every executor starts `runtime.command` in the deployed artifact directory and provides:

- `WERKT_AUTOMATION_ID`
- `WERKT_REVISION_ID`
- `WERKT_RUN_ID`
- `WERKT_EVENT_PATH`, containing the normalized event envelope
- `WERKT_RESULT_PATH`, initialized to `{}` and expected to contain valid JSON at exit
- `WERKT_CONTROL_PATH`, initialized to `{}` and accepting one durable continuation request

When `execution.state.enabled` is true, Werkt also provides:

- `WERKT_STATE_PATH`, initialized with the automation's latest committed JSON object
- `WERKT_STATE_VERSION`, the decimal version of that snapshot

The automation may replace the state file with another JSON object of at most
1 MiB by default. Operators can override this with the positive byte count
`WERKT_MAX_AUTOMATION_STATE_BYTES`; each run receives the effective limit in
`WERKT_STATE_MAX_BYTES`. Both input and output snapshots use the same limit.
Lowering the limit below an existing snapshot prevents that automation from
running until the limit is restored or its state is reduced.
Werkt reads it only after a zero exit and commits it in the same
database transaction that marks the run successful. Failed attempts never
advance state. A compare-and-swap on the supplied version prevents a stale
attempt from overwriting a newer transition. Stateful manifests must use
`execution.concurrency: forbid`; this keeps external side effects and state
transitions serialized instead of pretending they can be rolled back together.
State is durable operational data, not a secret store: credentials still belong
in the vault.

For `runtime.language: python`, Werkt injects its dependency-free authoring SDK
under the reserved `.werkt-sdk/python` artifact path and sets `PYTHONPATH` for
deployment build commands, checks, and run attempts. The SDK digest is folded
into the revision's content hash. Packages therefore cannot shadow the managed
SDK path, and SDK changes create new immutable revisions instead of altering
existing artifacts. The underlying files and environment variables remain the
portable contract for other languages.

After a successful attempt, an automation may write run control of at most 64
KiB, not counting approval images (below). A deferred continuation is pinned to the same immutable revision
and becomes runnable at the declared RFC 3339 time, up to 30 days ahead:

```json
{"defer":{"key":"recording-42.poll","until":"2026-08-31T12:00:00Z","data":{"recordingId":"42"}}}
```

An approval creates a typed operator task. Fields may be `text`,
`textarea`, `number`, `boolean`, `select`, or `image`; actions are `approve` or
`reject`. The eventual decision queues a pinned `approval` event rather than
mutating or re-running the requesting attempt:

```json
{"approval":{"key":"recording-42.publish","title":"Publish recording?","expiresAt":"2026-08-31T18:00:00Z","fields":[{"id":"title","label":"Title","type":"text","required":true}],"actions":[{"id":"approve","label":"Publish","style":"primary","requiresFields":true},{"id":"reject","label":"Skip","style":"neutral"}]}}
```

An `image` field shows the reviewer the evidence a decision rests on, such as
the frame a value was read from. Its `value` is an inline JPEG,
`data:image/jpeg;base64,` followed by strictly padded base64, of at most 256 KiB
decoded and 4096 pixels on each side, and an approval's images total at most
1 MiB. An image that does not decode is refused when the control is read, so
the inbox never shows a broken one. It is display-only: it
cannot be `required`, a decision that submits a value for it is refused, and it
is not repeated in the `approval` event, since the automation already holds it.
Approval lists omit image values; fetching the single approval returns them.

An automation may request both an approval and one deferred continuation in the
same control object. This is intended for a durable expiry or escalation step:
the approval and timer are inserted atomically, and the deferred run must treat
an already-resolved approval as a stale no-op.

An automation may also request up to eight provider-neutral operator messages.
Keys must be unique within the run, text is bounded, and priority is `low`,
`default`, or `high`. Werkt, rather than automation code, selects destinations,
holds provider credentials, attaches the run link, retries delivery, and audits
the outcome:

```json
{"notifications":[{"key":"recording.started","title":"Recording started","body":"The Sunday service recording has started.","priority":"default"}]}
```

A message opens its run unless the automation names a better place: `url` is
an absolute HTTPS link without credentials (at most 2048 bytes), and the
optional `urlTitle` (at most 40 characters) labels it where the provider shows
a button. Use it for the record the run just changed, so the operator lands
where a correction is made rather than in a log. Werkt checks the link again
when it renders the message and falls back to the run for one that fails.

```json
{"notifications":[{"key":"sermon.published","title":"Sermon published","body":"Archive row 12 now holds this sermon.","url":"https://docs.google.com/spreadsheets/d/EXAMPLE/edit#gid=0&range=A12:D12","urlTitle":"Edit the row"}]}
```

Control is read and persisted only after a zero exit, in the same database
transaction as the run result and state commit. A failed attempt therefore
cannot leave behind a timer, approval, or notification. Malformed data, past or overly distant
times, duplicate fields, or undeclared action shapes fail the attempt instead
of guessing intent.

An outcome the database refuses also fails the attempt, and none of it is
kept. Examples are a result, state, or control text that contains the JSON
escape `\u0000`, and an approval key this automation already used. The run
error starts with `record run outcome:`, and the usual retry policy applies.
A temporary database error, or state that changed while the run was busy, does
not fail the attempt: the run is repeated when its lease expires.

A run or deployment whose stored record cannot be read fails before anything
is executed. The error starts with `read run` or `read deployment` and names
the unreadable part.

A panic in Werkt itself while it handles a run or deployment fails only that
run or deployment. The error starts with `panic:`, and the server log has the
stack trace.

Standard output and error are redacted against the exact secrets resolved for that attempt, then bounded to 1 MiB and persisted as run logs. Bytes that are not UTF-8 text, and NUL, are stored as the replacement character U+FFFD. A non-zero exit fails the attempt. Exit code 124 is treated as a timeout. The runtime language is not part of this protocol.

## Husker attempt lifecycle

1. Werkt derives a collision-resistant VM name from the run ID and attempt.
2. For a second or later attempt, it destroys the VM of every earlier attempt of the run, treating one already gone as destroyed. An earlier attempt whose worker lost its lease may still be executing, so if any of those VMs cannot be confirmed gone, this attempt ends before it creates anything. A run that waited because Husker could not be reached starts the same attempt again, so Werkt first destroys a VM that attempt left behind as well.
3. It verifies the Ed25519 attestation and current artifact-tree digest before crossing the execution boundary.
4. It verifies the prepared `runtime.tools` image digest (or resolves the pinned OCI escape hatch), then creates a VM from it with the requested resources, a manifest-derived network policy, `owner: werkt/<run-id>`, and a hard lifetime covering provisioning, execution, and cleanup grace. A create whose response is lost still counts as a VM to destroy. A create Husker refused because the name was taken, or one that never got a connection, does not.
5. It waits for the guest agent, uploads the compressed immutable artifact in bounded chunks, and extracts it into a fresh guest directory.
6. It uploads the event, initializes the result, and invokes `runtime.command` without a shell.
7. It collects bounded logs and the JSON result, then destroys the VM using a cleanup context independent of the run context.
8. If the worker or control plane disappears, Husker's durable expiration reaper destroys the VM.

Werkt retries a Husker request Husker rate-limited after the wait Husker announces, since the limit rejects a request before it is handled. A dropped connection or an unavailable gateway may hide a request Husker already acted on, so those are retried only for reads and deletes. Every retry stays inside the caller's deadline, and a request with no deadline of its own is bounded at five minutes.

When Husker refuses to create an automation's VM to preserve host memory, Werkt puts the run back in its durable queue without spending an execution attempt. It retries after two minutes plus up to 30 seconds of jitter, with a final check due 30 minutes after the first refusal. If Husker still refuses at that check, Werkt marks the run failed, opens one capacity incident per automation, and queues one `run.failed` notification. It audits subsequent failures and sends a recovery notification after the automation next succeeds. Build requests keep their existing retry behavior.

When Husker cannot be reached before the automation's command is sent, Werkt also puts the run back in the queue without spending an attempt. This covers a refused, dropped or unanswered connection while Werkt removes earlier VMs, prepares the image, creates the VM, or uploads files. Werkt checks again after 15 to 30 seconds. If a check 30 minutes or more after the first one still finds Husker unreachable, the run fails with the reason `runner_unreachable`. A scheduled run gives way sooner: it fails at the first such check after its schedule has queued another run, so a long outage leaves one waiting run per schedule. A check that does reach Husker lets the run go ahead, even when the next scheduled run is already queued.

An attempt has 30 minutes to wait for capacity and, separately, 30 minutes to wait for a connection, each counted from the first time it had to. A later attempt gets its own time to wait for a connection.

Once the automation's command may have reached Husker, a lost connection hides whether the automation ran. That attempt fails and uses the configured retry budget. The same holds for an error Husker itself returns, and for a step that runs out of its own time after Husker accepted the connection. A command that never got a connection was never sent, so that run waits.

A waiting run keeps the status `queued`. The API reports `waitReason` as `runner_capacity` or `runner_unreachable`, and the workspace shows the reason in place of "Queued". The last error is available in the run's details.

Automations that set `execution.dependencyExitCodes: true` can exit with code `75` when an upstream dependency is temporarily unavailable. Werkt retries this status using the configured retry budget. Exit with code `77` when an upstream credential is rejected. Werkt marks the run failed immediately because retrying the same credential cannot restore access. Other process exit codes use the usual retry policy.

On `SIGTERM` or `SIGINT` the control plane stops accepting API requests and cancels its workers, then waits up to `WERKT_SHUTDOWN_PERIOD` for them to finish. The period is only an upper bound, since a drain usually takes seconds; it has to outlast the Husker cleanup timeout plus the time to record an outcome, and Werkt warns at startup when it does not. A cancelled attempt destroys its VM (the process executor kills the command's whole process group instead) and is released back to the queue for immediate pickup. An interruption never fails a run by itself: the run is picked up again even with no retries left, although the new attempt counts toward the limit, as an attempt reclaimed after a lost lease does. An attempt that finished as shutdown began is recorded as it finished. A service manager must allow more than the shutdown period before killing the process: an attempt it kills is recovered when its lease expires, and its VM is destroyed by the next attempt or by Husker's expiration.

The runtime network policy is part of the immutable manifest. An empty
`runtime.egress` produces `network: none`. A non-empty policy produces
`network: filtered` and exact hostname, protocol, and port entries. TCP is the
default protocol. Husker resolves hostnames and pins their IPv4 addresses before
boot, permits only the configured gateway and DNS infrastructure around those
destinations, and denies other IPv4, IPv6, and layer-2 traffic. The distinct
`filtered` mode is a compatibility guard: an older daemon rejects the request
instead of ignoring the unknown rules and granting unrestricted NAT.

The process executor cannot enforce network policy and therefore rejects a
manifest that declares `runtime.egress`. Runtime egress is intentionally not a
worker-wide switch. Build networking remains separately operator-controlled
through `WERKT_HUSKER_BUILD_NETWORK` because dependency resolution occurs before
the runtime artifact boundary.

## Security properties and non-goals

- Artifact paths are relative tar entries; symlinks and special files are rejected.
- API uploads are chunked below Husker's default request and file-write ceilings.
- Build artifacts and runtime results are downloaded in bounded ranges and checked for size or modification changes between chunks.
- Husker bearer credentials stay in the worker configuration and are never exposed to automation code.
- Only manifest environment values, explicitly named vault values, and reserved Werkt protocol values are sent to the guest.
- Transactional automation state is bounded to a configurable JSON object (1 MiB by default), is never
  committed from a failed attempt, and cannot be updated by a worker that lost
  its run lease.
- Runtime VMs are offline unless their immutable manifest contains explicit
  egress destinations; policies cannot be silently downgraded to plain NAT.
- The VM deadline is activity-independent. It remains effective during stuck commands and after orchestrator failure.
- Husker's `owner` field is correlation metadata, not an authorization boundary.
- Artifact attestations use an installation-scoped key derived from `WERKT_SECRET_KEY`; independent transparency-log publication is not yet implemented.
- Current Husker authentication represents one trust domain. Per-tenant authorization and quotas are future work.

## Pooling

Husker pools currently restore NAT-mode Firecracker snapshots. Werkt does not silently trade away its no-network default for faster startup, so this backend cold-boots one-shot VMs. Pool checkout can be introduced after Husker supports isolated forks and the same durable expiration metadata on checkout.
