from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import tempfile
import unittest

from werkt import Context, DurableWorkflow, StaleContinuation
from werkt.steps import Plan, Step, Fleet


class StepsTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        self.ctx = Context(
            "media",
            "rev",
            "run",
            root / "control",
            state_path=root / "state",
            result_path=root / "result",
        )
        self.now = datetime(2026, 12, 1, tzinfo=timezone.utc)
        self.spec = Fleet(
            os="linux",
            arch="x64",
            cpus=2,
            memory_mib=1536,
            disk_mib=4096,
            capabilities=("encode",),
        )
        self.plan = Plan(
            Step("read"),
            Step("audio", ("read",)),
            Step("title", ("read",)),
            Step(
                "encode", ("audio", "title"), fleet=self.spec, timeout=600, attempts=2
            ),
            Step("check", ("encode",)),
        )
        self.job, _ = DurableWorkflow(self.ctx).start("recording-1", "ready", self.now)

    def restart(self):
        self.ctx.commit({})
        self.ctx.state = json.loads(self.ctx.state_path.read_text())
        self.job = DurableWorkflow(self.ctx).get("recording-1")

    def do(self, name):
        task = self.plan.claim(self.job, name, self.now)
        self.plan.finish(self.job, task["ticket"], self.now, artifact=name + "-ref")
        self.restart()

    def test_dependency_barrier_and_immutable_inputs_survive_separate_runs(self):
        self.assertEqual(self.plan.ready(self.job, self.now), ["read"])
        self.do("read")
        self.assertEqual(self.plan.ready(self.job, self.now), ["audio", "title"])
        self.do("title")
        with self.assertRaises(StaleContinuation):
            self.plan.claim(self.job, "encode", self.now)
        self.do("audio")
        task = self.plan.claim(self.job, "encode", self.now)
        self.assertEqual(task["inputs"], {"title": "title-ref", "audio": "audio-ref"})
        self.assertEqual(task["fleet"]["disk_mib"], 4096)
        self.restart()
        self.assertEqual(self.plan.ready(self.job, self.now), [])
        self.plan.finish(self.job, task["ticket"], self.now, artifact="clip-ref")
        self.do("check")
        self.assertEqual(self.job.state, "complete")

    def test_dead_worker_delayed_failure_and_late_result(self):
        for name in ("read", "audio", "title"):
            self.do(name)
        first = self.plan.claim(self.job, "encode", self.now)
        self.now += timedelta(seconds=600)
        self.restart()
        self.assertEqual(self.plan.ready(self.job, self.now), ["encode"])
        second = self.plan.claim(self.job, "encode", self.now)
        self.assertEqual(first["key"], second["key"])
        self.assertNotEqual(first["ticket"], second["ticket"])
        with self.assertRaises(StaleContinuation):
            self.plan.finish(self.job, first["ticket"], self.now, artifact="late")
        self.plan.finish(self.job, second["ticket"], self.now, error="timeout")
        self.restart()
        self.assertEqual(self.job.state, "failed")
        self.assertFalse(self.plan.ready(self.job, self.now))
        self.assertEqual(
            self.plan.snapshot(self.job, self.now)["steps"]["encode"]["attempt"], 2
        )

    def test_retry_backoff_and_replay_only_invalidate_descendants(self):
        for name in ("read", "title", "audio"):
            self.do(name)
        first = self.plan.claim(self.job, "encode", self.now)
        self.plan.finish(
            self.job, first["ticket"], self.now, error="unavailable", retry_in=30
        )
        self.restart()
        self.assertFalse(self.plan.ready(self.job, self.now))
        self.now += timedelta(seconds=30)
        self.do("encode")
        self.do("check")
        self.plan.replay(self.job, "audio", self.now)
        self.restart()
        self.assertEqual(self.plan.ready(self.job, self.now), ["audio"])
        self.do("audio")
        second = self.plan.claim(self.job, "encode", self.now)
        self.assertNotEqual(second["key"], first["key"])
        with self.assertRaises(StaleContinuation):
            self.plan.replay(self.job, "read", self.now)

    def test_reject_invalid_requirements_cycles_and_changed_plan(self):
        with self.assertRaises(ValueError):
            Plan(Step("a", ("b",)), Step("b", ("a",)))
        with self.assertRaises(ValueError):
            Plan(Step("a", ("missing",)))
        for bad in (None, 0, False, -1):
            with self.assertRaises(ValueError):
                Fleet("linux", "x64", bad, 1536, 4096)
        self.assertEqual(
            self.spec.arguments(),
            [
                "--os",
                "linux",
                "--arch",
                "x64",
                "--cpus",
                "2",
                "--memory",
                "1536",
                "--disk",
                "4096",
                "--capability",
                "encode",
            ],
        )
        self.do("read")
        with self.assertRaises(StaleContinuation):
            Plan(Step("read")).ready(self.job, self.now)

    def test_worker_loses_no_siblings_on_exception(self):
        from werkt.steps import drive

        def event(body):
            result = self.plan.dispatch(self.job, body, self.now)
            self.restart()
            return json.loads(json.dumps(result))

        def work(task):
            if task["name"] == "title":
                raise TimeoutError("do not leak this")
            return "ref:" + task["name"]

        status = drive(event, self.plan, work, parallelism=2)
        self.assertEqual(status["state"], "failed")
        self.assertEqual(status["steps"]["audio"]["artifact"], "ref:audio")
        self.assertEqual(status["steps"]["title"]["error"], "TimeoutError")
        self.assertNotIn("do not leak", json.dumps(status))
        self.assertNotIn("ticket", json.dumps(status))
        event({"action": "replay", "name": "title", "plan": self.plan.digest})
        status = drive(event, self.plan, lambda t: "ref:" + t["name"])
        self.assertEqual(status["state"], "complete")

    def test_expired_result_does_not_discard_healthy_sibling(self):
        import threading
        from werkt.steps import drive

        plan = Plan(Step("short", timeout=1), Step("long", timeout=120))
        released = threading.Event()

        def event(body):
            now = self.now
            if body["action"] == "finish":
                now += timedelta(seconds=2)
                released.set()
            return plan.dispatch(self.job, body, now)

        def work(task):
            if task["name"] == "long":
                self.assertTrue(released.wait(3))
            return "ref"

        with self.assertRaises(StaleContinuation):
            drive(event, plan, work, parallelism=2)
        self.assertEqual(self.job.value["steps"]["long"]["status"], "done")

    def test_reject_mutable_or_ambiguous_constraint_lists(self):
        for bad in ("arm", ["arm"], ("arm", "arm")):
            with self.assertRaises(ValueError):
                Step("run", requires=bad)
            with self.assertRaises(ValueError):
                Fleet("linux", "x64", 2, 100, 100, bad)
