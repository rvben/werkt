# Control-plane notifications

Werkt emits durable operator events for automation messages, decisions, and
terminal failures.
Routes fan each event out to one or more operator-managed destinations without
giving provider credentials to automation code or making delivery part of an
automation transaction.

Supported events:

- `notification.test` (operator-generated with `werkt notification test`)
- `automation.notification` (requested by a successful automation run)
- `approval.requested`
- `approval.expiring`
- `approval.resolved`
- `run.failed` (first terminal failure in an open incident)
- `run.recovered` (a closed incident, delivered to the failure destinations unless a recovery route matches)

Supported providers are ntfy, Telegram Bot API, Pushbullet, Pushover, and a
signed generic webhook. Delivery is at least once: every destination receives a
stable delivery ID, retries use exponential backoff, ntfy receives that ID as
`X-Sequence-ID`, and webhooks receive it as both `Idempotency-Key` and
`X-Werkt-Delivery`.
Providers without a deduplication primitive can occasionally show a duplicate
if Werkt loses its database lease after the provider accepted a request.

## Run incidents

Werkt groups terminal failures by automation, trigger, and reason. It sends
one opening notification, retains each run in the run history, and closes the
incident after two successful runs started after its latest failure. An automation
can set `skipRecovery: true` in its run control when a successful run did not
exercise the dependency. Runner capacity incidents cover all triggers of one automation and close on its next
successful run. Recovery messages use normal priority.

A run that waits for its runner has not failed and sends nothing. It counts as
a failure when its wait ends without a runner, see
[Husker attempt lifecycle](execution.md#husker-attempt-lifecycle).

The notification links to the run and uses a fixed description of the failure
category. Runtime errors and logs stay in the run's diagnostics.

## Configuration

Set `WERKT_NOTIFICATIONS_FILE` to an operator-owned JSON file. An inline
`WERKT_NOTIFICATIONS_JSON` value is also supported for small development
setups; configure only one. Files may contain secret names but never secret
values.

```json
{
  "destinations": [
    {
      "id": "operator-phone",
      "provider": "ntfy",
      "server": "https://notify.example.com",
      "topic": "automation-approvals",
      "tokenSecret": "notifications/ntfy/token"
    },
    {
      "id": "operator-chat",
      "provider": "telegram",
      "botTokenSecret": "notifications/telegram/bot-token",
      "chatId": "123456789"
    },
    {
      "id": "operator-pushbullet",
      "provider": "pushbullet",
      "accessTokenSecret": "notifications/pushbullet/access-token"
    },
    {
      "id": "operator-pushover",
      "provider": "pushover",
      "appTokenSecret": "notifications/pushover/app-token",
      "userKeySecret": "notifications/pushover/user-key"
    },
    {
      "id": "incident-router",
      "provider": "webhook",
      "url": "https://events.example.com/werkt",
      "signingSecret": "notifications/webhook/signing-secret"
    }
  ],
  "routes": [
    {
      "events": ["automation.notification", "approval.requested", "approval.expiring"],
      "destinations": ["operator-phone", "operator-chat"]
    },
    {
      "events": ["run.failed", "run.recovered"],
      "automations": ["backup", "certificate-renewal"],
      "destinations": ["incident-router"]
    }
  ]
}
```

Omitting `automations` matches every automation. `"*"` has the same meaning;
other entries are exact automation IDs. Overlapping routes are deduplicated per
event and destination.

Store provider credentials with `werkt secret set`. ntfy accepts either
`tokenSecret` for bearer authentication or `basicSecret` for a vault value in
`username:password` form. Telegram requires `botTokenSecret` and `chatId`.
Pushbullet requires `accessTokenSecret` and can optionally target one `deviceId`
or `channelTag`. Pushover requires `appTokenSecret` and `userKeySecret`; optional
`device` and `sound` fields narrow the target or select a sound. Its optional
`server` field supports a trusted egress proxy and otherwise defaults to
`https://api.pushover.net`. Pushover receives normal priority for new approval
requests and high priority for expiry warnings and failed runs. Approval expiry
is also sent as a TTL, preventing stale requests from appearing after they can
no longer be resolved. A webhook may use `authorizationSecret`, `signingSecret`,
or both. Signed webhooks receive an HMAC-SHA256 signature over
`<timestamp>.<delivery-id>.<raw-body>`.

`WERKT_PUBLIC_URL` controls links in messages. Approval messages always open the
signed-in Werkt inbox; providers cannot resolve an approval directly. The
default expiry reminder is 24 hours before expiry and can be changed with
`WERKT_NOTIFICATION_EXPIRY_WARNING`. `WERKT_NOTIFICATION_POLL` controls the
outbox polling interval.

Delivery results are recorded as `notification.delivered` and
`notification.failed` audit events. Payloads intentionally omit approval field
values, runtime logs, and exception text. Provider credentials are resolved
only immediately before a request and are never stored in the outbox.

Automations request `automation.notification` through the language-neutral run
control contract or the Python SDK's `context.notify()`. Each message has an
idempotency key scoped to the run, a title, a body, and `low`, `default`, or
`high` priority. Werkt validates and commits at most eight messages with the
successful run and handles routing and delivery. Messages open the run by
default. An automation can supply a validated HTTPS link and action label for
the affected record. Providers, destinations, and credentials remain under
operator control. Automation authors must still avoid including secrets or sensitive input
in message text.

After configuring a route for `notification.test`, exercise the complete
durable path with `werkt notification test`. It queues an ordinary outbox event
and records `notification.test_enqueued`; the worker's usual delivered or
failed audit event is the authoritative result.

If a pending approval's original prompt was missed, an operator can queue a
fresh, audited prompt without altering the decision or expiry:

```sh
werkt notification resend-approval approval_...
```
