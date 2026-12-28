"""Small event-driven plans for durable jobs. Store references, never file contents."""

from __future__ import annotations

import hashlib
import json
import re
from dataclasses import asdict, dataclass
from datetime import datetime, timedelta, timezone
from graphlib import TopologicalSorter
from uuid import uuid4

from .workflow import Job, StaleContinuation


def _name(value):
    if not isinstance(value, str) or not re.fullmatch(
        r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}", value
    ):
        raise ValueError("invalid step or resource name")


def _names(values):
    if not isinstance(values, tuple):
        raise ValueError("expected a tuple of names")
    for value in values:
        _name(value)
    if len(set(values)) != len(values):
        raise ValueError("duplicate name")


def _positive(value):
    if type(value) is not int or value < 1:
        raise ValueError("expected a positive integer")


def _utc(now):
    if now.utcoffset() is None:
        raise ValueError("step timestamps must be timezone aware")
    return now.astimezone(timezone.utc)


@dataclass(frozen=True)
class Fleet:
    os: str
    arch: str
    cpus: int
    memory_mib: int
    disk_mib: int
    capabilities: tuple[str, ...] = ()

    def __post_init__(self):
        _names(self.capabilities)
        for value in (self.os, self.arch):
            _name(value)
        for value in (self.cpus, self.memory_mib, self.disk_mib):
            _positive(value)

    def arguments(self):
        args = [
            "--os",
            self.os,
            "--arch",
            self.arch,
            "--cpus",
            str(self.cpus),
            "--memory",
            str(self.memory_mib),
            "--disk",
            str(self.disk_mib),
        ]
        for capability in self.capabilities:
            args.extend(["--capability", capability])
        return args


@dataclass(frozen=True)
class Step:
    name: str
    needs: tuple[str, ...] = ()
    timeout: int = 300
    attempts: int = 1
    fleet: Fleet | None = None
    requires: tuple[str, ...] = ()

    def __post_init__(self):
        _name(self.name)
        _names(self.requires)
        _names(self.needs)
        if self.fleet is not None and not isinstance(self.fleet, Fleet):
            raise ValueError("invalid Fleet requirements")
        _positive(self.timeout)
        _positive(self.attempts)


class Plan:
    """One claim or result per committed event. Workers run outside the transaction."""

    def __init__(self, *steps: Step):
        self.steps = {step.name: step for step in steps}
        if not steps or len(self.steps) != len(steps):
            raise ValueError("a plan needs unique steps")
        graph = {step.name: step.needs for step in steps}
        self.order = tuple(TopologicalSorter(graph).static_order())
        if set(self.order) != set(self.steps):
            raise ValueError("unknown step dependency")
        spec = json.dumps([asdict(step) for step in steps], sort_keys=True)
        self.digest = hashlib.sha256(spec.encode()).hexdigest()

    def _records(self, job):
        if job.value.get("plan", self.digest) != self.digest:
            raise StaleContinuation("job belongs to a different plan")
        return job.value.get("steps", {})

    def _status(self, step, record, now):
        if not record:
            return "waiting"
        if record["status"] == "running" and now >= datetime.fromisoformat(
            record["deadline"]
        ):
            return "retry" if record["attempt"] < step.attempts else "failed"
        return record["status"]

    def ready(self, job: Job, now: datetime) -> list[str]:
        now = _utc(now)
        records = self._records(job)
        available = []
        for name in self.order:
            step = self.steps[name]
            record = records.get(name)
            status = self._status(step, record, now)
            if status == "retry":
                if (
                    record.get("retryAt")
                    and datetime.fromisoformat(record["retryAt"]) > now
                ):
                    continue
            elif status != "waiting":
                continue
            if all(
                records.get(parent, {}).get("status") == "done" for parent in step.needs
            ):
                available.append(name)
        return available

    def snapshot(self, job: Job, now: datetime) -> dict:
        """A JSON view safe to display without exposing claim tickets."""
        now = _utc(now)
        records = self._records(job)
        ready = self.ready(job, now)
        steps = {}
        for name in self.order:
            spec = self.steps[name]
            record = records.get(name, {})
            info = {k: v for k, v in record.items() if k != "ticket"}
            info["status"] = (
                "ready" if name in ready else self._status(spec, record, now)
            )
            info["needs"] = list(spec.needs)
            if spec.requires:
                info["requires"] = list(spec.requires)
            if spec.fleet:
                info["fleet"] = asdict(spec.fleet)
            steps[name] = info
        statuses = {s["status"] for s in steps.values()}
        state = (
            "complete"
            if statuses == {"done"}
            else "failed"
            if "failed" in statuses
            else "running"
        )
        return {"job": job.key, "state": state, "steps": steps}

    def claim(self, job: Job, name: str, now: datetime) -> dict:
        now = _utc(now)
        if name not in self.ready(job, now):
            raise StaleContinuation("step is not ready")
        step = self.steps[name]
        deadline = (now + timedelta(seconds=step.timeout)).isoformat()
        ticket = uuid4().hex
        records = self._records(job)
        old = records.get(name)
        key = old["key"] if old else uuid4().hex
        history = (
            []
            if not old
            else [
                *old.get("history", []),
                {
                    "started": old["started"],
                    "finished": old.get("finished", old["deadline"]),
                    "error": old.get("error", "expired"),
                },
            ]
        )
        records[name] = {
            "ticket": ticket,
            "key": key,
            "status": "running",
            "started": now.isoformat(),
            "deadline": deadline,
            "attempt": len(history) + 1,
            "history": history,
        }
        job.transition("running", now, plan=self.digest, steps=records)
        return {
            "name": name,
            "key": key,
            "ticket": ticket,
            "deadline": deadline,
            "inputs": {key: records[key]["artifact"] for key in step.needs},
            "fleet": asdict(step.fleet) if step.fleet else None,
        }

    def finish(
        self,
        job: Job,
        ticket: str,
        now: datetime,
        *,
        artifact: str | None = None,
        error: str | None = None,
        retry_in: int = 0,
    ):
        now = _utc(now)
        records = self._records(job)
        name = next(
            (name for name, r in records.items() if r.get("ticket") == ticket), None
        )
        if not name or records[name]["status"] != "running":
            raise StaleContinuation("stale step result")
        record = records[name]
        if (
            not datetime.fromisoformat(record["started"])
            <= now
            < datetime.fromisoformat(record["deadline"])
        ):
            raise StaleContinuation("step result outside lease")
        if error is not None:
            _name(error)
            if artifact is not None or type(retry_in) is not int or retry_in < 0:
                raise ValueError("invalid failure result")
            retry = record["attempt"] < self.steps[name].attempts
            if retry:
                record["retryAt"] = (now + timedelta(seconds=retry_in)).isoformat()
            record.update(status="retry" if retry else "failed", error=error)
        else:
            if (
                not isinstance(artifact, str)
                or not artifact.strip()
                or len(artifact) > 512
            ):
                raise ValueError("expected a bounded artifact reference")
            record.update(status="done", artifact=artifact)
        record["finished"] = now.isoformat()
        job.transition(self.snapshot(job, now)["state"], now)

    def replay(self, job: Job, name: str, now: datetime):
        """Invalidate the selected outputs. Never race an active dependent."""
        now = _utc(now)
        records = self._records(job)
        if name not in records:
            raise ValueError("no prior attempt")
        affected = {name}
        for key in self.order:
            if affected.intersection(self.steps[key].needs):
                affected.add(key)
            if (
                key in affected
                and self._status(self.steps[key], records.get(key), now) == "running"
            ):
                raise StaleContinuation("cannot replay an active step")
        for key in affected:
            records.pop(key, None)
        job.transition(self.snapshot(job, now)["state"], now)

    def dispatch(self, job: Job, request: dict, now: datetime) -> dict:
        """Handle one worker event. Commit the result before executing any claim."""
        if request["plan"] != self.digest:
            raise StaleContinuation("worker and automation plans differ")
        action = request["action"]
        result = {}
        if action == "claim":
            result["task"] = self.claim(job, request["name"], now)
        elif action == "finish":
            self.finish(
                job,
                request["ticket"],
                now,
                artifact=request.get("artifact"),
                error=request.get("error"),
                retry_in=request.get("retry_in", 0),
            )
        elif action == "replay":
            self.replay(job, request["name"], now)
        elif action != "status":
            raise ValueError("unknown step action")
        result["workflow"] = self.snapshot(job, now)
        return result


def drive(
    exchange,
    plan: Plan,
    work,
    *,
    parallelism: int = 1,
    retry_in: int = 60,
    capabilities: tuple[str, ...] = (),
):
    """Run available work on a trusted host. Backoff and approvals never hold a worker."""
    from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait

    _positive(parallelism)
    _names(capabilities)
    if type(retry_in) is not int or retry_in < 0:
        raise ValueError("invalid retry interval")

    def send(action, **fields):
        return exchange({"plan": plan.digest, "action": action, **fields})

    snapshot = send("status")["workflow"]
    pending = {}
    failure = None
    with ThreadPoolExecutor(max_workers=parallelism) as pool:
        while True:
            for name in plan.order:
                if failure is not None or len(pending) >= parallelism:
                    break
                spec = plan.steps[name]
                if not set(spec.requires).issubset(capabilities):
                    continue
                if snapshot["steps"][name]["status"] != "ready" or any(
                    task["name"] == name for task in pending.values()
                ):
                    continue
                try:
                    response = send("claim", name=name)
                    snapshot = response["workflow"]
                    task = response["task"]
                    if task["name"] != name:
                        raise StaleContinuation("received an unexpected step")
                    pending[pool.submit(work, task)] = task
                except Exception as exc:
                    failure = exc
            if not pending:
                if failure is not None:
                    raise failure
                return snapshot
            done, _ = wait(pending, return_when=FIRST_COMPLETED)
            for future in done:
                ticket = pending.pop(future)["ticket"]
                try:
                    fields = {"artifact": future.result()}
                except Exception as exc:
                    fields = {"error": type(exc).__name__, "retry_in": retry_in}
                try:
                    snapshot = send("finish", ticket=ticket, **fields)["workflow"]
                except Exception as exc:
                    # Drain other in-flight claims before reporting the first failure.
                    if failure is None:
                        failure = exc
