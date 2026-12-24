"""Lets midrun pause an agent at a step and continue copies of it.

Call ``ctx.checkpoint()`` before every model call and hand the loop to ``serve``:

    def loop(ctx):
        messages = [ctx.input]
        while True:
            ctx.checkpoint()
            reply = call_model(ctx.model, ctx.system_prompt, messages)
            ...
        return answer

    serve(loop, name="my-agent", system_prompt="...", model="...")

Read ``ctx.system_prompt`` and ``ctx.model`` on every step. They change when
midrun continues a copy.
"""

import json
import logging
import random
import threading
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

from opentelemetry import context as otel_context
from opentelemetry import trace
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk.trace import ReadableSpan, Span, SpanProcessor, TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor

__all__ = ["Context", "make_server", "serve"]

log = logging.getLogger(__name__)

FLUSH_TIMEOUT_MS = 30_000


class _Conflict(Exception):
    """The request does not fit the agent's current state."""


class _ConversationID(SpanProcessor):
    """Stamps every span with the current trial, so agentevals can tell copies apart.

    It also counts them. The SDK does not report a failed export, so midrun
    compares this count with the trace that arrived.
    """

    def __init__(self) -> None:
        self.value = ""
        self.ended = 0
        self._lock = threading.Lock()

    def reset(self, value: str) -> None:
        with self._lock:
            self.value, self.ended = value, 0

    def on_start(self, span: Span, parent_context: otel_context.Context | None = None) -> None:
        if self.value:
            span.set_attribute("gen_ai.conversation.id", self.value)

    def on_end(self, span: ReadableSpan) -> None:
        with self._lock:
            if (span.attributes or {}).get("gen_ai.conversation.id") == self.value:
                self.ended += 1


def _message(role: str, text: str) -> str:
    return json.dumps([{"role": role, "parts": [{"type": "text", "content": text}]}])


class Context:
    """What the agent loop sees."""

    def __init__(self, name: str, system_prompt: str, model: str, provider: TracerProvider) -> None:
        self.input = ""
        self.system_prompt = system_prompt
        self.model = model
        self._name = name
        self._provider = provider
        self._conversation = _ConversationID()
        provider.add_span_processor(self._conversation)
        self._tracer = provider.get_tracer("midrun_agent")
        self._span: trace.Span | None = None
        self._token: Any = None
        self._cond = threading.Condition()
        self._state = "idle"
        self._step = 0
        self._checkpoints = 0
        self._stop_after = 0
        self._savepoint_id = ""
        self._trial_id = ""
        self._error = ""

    def checkpoint(self) -> None:
        """Mark the start of a step. Blocks at the save point until midrun continues.

        Call it from the thread that runs the loop, with no request in flight.
        """
        with self._cond:
            self._step = self._checkpoints
            self._checkpoints += 1
            pause = not self._trial_id and self._step == self._stop_after
        if not pause:
            return
        self._end_turn()
        with self._cond:
            self._state = "paused"
            self._cond.wait_for(lambda: self._state == "running")
        self._start_turn()

    def _start(self, loop: Callable[["Context"], str], text: str, stop_after: int, savepoint_id: str) -> None:
        with self._cond:
            if self._state != "idle":
                raise _Conflict(f"agent is {self._state}, not idle")
            self.input = text
            self._stop_after = stop_after
            self._savepoint_id = savepoint_id
            self._conversation.reset(savepoint_id)
            self._state = "running"
        threading.Thread(target=self._work, args=(loop,), daemon=True).start()

    def _continue(self, savepoint_id: str, trial_id: str, system_prompt: str | None, model: str | None) -> None:
        with self._cond:
            if self._state != "paused" or self._savepoint_id != savepoint_id:
                raise _Conflict(f"agent is {self._state} and does not hold save point {savepoint_id!r}")
            # Copies of one snapshot share this state, and the OpenTelemetry SDK
            # draws trace IDs from it.
            random.seed()
            self._trial_id = trial_id
            self._conversation.reset(trial_id)
            if system_prompt is not None:
                self.system_prompt = system_prompt
            if model is not None:
                self.model = model
            self._state = "running"
            self._cond.notify_all()

    def _status(self) -> dict[str, Any]:
        with self._cond:
            return {
                "state": self._state,
                "step": self._step,
                "spans": self._conversation.ended,
                "savepointId": self._savepoint_id,
                "trialId": self._trial_id,
                "error": self._error,
            }

    def _work(self, loop: Callable[["Context"], str]) -> None:
        self._start_turn()
        state, error = "completed", ""
        try:
            answer = loop(self)
            if self._span is not None:
                self._span.set_attribute("gen_ai.output.messages", _message("assistant", str(answer)))
        except Exception as err:  # the loop is user code, so report anything it raises
            log.exception("agent loop failed")
            state, error = "failed", f"{type(err).__name__}: {err}"
            if self._span is not None:
                self._span.set_attribute("error.type", type(err).__name__)
                self._span.set_status(trace.StatusCode.ERROR, error)
        self._end_turn()
        with self._cond:
            self._step = self._checkpoints
            self._state, self._error = state, error

    def _start_turn(self) -> None:
        self._span = self._tracer.start_span(
            f"invoke_agent {self._name}",
            context=otel_context.Context(),  # a new trace, linked to nothing
            attributes={
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": self._name,
                "gen_ai.input.messages": _message("user", self.input),
            },
        )
        self._token = otel_context.attach(trace.set_span_in_context(self._span))

    def _end_turn(self) -> None:
        otel_context.detach(self._token)
        if self._span is not None:
            self._span.end()
        if not self._provider.force_flush(FLUSH_TIMEOUT_MS):
            log.warning("traces were not flushed in time")


def _text(body: dict[str, Any], key: str) -> str:
    value = body.get(key)
    if not isinstance(value, str) or not value:
        raise ValueError(f"{key} must be a non-empty string")
    return value


def _only(body: dict[str, Any], *known: str) -> None:
    """Reject other fields: ignoring one would run the wrong variant."""
    if unknown := sorted(set(body) - set(known)):
        raise ValueError(f"unknown fields: {', '.join(unknown)}")


def _optional_text(body: dict[str, Any], key: str) -> str | None:
    return None if body.get(key) is None else _text(body, key)


_MAX_BODY = 10 << 20


def _provider() -> TracerProvider:
    """Reuse the SDK provider the agent set up, or export over OTLP."""
    current = trace.get_tracer_provider()
    if isinstance(current, TracerProvider):
        return current
    provider = TracerProvider()
    provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
    trace.set_tracer_provider(provider)
    return provider


def make_server(
    loop: Callable[[Context], str],
    *,
    name: str,
    system_prompt: str,
    model: str,
    host: str = "0.0.0.0",
    port: int = 8080,
    tracer_provider: TracerProvider | None = None,
) -> ThreadingHTTPServer:
    """Build the contract server without starting it."""
    ctx = Context(name, system_prompt, model, tracer_provider or _provider())

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            if self.path == "/readyz":
                self._reply(200, {"ok": True})
            elif self.path == "/midrun/v1/status":
                self._reply(200, ctx._status())
            else:
                self._reply(404, {"error": "not found"})

        def do_POST(self) -> None:
            try:
                length = int(self.headers.get("Content-Length", 0))
                if not 0 <= length <= _MAX_BODY:
                    raise ValueError(f"body must be at most {_MAX_BODY} bytes")
                body = json.loads(self.rfile.read(length) or b"{}")
                if not isinstance(body, dict):
                    raise ValueError("body must be a JSON object")
                if self.path == "/midrun/v1/run":
                    _only(body, "input", "stopAfterStep", "savepointId")
                    stop = body.get("stopAfterStep")
                    if type(stop) is not int or stop < 1:
                        raise ValueError("stopAfterStep must be an integer of at least 1")
                    ctx._start(loop, _text(body, "input"), stop, _text(body, "savepointId"))
                elif self.path == "/midrun/v1/continue":
                    _only(body, "savepointId", "trialId", "systemPrompt", "model")
                    ctx._continue(
                        _text(body, "savepointId"),
                        _text(body, "trialId"),
                        _optional_text(body, "systemPrompt"),
                        _optional_text(body, "model"),
                    )
                else:
                    self._reply(404, {"error": "not found"})
                    return
            except _Conflict as err:
                self._reply(409, {"error": str(err)})
            except ValueError as err:
                self._reply(400, {"error": str(err)})
            else:
                self._reply(202, ctx._status())

        def _reply(self, code: int, body: dict[str, Any]) -> None:
            data = json.dumps(body).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def log_message(self, format: str, *args: Any) -> None:
            log.debug(format, *args)

    return ThreadingHTTPServer((host, port), Handler)


def serve(
    loop: Callable[[Context], str], *, name: str, system_prompt: str, model: str, port: int = 8080
) -> None:
    """Serve the midrun contract for ``loop`` until the process ends."""
    make_server(loop, name=name, system_prompt=system_prompt, model=model, port=port).serve_forever()
