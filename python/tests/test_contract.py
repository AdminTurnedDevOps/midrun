import http.client
import json
import random
import threading
import time
import urllib.error
import urllib.request

import pytest
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

from midrun_agent import Context, make_server


class Harness:
    def __init__(self, loop):
        self.exporter = InMemorySpanExporter()
        provider = TracerProvider()
        self.server = make_server(
            loop, name="test-agent", system_prompt="original", model="model-a",
            host="127.0.0.1", port=0, tracer_provider=provider,
        )
        provider.add_span_processor(SimpleSpanProcessor(self.exporter))
        self.tracer = provider.get_tracer("test")
        self.base = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def call(self, method, path, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(self.base + path, data=data, method=method)
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                return resp.status, json.loads(resp.read())
        except urllib.error.HTTPError as err:
            return err.code, json.loads(err.read())

    def run(self, stop=2, savepoint="sp-1"):
        return self.call("POST", "/midrun/v1/run",
                         {"input": "do it", "stopAfterStep": stop, "savepointId": savepoint})

    def cont(self, savepoint="sp-1", trial="trial-1", **extra):
        return self.call("POST", "/midrun/v1/continue",
                         {"savepointId": savepoint, "trialId": trial, **extra})

    def wait(self, *states):
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            _, status = self.call("GET", "/midrun/v1/status")
            if status["state"] in states:
                return status
            time.sleep(0.005)
        raise AssertionError(f"never reached {states}: {status}")


@pytest.fixture
def harness():
    made = []

    def build(loop):
        made.append(Harness(loop))
        return made[-1]

    yield build
    for h in made:
        h.server.shutdown()
        h.server.server_close()


def recording_loop(seen, steps=4):
    def loop(ctx: Context) -> str:
        for i in range(1, steps + 1):
            ctx.checkpoint()
            seen.append((i, ctx.system_prompt, ctx.model))
        return "done"
    return loop


def test_pauses_after_exactly_n_steps_then_applies_the_variant(harness):
    seen = []
    h = harness(recording_loop(seen))
    assert h.run(stop=2)[0] == 202
    status = h.wait("paused")
    assert (status["step"], status["savepointId"]) == (2, "sp-1")
    assert [s[0] for s in seen] == [1, 2]

    assert h.cont(systemPrompt="new", model="model-b")[0] == 202
    status = h.wait("completed")
    assert (status["step"], status["trialId"]) == (4, "trial-1")
    assert seen == [(1, "original", "model-a"), (2, "original", "model-a"),
                    (3, "new", "model-b"), (4, "new", "model-b")]


def test_baseline_continue_changes_nothing(harness):
    seen = []
    h = harness(recording_loop(seen))
    h.run(stop=2)
    h.wait("paused")
    h.cont()
    h.wait("completed")
    assert {s[1:] for s in seen} == {("original", "model-a")}


def test_continue_is_refused_without_the_savepoint(harness):
    h = harness(recording_loop([]))
    # A copy restored without memory looks like this: a fresh, idle process.
    assert h.cont()[0] == 409
    h.run(stop=1)
    h.wait("paused")
    assert h.cont(savepoint="other")[0] == 409
    assert h.cont()[0] == 202
    h.wait("completed")
    assert h.cont()[0] == 409


def test_second_run_is_refused(harness):
    h = harness(recording_loop([]))
    h.run(stop=1)
    h.wait("paused")
    assert h.run(stop=1)[0] == 409


@pytest.mark.parametrize("body", [
    {}, {"input": "x", "savepointId": "s"}, {"input": "x", "stopAfterStep": 0, "savepointId": "s"},
    {"input": "x", "stopAfterStep": True, "savepointId": "s"}, {"input": "", "stopAfterStep": 1, "savepointId": "s"},
])
def test_bad_run_requests_are_rejected(harness, body):
    h = harness(recording_loop([]))
    assert h.call("POST", "/midrun/v1/run", body)[0] == 400
    assert h.wait("idle")


def test_agent_that_ends_before_the_savepoint_reports_completed(harness):
    h = harness(recording_loop([], steps=2))
    h.run(stop=5)
    assert h.wait("completed", "paused")["step"] == 2


def test_stopping_after_the_last_step_does_not_pause(harness):
    # There is no next model call, so there is nothing left to branch.
    h = harness(recording_loop([], steps=2))
    h.run(stop=2)
    assert h.wait("completed", "paused")["state"] == "completed"


def test_loop_exception_reports_failed(harness):
    def loop(ctx):
        ctx.checkpoint()
        raise RuntimeError("tool exploded")
    h = harness(loop)
    h.run(stop=3)
    assert "tool exploded" in h.wait("failed")["error"]


def test_spans_after_continue_belong_to_the_trial(harness):
    def loop(ctx):
        for _ in range(2):
            ctx.checkpoint()
            with h.tracer.start_as_current_span("chat"):
                pass
        return "the answer"
    h = harness(loop)
    h.run(stop=1)
    h.wait("paused")
    before = h.exporter.get_finished_spans()
    assert {s.attributes["gen_ai.conversation.id"] for s in before} == {"sp-1"}

    h.cont(trial="trial-9")
    h.wait("completed")
    after = h.exporter.get_finished_spans()[len(before):]
    assert {s.attributes["gen_ai.conversation.id"] for s in after} == {"trial-9"}
    assert len({s.context.trace_id for s in after}) == 1
    assert after[0].context.trace_id != before[0].context.trace_id

    root = next(s for s in after if s.parent is None)
    assert root.attributes["gen_ai.operation.name"] == "invoke_agent"
    assert root.attributes["gen_ai.agent.name"] == "test-agent"
    assert not root.links
    assert json.loads(root.attributes["gen_ai.input.messages"]) == [
        {"role": "user", "parts": [{"type": "text", "content": "do it"}]}]
    assert "the answer" in root.attributes["gen_ai.output.messages"]


def test_status_counts_the_spans_of_the_trial(harness):
    def loop(ctx):
        for _ in range(3):
            ctx.checkpoint()
            with h.tracer.start_as_current_span("chat"):
                pass
        return "done"
    h = harness(loop)
    h.run(stop=1)
    assert h.wait("paused")["spans"] == 2  # one chat and the turn
    h.cont()
    assert h.wait("completed")["spans"] == 3  # two chats and the turn


@pytest.mark.parametrize("path,body", [
    ("run", {"input": "x", "stopAfterStep": 1, "savepointId": "s", "prompt": "p"}),
    ("continue", {"savepointId": "s", "trialId": "t", "system_prompt": "p"}),
])
def test_unknown_fields_are_rejected(harness, path, body):
    # Ignoring one would run the baseline under a variant's name.
    h = harness(recording_loop([]))
    status, reply = h.call("POST", f"/midrun/v1/{path}", body)
    assert status == 400 and "unknown" in reply["error"]


@pytest.mark.parametrize("length", [(10 << 20) + 1, -1])
def test_bad_body_lengths_are_rejected_without_reading(harness, length):
    h = harness(recording_loop([]))
    conn = http.client.HTTPConnection(*h.server.server_address, timeout=2)
    conn.putrequest("POST", "/midrun/v1/run")
    conn.putheader("Content-Length", str(length))
    conn.endheaders()  # no body follows, so reading it would block
    assert conn.getresponse().status == 400
    conn.close()


def test_copies_with_the_same_random_state_get_different_trace_ids(harness):
    ids = []
    state = None
    for trial in ("a", "b"):
        h = harness(recording_loop([], steps=2))
        h.run(stop=1)
        h.wait("paused")
        if state is None:
            state = random.getstate()
        random.setstate(state)  # what restoring one snapshot twice does
        h.cont(trial=trial)
        h.wait("completed")
        ids.append(h.exporter.get_finished_spans()[-1].context.trace_id)
    assert ids[0] != ids[1]
