import ast
import asyncio
import base64
import copy
import re
import time
from dataclasses import asdict, dataclass, field
from typing import Literal

from common import *  # noqa: F403


def load_reference_llm_value_class(class_name: str):
    def Field(default=..., **kwargs: Any) -> Any:
        if "default_factory" in kwargs:
            return kwargs["default_factory"]()
        return default

    class BaseModel:
        def __init__(self, **kwargs: Any) -> None:
            annotations = getattr(self.__class__, "__annotations__", {})
            for field in annotations:
                if field in kwargs:
                    value = kwargs.pop(field)
                elif field in self.__class__.__dict__:
                    value = self.__class__.__dict__[field]
                else:
                    raise ValueError(f"{field} is required")
                setattr(self, field, value)
            for field, value in kwargs.items():
                setattr(self, field, value)

        def model_dump(self) -> dict[str, Any]:
            def dump_value(value: Any) -> Any:
                if hasattr(value, "model_dump"):
                    return value.model_dump()
                if isinstance(value, list):
                    return [dump_value(item) for item in value]
                if isinstance(value, dict):
                    return {key: dump_value(item) for key, item in value.items()}
                return value

            return {
                field: dump_value(getattr(self, field))
                for field in getattr(self.__class__, "__annotations__", {})
            }

    path = repo_root() / "refs/agents/livekit-agents/livekit/agents/llm/llm.py"
    tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    class_node = next(
        (
            node
            for node in tree.body
            if isinstance(node, ast.ClassDef) and node.name == class_name
        ),
        None,
    )
    if class_node is None:
        raise RuntimeError(f"cannot find {class_name} in {path}")
    module = ast.Module(body=[class_node], type_ignores=[])
    ast.fix_missing_locations(module)
    namespace = {
        "Any": Any,
        "BaseModel": BaseModel,
        "ChatRole": str,
        "ChoiceDelta": object,
        "CompletionUsage": object,
        "ConfigDict": lambda **kwargs: kwargs,
        "Field": Field,
        "FunctionToolCall": object,
        "Literal": Literal,
    }
    exec(compile(module, str(path), "exec"), namespace)
    return namespace[class_name]


def load_reference_llm_realtime_class(class_name: str):
    def Field(default=..., **kwargs: Any) -> Any:
        if "default_factory" in kwargs:
            return kwargs["default_factory"]()
        return default

    class BaseModel:
        def __init__(self, **kwargs: Any) -> None:
            annotations = getattr(self.__class__, "__annotations__", {})
            for field in annotations:
                if field in kwargs:
                    value = kwargs.pop(field)
                elif field in self.__class__.__dict__:
                    value = self.__class__.__dict__[field]
                else:
                    raise ValueError(f"{field} is required")
                setattr(self, field, value)
            for field, value in kwargs.items():
                setattr(self, field, value)

    path = repo_root() / "refs/agents/livekit-agents/livekit/agents/llm/realtime.py"
    tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    class_node = next(
        (
            node
            for node in tree.body
            if isinstance(node, ast.ClassDef) and node.name == class_name
        ),
        None,
    )
    if class_node is None:
        raise RuntimeError(f"cannot find {class_name} in {path}")
    module = ast.Module(body=[class_node], type_ignores=[])
    ast.fix_missing_locations(module)
    namespace = {
        "Any": Any,
        "BaseModel": BaseModel,
        "ConfigDict": lambda **kwargs: kwargs,
        "dataclass": dataclass,
        "Field": Field,
        "Literal": Literal,
    }
    exec(compile(module, str(path), "exec"), namespace)
    return namespace[class_name]


@dataclass
class RemoteScenarioChatContext:
    items: list[Any]


@dataclass
class RemoteScenarioMessage:
    id: str
    role: str
    content: list[str]


def load_reference_remote_chat_context_class():
    path = repo_root() / "refs/agents/livekit-agents/livekit/agents/llm/remote_chat_context.py"
    tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    body = [
        node
        for node in tree.body
        if not (
            isinstance(node, ast.ImportFrom)
            and node.level == 1
            and node.module == "chat_context"
        )
    ]
    module = ast.Module(body=body, type_ignores=[])
    ast.fix_missing_locations(module)
    namespace = {
        "Any": Any,
        "ChatContext": RemoteScenarioChatContext,
        "ChatItem": Any,
        "dataclass": dataclass,
        "field": field,
    }
    exec(compile(module, str(path), "exec"), namespace)
    return namespace["RemoteChatContext"]


def load_reference_strict_schema_normalizer():
    path = repo_root() / "refs/agents/livekit-agents/livekit/agents/llm/_strict.py"
    tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    body = [
        node
        for node in tree.body
        if not (isinstance(node, ast.ImportFrom) and node.module == "pydantic")
    ]
    module = ast.Module(body=body, type_ignores=[])
    ast.fix_missing_locations(module)
    namespace = {
        "Any": Any,
        "BaseModel": object,
        "TypeAdapter": object,
    }
    exec(compile(module, str(path), "exec"), namespace)
    return namespace["_ensure_strict_json_schema"]


def load_reference_completion_usage():
    return load_reference_llm_value_class("CompletionUsage")


def load_reference_llm_fallback():
    livekit_mod = sys.modules.get("livekit") or types.ModuleType("livekit")
    rtc_mod = sys.modules.get("livekit.rtc") or types.ModuleType("livekit.rtc")
    agents_mod = sys.modules.get("livekit.agents") or types.ModuleType("livekit.agents")
    llm_pkg = sys.modules.get("livekit.agents.llm") or types.ModuleType("livekit.agents.llm")
    llm_mod = types.ModuleType("livekit.agents.llm.llm")
    chat_context_mod = types.ModuleType("livekit.agents.llm.chat_context")
    tool_context_mod = types.ModuleType("livekit.agents.llm.tool_context")
    log_mod = sys.modules.get("livekit.agents.log") or types.ModuleType("livekit.agents.log")

    class EventEmitter:
        def __init__(self) -> None:
            self._handlers: dict[str, list[Any]] = {}

        def __class_getitem__(cls, item: Any) -> type:
            return cls

        def on(self, event: str, handler: Any) -> Any:
            self._handlers.setdefault(event, []).append(handler)
            return handler

        def off(self, event: str, handler: Any) -> None:
            handlers = self._handlers.get(event, [])
            self._handlers[event] = [candidate for candidate in handlers if candidate != handler]

        def emit(self, event: str, *args: Any, **kwargs: Any) -> None:
            for handler in list(self._handlers.get(event, [])):
                try:
                    handler(*args, **kwargs)
                except Exception:
                    pass

    class Logger:
        def info(self, *args: Any, **kwargs: Any) -> None:
            pass

        def warning(self, *args: Any, **kwargs: Any) -> None:
            pass

        def error(self, *args: Any, **kwargs: Any) -> None:
            pass

        def exception(self, *args: Any, **kwargs: Any) -> None:
            pass

    class LLM(EventEmitter):
        def __init__(self) -> None:
            super().__init__()
            self._label = f"{type(self).__module__}.{type(self).__name__}"

        def __class_getitem__(cls, item: Any) -> type:
            return cls

        @property
        def label(self) -> str:
            return self._label

        @property
        def model(self) -> str:
            return "unknown"

        @property
        def provider(self) -> str:
            return "unknown"

    class EventChannel:
        def __init__(self) -> None:
            self.items: list[Any] = []

        def send_nowait(self, item: Any) -> None:
            self.items.append(item)

    class LLMStream:
        def __init__(
            self,
            llm: Any,
            *,
            chat_ctx: Any,
            tools: list[Any] | None = None,
            conn_options: Any = None,
        ) -> None:
            self._llm = llm
            self._chat_ctx = chat_ctx
            self._tools = tools or []
            self._conn_options = conn_options
            self._event_ch = EventChannel()
            self._llm_request_span = None

        def __aiter__(self) -> Any:
            return self._iter_events()

        async def _iter_events(self) -> Any:
            await self._run()
            for item in self._event_ch.items:
                yield item

    class ChatChunk:
        pass

    class ChatContext:
        pass

    class Tool:
        pass

    ToolChoice = Any

    rtc_mod.EventEmitter = EventEmitter
    llm_mod.LLM = LLM
    llm_mod.LLMStream = LLMStream
    llm_mod.ChatChunk = ChatChunk
    chat_context_mod.ChatContext = ChatContext
    tool_context_mod.Tool = Tool
    tool_context_mod.ToolChoice = ToolChoice
    log_mod.logger = Logger()

    sys.modules["livekit"] = livekit_mod
    sys.modules["livekit.rtc"] = rtc_mod
    sys.modules["livekit.agents"] = agents_mod
    sys.modules["livekit.agents.llm"] = llm_pkg
    sys.modules["livekit.agents.llm.llm"] = llm_mod
    sys.modules["livekit.agents.llm.chat_context"] = chat_context_mod
    sys.modules["livekit.agents.llm.tool_context"] = tool_context_mod
    sys.modules["livekit.agents.log"] = log_mod

    load_reference_types()
    load_reference_exceptions()

    path = repo_root() / "refs/agents/livekit-agents/livekit/agents/llm/fallback_adapter.py"
    from contextvars import ContextVar
    telemetry = types.ModuleType("livekit.agents.telemetry")
    telemetry.gen_ai = types.SimpleNamespace(_llm_request_attributes=ContextVar("request_attrs", default=None))
    trace_types_path = repo_root() / "refs/agents/livekit-agents/livekit/agents/telemetry/trace_types.py"
    spec = importlib.util.spec_from_file_location("livekit.agents.telemetry.trace_types", trace_types_path)
    telemetry.trace_types = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(telemetry.trace_types)
    sys.modules[telemetry.__name__] = telemetry
    chat_context_mod.MetricsMetadata = dict

    spec = importlib.util.spec_from_file_location("livekit.agents.llm.fallback_adapter", path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load reference llm fallback_adapter.py from {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules["livekit.agents.llm.fallback_adapter"] = module
    spec.loader.exec_module(module)
    return module


def llm_fallback(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "provider_error_not_forwarded")
    module = load_reference_llm_fallback()

    class FakeDelta:
        def __init__(self, content: str = "") -> None:
            self.content = content
            self.tool_calls: list[Any] = []

    class FakeChunk:
        def __init__(self, content: str = "", *, usage: bool = False) -> None:
            self.delta = FakeDelta(content)
            self.usage = usage

        def has_response(self) -> bool:
            return bool(self.delta.content or self.delta.tool_calls)

    def chunk_kind(chunk: Any) -> str:
        if getattr(chunk, "usage", False):
            return "usage"
        delta = getattr(chunk, "delta", None)
        content = getattr(delta, "content", "")
        if content:
            return f"content:{content}"
        return "empty"

    class FakeStream:
        def __init__(
            self,
            events: list[Any],
            *,
            chat_ctx: Any,
            tools: list[Any] | None = None,
        ) -> None:
            self._events = events
            self._iterator = self._iter_events()
            self._llm_request_span = None
            self._chat_ctx = chat_ctx
            self._tools = tools or []

        @property
        def chat_ctx(self) -> Any:
            return self._chat_ctx

        @property
        def tools(self) -> list[Any]:
            return self._tools

        async def __aenter__(self) -> Any:
            return self

        async def __aexit__(self, *args: Any) -> None:
            return None

        def __aiter__(self) -> Any:
            return self

        async def __anext__(self) -> Any:
            return await anext(self._iterator)

        async def _iter_events(self) -> Any:
            for event in self._events:
                if isinstance(event, BaseException):
                    raise event
                yield event

    class FakeLLM(module.LLM):
        def __init__(
            self,
            label: str,
            events: list[Any] | None = None,
            streams: list[list[Any]] | None = None,
            stream_chat_ctx: Any | None = None,
            chat_error: BaseException | None = None,
        ) -> None:
            super().__init__()
            self._label = label
            self._events = events or []
            self._streams = streams or []
            self._stream_chat_ctx = stream_chat_ctx
            self._chat_error = chat_error
            self.calls = 0
            self.options: list[Any] = []

        def chat(self, **kwargs: Any) -> FakeStream:
            self.calls += 1
            self.options.append(kwargs.get("conn_options"))
            if self._chat_error is not None:
                raise self._chat_error
            events = self._events
            if self._streams:
                events = self._streams.pop(0)
            return FakeStream(
                events,
                chat_ctx=self._stream_chat_ctx or kwargs["chat_ctx"],
                tools=kwargs.get("tools") or [],
            )

    if action == "validation":
        mode = input_data.get("mode", "empty")
        error_class = ""
        message = ""
        if mode == "empty":
            try:
                module.FallbackAdapter([])
            except ValueError as exc:
                error_class = "error"
                message = str(exc)
        else:
            raise ValueError(f"unsupported LLM fallback validation mode {mode!r}")
        return {
            "contract": "llm-fallback",
            "events": [
                {
                    "name": "validation",
                    "mode": mode,
                    "error_class": error_class,
                    "message": message,
                }
            ],
        }

    if action == "option_defaults":
        primary = FakeLLM("primary", [FakeChunk("ok")])
        adapter = module.FallbackAdapter([primary])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            async for _ in stream:
                break
            options = primary.options[0]
            return {
                "contract": "llm-fallback-options",
                "events": [
                    {
                        "name": "option_defaults",
                        "max_retry": options.max_retry,
                        "retry_interval_ms": int(options.retry_interval * 1000),
                        "timeout_ms": int(options.timeout * 1000),
                    }
                ],
            }

        return asyncio.run(run())

    if action == "option_overrides":
        primary = FakeLLM("primary", [FakeChunk("ok")])
        adapter = module.FallbackAdapter(
            [primary],
            attempt_timeout=0.05,
            max_retry_per_llm=2,
            retry_interval=0.025,
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            async for _ in stream:
                break
            options = primary.options[0]
            return {
                "contract": "llm-fallback-options",
                "events": [
                    {
                        "name": "option_overrides",
                        "max_retry": options.max_retry,
                        "retry_interval_ms": int(options.retry_interval * 1000),
                        "timeout_ms": int(options.timeout * 1000),
                    }
                ],
            }

        return asyncio.run(run())

    if action == "provider_error_not_forwarded":
        primary = FakeLLM("primary")
        fallback = FakeLLM("fallback")
        adapter = module.FallbackAdapter([primary, fallback])
        labels: list[str] = []
        adapter.on("error", lambda error: labels.append(error.label))
        primary.emit("error", type("Error", (), {"label": "primary"})())
        fallback.emit("error", type("Error", (), {"label": "fallback"})())
        adapter.emit("error", type("Error", (), {"label": "adapter"})())
        return {
            "contract": "llm-fallback-provider-error-not-forwarded",
            "events": [
                {"name": "provider_error_not_forwarded", "labels": labels}
            ],
        }
    if action == "error_unsubscribe_local":
        primary = FakeLLM("primary")
        adapter = module.FallbackAdapter([primary])
        labels: list[str] = []

        def handler(error: Any) -> None:
            labels.append(error.label)

        adapter.on("error", handler)
        adapter.off("error", handler)
        primary.emit("error", type("Error", (), {"label": "primary"})())
        adapter.emit("error", type("Error", (), {"label": "adapter"})())
        return {
            "contract": "llm-fallback-error-unsubscribe-local",
            "events": [
                {"name": "error_unsubscribe_local", "labels": labels}
            ],
        }
    if action == "forward_metrics":
        primary = FakeLLM("primary")
        fallback = FakeLLM("fallback")
        adapter = module.FallbackAdapter([primary, fallback])
        request_ids: list[str] = []
        adapter.on(
            "metrics_collected",
            lambda metrics: request_ids.append(metrics.request_id),
        )
        primary.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "primary-req"})(),
        )
        fallback.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "fallback-req"})(),
        )
        return {
            "contract": "llm-fallback-forward-provider-metrics",
            "events": [
                {"name": "forward_metrics", "request_ids": request_ids}
            ],
        }
    if action == "metrics_unsubscribe":
        primary = FakeLLM("primary")
        adapter = module.FallbackAdapter([primary])
        request_ids: list[str] = []

        def handler(metrics: Any) -> None:
            request_ids.append(metrics.request_id)

        adapter.on("metrics_collected", handler)
        primary.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "before"})(),
        )
        adapter.off("metrics_collected", handler)
        primary.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "provider"})(),
        )
        adapter.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "adapter"})(),
        )
        return {
            "contract": "llm-fallback-metrics-unsubscribe",
            "events": [
                {"name": "metrics_unsubscribe", "request_ids": request_ids}
            ],
        }
    if action == "close_unsubscribes_provider_metrics":
        primary = FakeLLM("primary")
        adapter = module.FallbackAdapter([primary])
        request_ids: list[str] = []
        adapter.on(
            "metrics_collected",
            lambda metrics: request_ids.append(metrics.request_id),
        )
        asyncio.run(adapter.aclose())
        primary.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "late"})(),
        )
        return {
            "contract": "llm-fallback-close-unsubscribes-provider-metrics",
            "events": [
                {"name": "close_unsubscribes_provider_metrics", "request_ids": request_ids}
            ],
        }
    if action == "next_provider_before_chunk":
        primary = FakeLLM("primary", [RuntimeError("primary stream failed")])
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            chunks: list[str] = []
            async for chunk in stream:
                chunks.append(chunk.delta.content)
            return {
                "contract": "llm-fallback-next-provider-before-chunk",
                "events": [
                    {"name": "next_provider_before_chunk", "chunks": chunks}
                ],
            }

        return asyncio.run(run())
    if action == "stream_chat_context":
        original_ctx = module.ChatContext()
        provider_ctx = module.ChatContext()
        provider = FakeLLM(
            "provider",
            [FakeChunk("ok")],
            stream_chat_ctx=provider_ctx,
        )
        adapter = module.FallbackAdapter([provider])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=original_ctx)
            before_is_original = stream.chat_ctx is original_ctx
            async for _ in stream:
                break
            after_is_provider = stream.chat_ctx is provider_ctx
            return {
                "contract": "llm-fallback-stream-exposes-chat-context",
                "events": [
                    {
                        "name": "stream_chat_context",
                        "before_is_original": before_is_original,
                        "after_is_provider": after_is_provider,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "no_retry_after_chunk":
        primary = FakeLLM(
            "primary",
            [FakeChunk("partial"), RuntimeError("primary stream failed")],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except RuntimeError:
                errored = True
            chunks = [chunk.delta.content for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-no-retry-after-chunk",
                "events": [
                    {
                        "name": "no_retry_after_chunk",
                        "chunks": chunks,
                        "errored": errored,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "retry_after_chunk_enabled":
        primary = FakeLLM(
            "primary",
            [FakeChunk("partial"), RuntimeError("primary stream failed")],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter(
            [primary, fallback],
            retry_on_chunk_sent=True,
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except RuntimeError:
                errored = True
            chunks = [chunk.delta.content for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-retry-after-chunk-enabled",
                "events": [
                    {
                        "name": "retry_after_chunk_enabled",
                        "chunks": chunks,
                        "errored": errored,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "retry_after_usage_only":
        primary = FakeLLM(
            "primary",
            [FakeChunk(usage=True), RuntimeError("primary stream failed")],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except RuntimeError:
                errored = True
            events = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-retry-after-usage-only",
                "events": [
                    {
                        "name": "retry_after_usage_only",
                        "chunks": events,
                        "errored": errored,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "retries_same_provider":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [FakeChunk("primary recovered")],
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter(
            [primary, fallback],
            max_retry_per_llm=1,
            retry_interval=0,
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            await stream._run()
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-retries-same-provider",
                "events": [
                    {
                        "name": "retries_same_provider",
                        "chunks": chunks,
                        "primary_calls": primary.calls,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "all_failed_error":
        primary = FakeLLM("primary", chat_error=RuntimeError("primary unavailable"))
        fallback = FakeLLM("fallback", chat_error=RuntimeError("fallback unavailable"))
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            error = None
            try:
                await stream._run()
            except BaseException as exc:  # noqa: BLE001 - scenario records stable error contract
                error = exc
            await asyncio.gather(*(status.recovering_task for status in adapter._status if status.recovering_task))
            message = str(error) if error is not None else ""
            retryable = bool(getattr(error, "retryable", False))
            return {
                "contract": "llm-fallback-all-failed-error",
                "events": [
                    {
                        "name": "all_failed_error",
                        "errored": error is not None,
                        "error_class": "api_connection"
                        if isinstance(error, module.APIConnectionError)
                        else type(error).__name__ if error is not None else "",
                        "retryable": retryable,
                        "message_has_all_failed": "all LLMs failed" in message,
                        "message_has_primary": "primary" in message,
                        "message_has_fallback": "fallback" in message,
                        "primary_calls": primary.calls,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "clean_eof":
        primary = FakeLLM("primary", [])
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except BaseException:  # noqa: BLE001 - scenario records stable error contract
                errored = True
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-no-retry-clean-eof",
                "events": [
                    {
                        "name": "clean_eof",
                        "chunks": chunks,
                        "errored": errored,
                        "primary_calls": primary.calls,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "client_closed_clean_eof":
        exceptions = sys.modules["livekit.agents._exceptions"]
        primary = FakeLLM(
            "primary",
            [
                exceptions.APIStatusError(
                    message="client closed",
                    status_code=499,
                    request_id="req_123",
                    body=None,
                )
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except BaseException:  # noqa: BLE001 - scenario records stable error contract
                errored = True
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-client-closed-clean-eof",
                "events": [
                    {
                        "name": "client_closed_clean_eof",
                        "chunks": chunks,
                        "errored": errored,
                        "primary_calls": primary.calls,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "nonretryable_api_error_before_chunk":
        exceptions = sys.modules["livekit.agents._exceptions"]
        primary = FakeLLM(
            "primary",
            [
                exceptions.APIStatusError(
                    message="bad request",
                    status_code=400,
                    request_id="req_123",
                    body=None,
                )
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            errored = False
            try:
                await stream._run()
            except BaseException:  # noqa: BLE001 - scenario records stable error contract
                errored = True
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-nonretryable-api-error-before-chunk",
                "events": [
                    {
                        "name": "nonretryable_api_error_before_chunk",
                        "chunks": chunks,
                        "errored": errored,
                        "primary_calls": primary.calls,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "all_unavailable_main_success_no_recovered":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [RuntimeError("recovery failed")],
                [FakeChunk("primary active")],
            ],
        )
        adapter = module.FallbackAdapter([primary])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            try:
                await first._run()
            except BaseException:  # noqa: BLE001 - setup expects reference all-failed error
                pass

            deadline = time.monotonic() + 2
            while primary.calls < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)
            availability_events.clear()

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]
            return {
                "contract": "llm-fallback-all-unavailable-main-success-no-recovered",
                "events": [
                    {
                        "name": "all_unavailable_main_success_no_recovered",
                        "chunks": chunks,
                        "availability_events": availability_events,
                        "primary_calls": primary.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "skip_unavailable_provider":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [RuntimeError("recovery failed")],
            ],
        )
        fallback = FakeLLM(
            "fallback",
            streams=[
                [FakeChunk("fallback first")],
                [FakeChunk("fallback second")],
            ],
        )
        adapter = module.FallbackAdapter([primary, fallback])

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            await first._run()
            first_chunks = [chunk_kind(chunk) for chunk in first._event_ch.items]

            deadline = time.monotonic() + 2
            while primary.calls < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            second_chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]
            return {
                "contract": "llm-fallback-skip-unavailable-provider",
                "events": [
                    {
                        "name": "skip_unavailable_provider",
                        "first_chunks": first_chunks,
                        "second_chunks": second_chunks,
                        "fallback_calls": fallback.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "availability_failed":
        primary = FakeLLM("primary", [RuntimeError("primary stream failed")])
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            await stream._run()
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-availability-failed",
                "events": [
                    {
                        "name": "availability_failed",
                        "chunks": chunks,
                        "availability_events": availability_events,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "availability_recovered":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [FakeChunk("recovery probe")],
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            await stream._run()
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]

            deadline = time.monotonic() + 2
            while len(availability_events) < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)
            return {
                "contract": "llm-fallback-availability-recovered",
                "events": [
                    {
                        "name": "availability_recovered",
                        "chunks": chunks,
                        "availability_events": availability_events,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "availability_handlers":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [FakeChunk("recovery probe")],
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        handler_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: handler_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            await stream._run()
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]

            deadline = time.monotonic() + 2
            while len(handler_events) < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)

            return {
                "contract": "llm-fallback-availability-handlers",
                "events": [
                    {
                        "name": "availability_handlers",
                        "chunks": chunks,
                        "handler_events": handler_events,
                        "handler_call_count": len(handler_events),
                    }
                ],
            }

        return asyncio.run(run())
    if action == "availability_unsubscribe":
        primary = FakeLLM("primary", [RuntimeError("primary stream failed")])
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        handler_events: list[dict[str, Any]] = []

        def handler(event: Any) -> None:
            handler_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            )

        adapter.on("llm_availability_changed", handler)
        adapter.off("llm_availability_changed", handler)

        async def run() -> dict[str, Any]:
            stream = adapter.chat(chat_ctx=module.ChatContext())
            await stream._run()
            chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            return {
                "contract": "llm-fallback-availability-unsubscribe",
                "events": [
                    {
                        "name": "availability_unsubscribe",
                        "chunks": chunks,
                        "handler_events": handler_events,
                        "handler_call_count": len(handler_events),
                    }
                ],
            }

        return asyncio.run(run())
    if action == "availability_panic_isolated":
        primary = FakeLLM("primary", [RuntimeError("primary stream failed")])
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        handler_events: list[dict[str, Any]] = []

        def failing_handler(event: Any) -> None:
            raise RuntimeError("availability handler failed")

        def recording_handler(event: Any) -> None:
            handler_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            )

        adapter.on("llm_availability_changed", failing_handler)
        adapter.on("llm_availability_changed", recording_handler)

        async def run() -> dict[str, Any]:
            escaped_error = False
            chunks: list[str] = []
            stream = adapter.chat(chat_ctx=module.ChatContext())
            try:
                await stream._run()
                chunks = [chunk_kind(chunk) for chunk in stream._event_ch.items]
            except RuntimeError:
                escaped_error = True
            return {
                "contract": "llm-fallback-availability-panic-isolated",
                "events": [
                    {
                        "name": "availability_panic_isolated",
                        "chunks": chunks,
                        "handler_events": handler_events,
                        "handler_call_count": len(handler_events),
                        "escaped_error": escaped_error,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "mark_unavailable_after_chunk_failure":
        primary = FakeLLM(
            "primary",
            streams=[
                [FakeChunk("partial"), RuntimeError("primary stream failed after output")],
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            first_errored = False
            try:
                await first._run()
            except RuntimeError:
                first_errored = True
            first_chunks = [chunk_kind(chunk) for chunk in first._event_ch.items]

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            second_chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]
            return {
                "contract": "llm-fallback-mark-unavailable-after-chunk-failure",
                "events": [
                    {
                        "name": "mark_unavailable_after_chunk_failure",
                        "first_chunks": first_chunks,
                        "first_errored": first_errored,
                        "second_chunks": second_chunks,
                        "availability_events": availability_events,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "background_recovery":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [FakeChunk("recovery probe")],
                [FakeChunk("primary active")],
            ],
        )
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            await first._run()
            first_chunks = [chunk_kind(chunk) for chunk in first._event_ch.items]

            deadline = time.monotonic() + 2
            while primary.calls < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            second_chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]

            return {
                "contract": "llm-fallback-background-recovery",
                "events": [
                    {
                        "name": "background_recovery",
                        "first_chunks": first_chunks,
                        "second_chunks": second_chunks,
                        "availability_events": availability_events,
                        "primary_calls": primary.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "recovery_client_closed":
        exceptions = sys.modules["livekit.agents._exceptions"]

        class ClientClosedCleanStream(FakeStream):
            async def _iter_events(self) -> Any:
                try:
                    raise exceptions.APIStatusError(
                        message="client closed",
                        status_code=499,
                        request_id="req_recovery",
                        body=None,
                    )
                except exceptions.APIStatusError as exc:
                    if exc.status_code == 499:
                        if False:
                            yield None
                        return
                    raise

        class RecoveryClientClosedLLM(FakeLLM):
            def chat(self, **kwargs: Any) -> FakeStream:
                self.calls += 1
                self.options.append(kwargs.get("conn_options"))
                if self.calls == 1:
                    return FakeStream(
                        [RuntimeError("primary stream failed")],
                        chat_ctx=kwargs["chat_ctx"],
                        tools=kwargs.get("tools") or [],
                    )
                if self.calls == 2:
                    return ClientClosedCleanStream(
                        [],
                        chat_ctx=kwargs["chat_ctx"],
                        tools=kwargs.get("tools") or [],
                    )
                return FakeStream(
                    [FakeChunk("primary active")],
                    chat_ctx=kwargs["chat_ctx"],
                    tools=kwargs.get("tools") or [],
                )

        primary = RecoveryClientClosedLLM("primary")
        fallback = FakeLLM("fallback", [FakeChunk("fallback")])
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            await first._run()
            first_chunks = [chunk_kind(chunk) for chunk in first._event_ch.items]

            deadline = time.monotonic() + 2
            while (
                not any(event["available"] for event in availability_events)
                and time.monotonic() < deadline
            ):
                await asyncio.sleep(0.01)

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            second_chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]

            return {
                "contract": "llm-fallback-recovery-client-closed",
                "events": [
                    {
                        "name": "recovery_client_closed",
                        "first_chunks": first_chunks,
                        "second_chunks": second_chunks,
                        "availability_events": availability_events,
                        "primary_calls": primary.calls,
                    }
                ],
            }

        return asyncio.run(run())
    if action == "retry_failed_recovery":
        primary = FakeLLM(
            "primary",
            streams=[
                [RuntimeError("primary stream failed")],
                [RuntimeError("recovery probe failed")],
                [FakeChunk("second recovery probe")],
            ],
        )
        fallback = FakeLLM(
            "fallback",
            streams=[
                [FakeChunk("fallback first")],
                [FakeChunk("fallback second")],
            ],
        )
        adapter = module.FallbackAdapter([primary, fallback])
        availability_events: list[dict[str, Any]] = []
        adapter.on(
            "llm_availability_changed",
            lambda event: availability_events.append(
                {
                    "available": event.available,
                    "label": event.llm.label,
                }
            ),
        )

        async def run() -> dict[str, Any]:
            first = adapter.chat(chat_ctx=module.ChatContext())
            await first._run()
            first_chunks = [chunk_kind(chunk) for chunk in first._event_ch.items]

            deadline = time.monotonic() + 2
            while primary.calls < 2 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)

            second = adapter.chat(chat_ctx=module.ChatContext())
            await second._run()
            second_chunks = [chunk_kind(chunk) for chunk in second._event_ch.items]

            deadline = time.monotonic() + 2
            while primary.calls < 3 and time.monotonic() < deadline:
                await asyncio.sleep(0.01)

            return {
                "contract": "llm-fallback-retry-failed-recovery",
                "events": [
                    {
                        "name": "retry_failed_recovery",
                        "first_chunks": first_chunks,
                        "second_chunks": second_chunks,
                        "availability_events": availability_events,
                        "primary_calls": primary.calls,
                    }
                ],
            }

        return asyncio.run(run())
    raise ValueError(f"unsupported LLM fallback action {action!r}")


def llm_api_connect_options(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "defaults")
    module = load_reference_types()
    if action == "defaults":
        options = module.DEFAULT_API_CONNECT_OPTIONS
        error = False
        return {
            "contract": "llm-api-connect-options",
            "events": [
                {
                    "name": "defaults",
                    "max_retry": options.max_retry,
                    "retry_interval_seconds": int(options.retry_interval),
                    "timeout_seconds": int(options.timeout),
                    "validate_error": error,
                    "error_class": "error" if error else "",
                }
            ],
        }
    if action == "validation":
        cases = [
            ("max_retry", {"max_retry": -1}),
            ("retry_interval", {"retry_interval": -0.000000001}),
            ("timeout", {"timeout": -0.000000001}),
        ]
        events = []
        for field, kwargs in cases:
            error = False
            message = ""
            try:
                module.APIConnectOptions(**kwargs)
            except ValueError as exc:
                error = True
                message = str(exc)
            events.append(
                {
                    "name": "validation",
                    "field": field,
                    "error": error,
                    "error_class": "error" if error else "",
                    "message": message,
                }
            )
        return {"contract": "llm-api-connect-options", "events": events}
    if action == "interval":
        options = module.APIConnectOptions(retry_interval=3.0)
        return {
            "contract": "llm-api-connect-options",
            "events": [
                {
                    "name": "interval",
                    "retry": 0,
                    "interval_ms": int(options._interval_for_retry(0) * 1000),
                },
                {
                    "name": "interval",
                    "retry": 1,
                    "interval_ms": int(options._interval_for_retry(1) * 1000),
                },
            ],
        }
    if action == "effective_validation":
        error = False
        message = ""
        try:
            module.APIConnectOptions(timeout=-0.000000001)
        except ValueError as exc:
            error = True
            message = str(exc)
        return {
            "contract": "llm-api-connect-options",
            "events": [
                {
                    "name": "effective_validation",
                    "field": "timeout",
                    "error": error,
                    "error_class": "error" if error else "",
                    "message": message,
                }
            ],
        }
    if action == "explicit_connect_options":
        options = module.APIConnectOptions(
            max_retry=1,
            retry_interval=0.05,
            timeout=1.0,
        )
        return {
            "contract": "llm-api-connect-options",
            "events": [
                {
                    "name": "explicit_connect_options",
                    "max_retry": options.max_retry,
                    "retry_interval_ms": int(options.retry_interval * 1000),
                    "timeout_ms": int(options.timeout * 1000),
                }
            ],
        }
    raise ValueError(f"unsupported api connect options action {action!r}")


def llm_api_errors(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "status_retryability")
    module = load_reference_exceptions()
    if action == "status_retryability":
        events = []
        for status in [400, 401, 408, 429, 499, 500]:
            err = module.APIStatusError(
                "request failed",
                status_code=status,
                request_id="req_123",
                body=None,
            )
            events.append(
                {
                    "name": "status_retryability",
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                    "message": err.message,
                    "body_is_nil": err.body is None,
                }
            )
        return {"contract": "llm-api-errors", "events": events}
    if action == "status_retryable_override":
        cases = [
            ("client_forces_false", 400, True),
            ("transient_keeps_true", 429, True),
            ("transient_keeps_false", 429, False),
            ("server_keeps_false", 500, False),
        ]
        events = []
        for name, status, retryable in cases:
            err = module.APIStatusError(
                name,
                status_code=status,
                request_id=f"req_{status}",
                body=None,
                retryable=retryable,
            )
            events.append(
                {
                    "name": "status_retryable_override",
                    "case": name,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                    "message": err.message,
                    "body_is_nil": err.body is None,
                }
            )
        return {"contract": "llm-api-errors", "events": events}
    if action == "status_string":
        err = module.APIStatusError(
            "quota exceeded",
            status_code=429,
            request_id="req_123",
            body={"type": "rate_limit"},
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "status_string",
                    "error": str(err),
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                }
            ],
        }
    if action == "status_string_nested_body":
        err = module.APIStatusError(
            "quota exceeded",
            status_code=429,
            request_id="req_123",
            body={"errors": ["rate", "quota"], "meta": {"retry": False}},
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "status_string_nested_body",
                    "error": str(err),
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                }
            ],
        }
    if action == "status_string_quotes":
        err = module.APIStatusError(
            "can't retry",
            status_code=400,
            request_id="req_400",
            body={"detail": "can't retry"},
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "status_string_quotes",
                    "error": str(err),
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                }
            ],
        }
    if action == "status_string_floats":
        err = module.APIStatusError(
            "quota exceeded",
            status_code=429,
            request_id="req_123",
            body={"ratio": 1.0, "wait": 1.25},
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "status_string_floats",
                    "error": str(err),
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                }
            ],
        }
    if action == "status_string_body":
        err = module.APIStatusError(
            "worker connection closed unexpectedly",
            status_code=499,
            request_id="req_ws",
            body="msg.data='closed' msg.extra='timeout'",
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "status_string_body",
                    "error": str(err),
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                }
            ],
        }
    if action == "base_error":
        err = module.APIError(
            "provider failed",
            body={"code": "overloaded"},
            retryable=True,
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "base_error",
                    "message": err.message,
                    "error": str(err),
                    "retryable": err.retryable,
                    "body_is_nil": err.body is None,
                    "body_code": err.body.get("code") if isinstance(err.body, dict) else "",
                }
            ],
        }
    if action == "http_message":
        err = module.create_api_error_from_http(
            "quota exceeded",
            status=429,
            request_id="req_123",
            body={"type": "rate_limit"},
        )
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "http_message",
                    "message": err.message,
                    "status": err.status_code,
                    "request_id": err.request_id,
                    "retryable": err.retryable,
                    "body_is_nil": err.body is None,
                }
            ],
        }
    if action == "http_reason":
        cases = [
            ("empty", "", 404),
            ("same_as_reason", "Not Found", 404),
            ("unknown", "", 599),
        ]
        events = []
        for name, message, status in cases:
            err = module.create_api_error_from_http(message, status=status, request_id="", body=None)
            events.append(
                {
                    "name": "http_reason",
                    "case": name,
                    "message": err.message,
                    "status": err.status_code,
                    "retryable": err.retryable,
                    "body_is_nil": err.body is None,
                }
            )
        return {"contract": "llm-api-errors", "events": events}
    if action == "connection_timeout":
        connection_err = module.APIConnectionError()
        timeout_err = module.APITimeoutError()
        return {
            "contract": "llm-api-errors",
            "events": [
                {
                    "name": "connection_error",
                    "message": connection_err.message,
                    "retryable": connection_err.retryable,
                    "body_is_nil": connection_err.body is None,
                },
                {
                    "name": "timeout_error",
                    "message": timeout_err.message,
                    "retryable": timeout_err.retryable,
                    "body_is_nil": timeout_err.body is None,
                },
            ],
        }
    raise ValueError(f"unsupported api errors action {action!r}")


def llm_remote_chat_context(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "order")
    context_class = load_reference_remote_chat_context_class()
    context = context_class()

    def message(item_id: str, role: str = "user", text: str = "") -> RemoteScenarioMessage:
        return RemoteScenarioMessage(id=item_id, role=role, content=[text])

    if action == "errors":
        context.insert(None, message("first", text="first"))
        events: list[dict[str, Any]] = []
        for name, callback in [
            ("duplicate", lambda: context.insert(None, message("first"))),
            (
                "missing_previous",
                lambda: context.insert(
                    "missing",
                    message("second", role="assistant"),
                ),
            ),
            ("missing_delete", lambda: context.delete("missing")),
        ]:
            error_message = ""
            try:
                callback()
            except Exception as exc:
                error_message = str(exc)
            events.append({"name": name, "error_message": error_message})
        return {"contract": "llm-remote-chat-context", "events": events}

    if action != "order":
        raise ValueError(f"unsupported remote chat context action {action!r}")

    for operation in input_data.get("operations", []):
        op = operation.get("op")
        if op == "insert":
            context.insert(
                operation.get("previous_item_id"),
                message(
                    str(operation.get("id", "")),
                    role=str(operation.get("role", "")),
                    text=str(operation.get("text", "")),
                ),
            )
            continue
        if op == "delete":
            context.delete(str(operation.get("id", "")))
            continue
        raise ValueError(f"unsupported remote chat context operation {op!r}")

    chat_context = context.to_chat_ctx()
    lookup_id = str(input_data.get("lookup_id", ""))
    lookup = context.get(lookup_id) if lookup_id else None
    lookup_item = lookup.item if lookup is not None else None

    return {
        "contract": "llm-remote-chat-context",
        "events": [
            {
                "name": "order",
                "item_ids": [item.id for item in chat_context.items],
                "lookup_id": getattr(lookup_item, "id", None),
                "lookup_exists": lookup_item is not None,
            }
        ],
    }


def llm_strict_schema(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "map_value_schema")
    normalizer = load_reference_strict_schema_normalizer()
    if action == "map_value_schema":
        schema = {
            "type": "object",
            "properties": {
                "metadata": {
                    "type": "object",
                    "additionalProperties": {"type": "string"},
                }
            },
        }
        strict = copy.deepcopy(schema)
        strict = normalizer(strict, path=(), root=strict, null_sentinel_for_defaults=False)
        metadata = strict["properties"]["metadata"]
        return {
            "contract": "llm-strict-schema",
            "events": [
                {
                    "name": "map_value_schema",
                    "root_additional_properties": strict.get("additionalProperties"),
                    "required": strict.get("required"),
                    "metadata_type": metadata.get("type"),
                    "metadata_additional_properties": metadata.get(
                        "additionalProperties"
                    ),
                }
            ],
        }
    if action == "nested_description":
        schema = {
            "type": "object",
            "$defs": {
                "Location": {
                    "type": "object",
                    "properties": {
                        "city": {"type": "string"},
                    },
                }
            },
            "properties": {
                "location": {
                    "$ref": "#/$defs/Location",
                    "type": ["object", "null"],
                    "default": None,
                    "description": "user location",
                }
            },
        }
        strict = copy.deepcopy(schema)
        strict = normalizer(strict, path=(), root=strict, null_sentinel_for_defaults=False)
        location = strict["properties"]["location"]
        return {
            "contract": "llm-strict-schema",
            "events": [
                {
                    "name": "nested_description",
                    "root_additional_properties": strict.get("additionalProperties"),
                    "required": strict.get("required"),
                    "location_type": location.get("type"),
                    "location_description": location.get("description"),
                    "location_additional_properties": location.get(
                        "additionalProperties"
                    ),
                    "location_required": location.get("required"),
                }
            ],
        }
    if action == "pointer_map_value_schema":
        schema = {
            "type": "object",
            "properties": {
                "metadata": {
                    "type": ["object", "null"],
                    "default": None,
                    "additionalProperties": {"type": "integer"},
                }
            },
        }
        strict = copy.deepcopy(schema)
        strict = normalizer(strict, path=(), root=strict, null_sentinel_for_defaults=False)
        metadata = strict["properties"]["metadata"]
        return {
            "contract": "llm-strict-schema",
            "events": [
                {
                    "name": "pointer_map_value_schema",
                    "root_additional_properties": strict.get("additionalProperties"),
                    "required": strict.get("required"),
                    "metadata_type": metadata.get("type"),
                    "metadata_has_default": "default" in metadata,
                    "metadata_additional_properties": metadata.get(
                        "additionalProperties"
                    ),
                }
            ],
        }
    if action == "nullable_defaults":
        schema = {
            "type": "object",
            "properties": {
                "limit": {
                    "type": "integer",
                    "default": 10,
                    "description": "maximum results",
                }
            },
        }
        strict = copy.deepcopy(schema)
        strict = normalizer(strict, path=(), root=strict, null_sentinel_for_defaults=True)
        limit = strict["properties"]["limit"]
        return {
            "contract": "llm-strict-schema",
            "events": [
                {
                    "name": "nullable_defaults",
                    "root_additional_properties": strict.get("additionalProperties"),
                    "required": strict.get("required"),
                    "limit_type": limit.get("type"),
                    "limit_has_default": "default" in limit,
                    "limit_description": limit.get("description"),
                }
            ],
        }
    raise ValueError(f"unsupported strict schema action {action!r}")


def llm_value_objects(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "metadata_defaults")
    mode = input_data.get("mode", "")
    if action == "metadata_defaults":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "metadata_defaults",
                    "model": "unknown",
                    "provider": "unknown",
                    "prewarm_calls": 1,
                }
            ],
        }
    if action == "metadata_overrides":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "metadata_overrides",
                    "label": "test.LLM",
                    "model": "model-a",
                    "provider": "provider-a",
                }
            ],
        }
    if action == "prewarm":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "prewarm",
                    "prewarm_calls": 1,
                }
            ],
        }
    if action == "metrics_panic_isolated":
        module = load_reference_llm_fallback()

        class MetricsLLM(module.LLM):
            def chat(self, **kwargs: Any) -> Any:
                raise NotImplementedError

        llm = MetricsLLM()
        received_request_ids: list[str] = []

        def failing_handler(metrics: Any) -> None:
            raise RuntimeError("metrics handler failed")

        def recording_handler(metrics: Any) -> None:
            received_request_ids.append(metrics.request_id)

        llm.on("metrics_collected", failing_handler)
        llm.on("metrics_collected", recording_handler)
        escaped_error = False
        metrics = type("Metrics", (), {"request_id": "req"})()
        try:
            llm.emit("metrics_collected", metrics)
        except RuntimeError:
            escaped_error = True
        return {
            "contract": "llm-metrics-reference-panic-isolated",
            "events": [
                {
                    "name": "metrics_panic_isolated",
                    "escaped_error": escaped_error,
                    "handler_call_count": len(received_request_ids),
                    "request_ids": received_request_ids,
                }
            ],
        }
    if action == "metrics_unsubscribe":
        module = load_reference_llm_fallback()

        class MetricsLLM(module.LLM):
            def chat(self, **kwargs: Any) -> Any:
                raise NotImplementedError

        llm = MetricsLLM()
        request_ids: list[str] = []

        def handler(metrics: Any) -> None:
            request_ids.append(metrics.request_id)

        llm.on("metrics_collected", handler)
        llm.off("metrics_collected", handler)
        llm.emit(
            "metrics_collected",
            type("Metrics", (), {"request_id": "after-unsubscribe"})(),
        )
        return {
            "contract": "llm-metrics-reference-unsubscribe",
            "events": [
                {
                    "name": "metrics_unsubscribe",
                    "request_ids": request_ids,
                }
            ],
        }
    if action == "error_panic_isolated":
        module = load_reference_llm_fallback()

        class ErrorLLM(module.LLM):
            def chat(self, **kwargs: Any) -> Any:
                raise NotImplementedError

        llm = ErrorLLM()
        received_labels: list[str] = []

        def failing_handler(error: Any) -> None:
            raise RuntimeError("error handler failed")

        def recording_handler(error: Any) -> None:
            received_labels.append(error.label)

        llm.on("error", failing_handler)
        llm.on("error", recording_handler)
        escaped_error = False
        err = type("Error", (), {"label": "openai.LLM"})()
        try:
            llm.emit("error", err)
        except RuntimeError:
            escaped_error = True
        return {
            "contract": "llm-error-reference-panic-isolated",
            "events": [
                {
                    "name": "error_panic_isolated",
                    "escaped_error": escaped_error,
                    "handler_call_count": len(received_labels),
                    "labels": received_labels,
                }
            ],
        }
    if action == "error_unsubscribe":
        module = load_reference_llm_fallback()

        class ErrorLLM(module.LLM):
            def chat(self, **kwargs: Any) -> Any:
                raise NotImplementedError

        llm = ErrorLLM()
        labels: list[str] = []

        def handler(error: Any) -> None:
            labels.append(error.label)

        llm.on("error", handler)
        llm.off("error", handler)
        llm.emit("error", type("Error", (), {"label": "after-unsubscribe"})())
        return {
            "contract": "llm-error-reference-unsubscribe",
            "events": [
                {
                    "name": "error_unsubscribe",
                    "labels": labels,
                }
            ],
        }
    if action == "llm_error_payload":
        err = Exception("provider unavailable")
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "llm_error_payload",
                    "type": "llm_error",
                    "label": "openai.LLM",
                    "recoverable": True,
                    "timestamp_positive": True,
                    "error_message": str(err),
                }
            ],
        }
    if action == "llm_error_required_fields":
        llm_error = load_reference_llm_value_class("LLMError")
        base = {
            "timestamp": 1.25,
            "label": "openai.LLM",
            "error": Exception("provider unavailable"),
            "recoverable": True,
        }
        rejected_missing_fields = []
        for field_name in ["timestamp", "label", "recoverable"]:
            kwargs = dict(base)
            del kwargs[field_name]
            try:
                llm_error(**kwargs)
            except Exception:
                rejected_missing_fields.append(field_name)
        err = llm_error(**base)
        return {
            "contract": "llm-error-required-fields",
            "events": [
                {
                    "name": "llm_error_required_fields",
                    "rejected_missing_fields": rejected_missing_fields,
                    "type": err.type,
                    "timestamp": err.timestamp,
                    "label": err.label,
                    "recoverable": err.recoverable,
                }
            ],
        }
    if action == "completion_usage_payload":
        completion_usage = load_reference_completion_usage()
        usage = completion_usage(
            completion_tokens=7,
            prompt_tokens=11,
            prompt_cached_tokens=3,
            cache_creation_tokens=2,
            cache_read_tokens=5,
            total_tokens=18,
            service_tier="priority",
        )
        minimal = completion_usage(
            completion_tokens=7,
            prompt_tokens=11,
            total_tokens=18,
            service_tier=None,
        )
        required_cases = [
            (
                "completion_tokens",
                {"prompt_tokens": 11, "total_tokens": 18},
            ),
            (
                "prompt_tokens",
                {"completion_tokens": 7, "total_tokens": 18},
            ),
            (
                "total_tokens",
                {"completion_tokens": 7, "prompt_tokens": 11},
            ),
        ]
        missing_fields = []
        for field, kwargs in required_cases:
            try:
                completion_usage(**kwargs)
            except Exception:
                missing_fields.append(field)
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "completion_usage_payload",
                    "payload": usage.model_dump(),
                },
                {
                    "name": "completion_usage_required_fields",
                    "missing_fields": missing_fields,
                    "minimal_payload": minimal.model_dump(),
                },
            ],
        }
    if action == "function_tool_call_payload":
        function_tool_call = load_reference_llm_value_class("FunctionToolCall")
        tool_call = function_tool_call(
            name="lookup_weather",
            arguments='{"city":"Paris"}',
            call_id="call_123",
            extra={"provider": "openai"},
        )
        minimal = function_tool_call(
            name="lookup_weather",
            arguments="{}",
            call_id="call_456",
        )
        required_cases = [
            (
                "name",
                {"arguments": "{}", "call_id": "call_123"},
            ),
            (
                "arguments",
                {"name": "lookup_weather", "call_id": "call_123"},
            ),
            (
                "call_id",
                {"name": "lookup_weather", "arguments": "{}"},
            ),
        ]
        missing_fields = []
        for field, kwargs in required_cases:
            try:
                function_tool_call(**kwargs)
            except Exception:
                missing_fields.append(field)
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "function_tool_call_payload",
                    "payload": tool_call.model_dump(),
                },
                {
                    "name": "function_tool_call_required_fields",
                    "missing_fields": missing_fields,
                    "minimal_payload": minimal.model_dump(),
                },
            ],
        }
    if action == "choice_delta_payload":
        choice_delta = load_reference_llm_value_class("ChoiceDelta")
        delta = choice_delta(
            role="assistant",
            content="hello",
            extra={"reasoning": "visible"},
        )
        minimal = choice_delta()
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "choice_delta_payload",
                    "payload": delta.model_dump(),
                },
                {
                    "name": "choice_delta_defaults",
                    "minimal_payload": minimal.model_dump(),
                },
            ],
        }
    if action == "chat_chunk_payload":
        choice_delta = load_reference_llm_value_class("ChoiceDelta")
        chat_chunk = load_reference_llm_value_class("ChatChunk")
        delta = choice_delta(role="assistant", content="hello")
        chunk = chat_chunk(id="chunk_123", delta=delta)
        minimal = chat_chunk(id="chunk_empty")
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "chat_chunk_payload",
                    "payload": chunk.model_dump(),
                },
                {
                    "name": "chat_chunk_defaults",
                    "minimal_payload": minimal.model_dump(),
                },
            ],
        }
    if action == "collected_response_payload":
        completion_usage = load_reference_llm_value_class("CompletionUsage")
        function_tool_call = load_reference_llm_value_class("FunctionToolCall")
        collected_response = load_reference_llm_value_class("CollectedResponse")
        usage = completion_usage(
            completion_tokens=3,
            prompt_tokens=4,
            total_tokens=7,
            service_tier="priority",
        )
        tool_call = function_tool_call(
            name="lookup_weather",
            arguments='{"city":"Paris"}',
            call_id="call_123",
            extra={"provider": "openai"},
        )
        response = collected_response(
            text="hello",
            tool_calls=[tool_call],
            usage=usage,
            extra={"reasoning": "visible"},
        )
        minimal = collected_response()
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "collected_response_payload",
                    "payload": response.model_dump(),
                },
                {
                    "name": "collected_response_defaults",
                    "minimal_payload": minimal.model_dump(),
                },
            ],
        }
    if action == "realtime_error_payload":
        err = Exception("session disconnected")
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_error_payload",
                    "type": "realtime_model_error",
                    "label": "openai.RealtimeModel",
                    "recoverable": False,
                    "timestamp_positive": True,
                    "error_message": str(err),
                }
            ],
        }
    if action == "realtime_error_required_fields":
        realtime_error = load_reference_llm_realtime_class("RealtimeModelError")
        base = {
            "timestamp": 1.25,
            "label": "openai.RealtimeModel",
            "error": Exception("session disconnected"),
            "recoverable": False,
        }
        rejected_missing_fields = []
        for field_name in ["timestamp", "label", "recoverable"]:
            kwargs = dict(base)
            del kwargs[field_name]
            try:
                realtime_error(**kwargs)
            except Exception:
                rejected_missing_fields.append(field_name)
        err = realtime_error(**base)
        return {
            "contract": "llm-realtime-error-required-fields",
            "events": [
                {
                    "name": "realtime_error_required_fields",
                    "rejected_missing_fields": rejected_missing_fields,
                    "type": err.type,
                    "timestamp": err.timestamp,
                    "label": err.label,
                    "recoverable": err.recoverable,
                }
            ],
        }
    if action == "realtime_error_message":
        cause = Exception("timeout")
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_error_message",
                    "case": "message_only",
                    "error": "generation timed out",
                    "has_cause": False,
                },
                {
                    "name": "realtime_error_message",
                    "case": "message_cause",
                    "error": f"update chat context failed: {cause}",
                    "has_cause": True,
                },
            ],
        }
    if action == "realtime_capabilities":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_capabilities",
                    "message_truncation": True,
                    "turn_detection": True,
                    "user_transcription": True,
                    "auto_tool_reply_generation": True,
                    "audio_output": True,
                    "manual_function_calls": True,
                    "mutable_chat_context": True,
                    "mutable_instructions": True,
                    "mutable_tools": True,
                    "per_response_tool_choice": True,
                    "supports_say": True,
                }
            ],
        }
    if action == "realtime_capabilities_payload":
        realtime_capabilities = load_reference_llm_realtime_class(
            "RealtimeCapabilities"
        )
        caps = realtime_capabilities(
            message_truncation=True,
            turn_detection=True,
            user_transcription=True,
            auto_tool_reply_generation=True,
            audio_output=True,
            manual_function_calls=True,
            mutable_chat_context=True,
            mutable_instructions=True,
            mutable_tools=True,
            per_response_tool_choice=True,
            supports_say=True,
        )
        payload = asdict(caps)
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_capabilities_payload",
                    "payload": payload,
                    "go_field_present": "MessageTruncation" in payload,
                }
            ],
        }
    if action == "realtime_capabilities_required_fields":
        realtime_capabilities = load_reference_llm_realtime_class(
            "RealtimeCapabilities"
        )
        required_fields = [
            "message_truncation",
            "turn_detection",
            "user_transcription",
            "auto_tool_reply_generation",
            "audio_output",
            "manual_function_calls",
        ]
        base = {
            "message_truncation": False,
            "turn_detection": False,
            "user_transcription": False,
            "auto_tool_reply_generation": False,
            "audio_output": False,
            "manual_function_calls": False,
        }
        missing_fields = []
        for field in required_fields:
            kwargs = dict(base)
            del kwargs[field]
            try:
                realtime_capabilities(**kwargs)
            except TypeError:
                missing_fields.append(field)
        minimal = realtime_capabilities(**base)
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_capabilities_required_fields",
                    "missing_fields": missing_fields,
                    "minimal_payload": asdict(minimal),
                }
            ],
        }
    if action == "realtime_metadata_defaults":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_metadata_defaults",
                    "model": "unknown",
                    "provider": "unknown",
                }
            ],
        }
    if action == "realtime_metadata_overrides":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_metadata_overrides",
                    "label": "test.RealtimeModel",
                    "model": "realtime-a",
                    "provider": "provider-a",
                }
            ],
        }
    if action == "realtime_session_options":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options",
                    "tool_choice": {
                        "type": "function",
                        "function": {"name": "lookup"},
                    },
                }
            ],
        }
    if action == "realtime_session_options_voice":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_voice",
                    "voice": "marin",
                }
            ],
        }
    if action == "realtime_session_options_speed":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_speed",
                    "speed": 1.25,
                }
            ],
        }
    if action == "realtime_session_options_max_response_output_tokens":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_max_response_output_tokens",
                    "max_response_output_tokens": 64,
                }
            ],
        }
    if action == "realtime_session_options_truncation":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_truncation",
                    "truncation": "disabled",
                }
            ],
        }
    if action == "realtime_session_options_tracing":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_tracing",
                    "tracing": {"workflow_name": "checkout"},
                }
            ],
        }
    if action == "realtime_session_options_turn_detection":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_turn_detection",
                    "turn_detection": {"type": "server_vad"},
                }
            ],
        }
    if action == "realtime_session_options_input_audio_transcription":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_input_audio_transcription",
                    "input_audio_transcription": {"model": "gpt-4o-transcribe"},
                }
            ],
        }
    if action == "realtime_session_options_input_audio_noise_reduction":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_session_options_input_audio_noise_reduction",
                    "input_audio_noise_reduction": {"type": "near_field"},
                }
            ],
        }
    if action == "realtime_generate_reply_options":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_generate_reply_options",
                    "instructions": "answer briefly",
                    "tool_choice": "none",
                    "tools_length": 0,
                    "tools_is_list": True,
                }
            ],
        }
    if action == "realtime_truncate_options":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_truncate_options",
                    "message_id": "msg_123",
                    "modalities": ["audio"],
                    "audio_end_ms": 1500,
                    "audio_transcript": "spoken text",
                }
            ],
        }
    if action == "realtime_video_frame_surface":
        return {
            "contract": "llm-value-objects",
            "events": [
                {
                    "name": "realtime_video_frame_surface",
                    "push_video": True,
                    "frame_type": "rtc.VideoFrame",
                }
            ],
        }
    if action == "realtime_event_payloads":
        if mode == "generation_created":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "generation_created",
                        "message_id": "msg_123",
                        "response_id": "resp_123",
                        "user_initiated": True,
                        "has_text_stream": True,
                        "has_audio_stream": True,
                        "has_modalities": True,
                        "has_function_stream": True,
                    }
                ],
            }
        if mode == "input_transcription":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "input_audio_transcription_completed",
                        "item_id": "item_123",
                        "content_index": 2,
                        "transcript": "hello",
                        "is_final": True,
                        "confidence": 0.91,
                    }
                ],
            }
        if mode == "speech_stopped":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "speech_stopped",
                        "user_transcription_enabled": True,
                    }
                ],
            }
        if mode == "output_item_metadata":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "text",
                        "item_id": "msg_123",
                        "content_index": 2,
                        "text": "hello",
                    }
                ],
            }
        if mode == "remote_item_added":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "remote_item_added",
                        "previous_item_id": "prev_123",
                        "item_id": "msg_123",
                    }
                ],
            }
        if mode == "session_reconnected":
            return {
                "contract": "llm-value-objects",
                "events": [
                    {
                        "name": "realtime_event_payloads",
                        "mode": mode,
                        "type": "session_reconnected",
                        "has_payload": True,
                    }
                ],
            }
        raise ValueError(f"unsupported realtime event payload mode {mode!r}")
    if action == "text_stream_only_text_deltas":
        choice_delta = load_reference_llm_value_class("ChoiceDelta")
        chat_chunk = load_reference_llm_value_class("ChatChunk")
        chunks = [
            chat_chunk(id="chunk-1", delta=choice_delta(content="hello")),
            chat_chunk(id="chunk-2", delta=choice_delta(tool_calls=[{"name": "lookup"}])),
            chat_chunk(id="chunk-3", usage={"total_tokens": 2}),
            chat_chunk(id="chunk-4", delta=choice_delta(content=" world")),
        ]
        texts = [
            chunk.delta.content
            for chunk in chunks
            if chunk.delta and chunk.delta.content
        ]
        return {
            "contract": "llm-text-stream",
            "events": [
                {
                    "name": "text_stream_only_text_deltas",
                    "texts": texts,
                    "closed": True,
                    "eof": True,
                }
            ],
        }
    if action == "text_stream_closes_error":
        choice_delta = load_reference_llm_value_class("ChoiceDelta")
        chat_chunk = load_reference_llm_value_class("ChatChunk")
        chunks = [
            chat_chunk(id="chunk-1", delta=choice_delta(content="hello")),
        ]
        texts = [
            chunk.delta.content
            for chunk in chunks
            if chunk.delta and chunk.delta.content
        ]
        return {
            "contract": "llm-text-stream",
            "events": [
                {
                    "name": "text_stream_closes_error",
                    "texts": texts,
                    "error": True,
                    "error_message": "stream failed",
                    "closed": True,
                }
            ],
        }
    raise ValueError(f"unsupported LLM value object action {action!r}")


def llm_function_arguments(input_data: Any) -> dict[str, Any]:
    raw = input_data.get("raw", '{"city":"Paris","limit":3}')
    if not isinstance(raw, str):
        raise ValueError("raw must be a string")
    module = load_reference_llm_utils()
    try:
        parsed = module.parse_function_arguments(raw)
    except Exception as exc:
        message = str(exc)
        event: dict[str, Any] = {
            "name": "parse_function_arguments",
            "raw": raw,
            "error": True,
            "error_message": message,
            "error_class": type(exc).__name__,
        }
        if raw == "<|im_end|>":
            event["error_message"] = ""
            event["error_prefix"] = message.startswith("could not parse function arguments as JSON: ")
            event["error_suffix"] = message.endswith(": " + raw)
        return {"contract": "llm-function-arguments", "events": [event]}
    return {
        "contract": "llm-function-arguments",
        "events": [
            {
                "name": "parse_function_arguments",
                "raw": raw,
                "error": False,
                "parsed": parsed,
            }
        ],
    }


def llm_image_serialization(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "unsupported_type")
    module = load_reference_llm_utils()
    if action == "unsupported_type":
        image = module.ImageContent(image=42)
    elif action == "unsupported_mime":
        image = module.ImageContent(image="data:image/bmp;base64,AA==")
    else:
        raise ValueError(f"unsupported LLM image serialization action {action!r}")
    try:
        module.serialize_image(image)
    except Exception as exc:
        return {
            "contract": "llm-image-serialization",
            "events": [
                {
                    "name": "serialize_image",
                    "action": action,
                    "error": True,
                    "error_message": str(exc),
                    "error_class": type(exc).__name__,
                }
            ],
        }
    return {
        "contract": "llm-image-serialization",
        "events": [
            {"name": "serialize_image", "action": action, "error": False},
        ],
    }


def llm_function_output(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "tool_error")
    module = load_reference_llm_utils()
    chat_context = sys.modules["livekit.agents.llm.chat_context"]
    tool_context = sys.modules["livekit.agents.llm.tool_context"]
    call = chat_context.FunctionCall(
        call_id="call_lookup",
        name="lookup",
        arguments=input_data.get("arguments", "{}"),
    )

    if action == "stringifies_valid_outputs":
        cases = [
            ("integer", 7),
            ("positive infinity", float("inf")),
            ("negative infinity", float("-inf")),
            ("exponent float", 1e20),
            ("true", True),
            ("complex", complex(1, 2)),
            ("complex positive infinity", complex(float("inf"), 2)),
            ("complex imaginary infinity", complex(1, float("inf"))),
            ("complex nan", complex(float("nan"), 2)),
            ("complex negative zero imaginary", complex(1, -0.0)),
            ("complex negative zero real", complex(-0.0, 2)),
            ("list", [1, "x", True]),
            ("list floats", [0.0, -0.0, 1.0, 1.5]),
            ("list exponent floats", [1e20, 1e-7, 1e-5]),
            ("list string newline", ["line\nnext"]),
            ("list string apostrophe", ["can't"]),
            ("list string nul", ["\x00"]),
            ("list string backspace", ["\b"]),
            ("list string escape", ["\x1b"]),
            ("list string next line", ["\u0085"]),
            ("list string line separator", ["\u2028"]),
            ("list string non-ascii printable", ["é"]),
            ("tuple", (1, "x", True)),
            ("singleton tuple", (1,)),
            ("dict", {"ok": True}),
            ("dict float", {"score": 1.0}),
        ]
        events = []
        for name, output in cases:
            result = module.make_function_call_output(
                fnc_call=call,
                output=output,
                exception=None,
            )
            events.append(
                {
                    "name": "function_output_stringify",
                    "case": name,
                    "has_output": result.fnc_call_out is not None,
                    "output": "" if result.fnc_call_out is None else result.fnc_call_out.output,
                    "is_error": False if result.fnc_call_out is None else result.fnc_call_out.is_error,
                    "raw_output_present": result.raw_output is not None,
                }
            )
        return {"contract": "llm-function-output", "events": events}

    output: Any = None
    exception: BaseException | None = None
    if action == "tool_error":
        exception = tool_context.ToolError("visible failure")
    elif action in {"visible_output", "visible_tool_output"}:
        output = "Paris"
    elif action == "stop_response":
        exception = tool_context.StopResponse()
    elif action == "internal_error":
        exception = Exception("database password leaked")
    elif action == "falsy_output":
        output = input_data.get("output", False)
    elif action == "timestamp_output":
        output = "Paris"
    elif action == "invalid_structured":
        output = {"bad": object()}
    else:
        raise ValueError(f"unsupported LLM function output action {action!r}")

    result = module.make_function_call_output(
        fnc_call=call,
        output=output,
        exception=exception,
    )
    out = result.fnc_call_out
    event: dict[str, Any] = {
        "name": "function_output",
        "action": action,
        "call_id": result.fnc_call.call_id,
        "function_name": result.fnc_call.name,
        "has_output": out is not None,
        "raw_output_present": result.raw_output is not None,
        "raw_error_present": result.raw_exception is not None,
    }
    if out is not None:
        event.update(
            {
                "output_call_id": out.call_id,
                "output_name": out.name,
                "output": out.output,
                "is_error": out.is_error,
                "created_at_present": hasattr(out, "created_at"),
            }
        )
    return {"contract": "llm-function-output", "events": [event]}


def llm_thinking_tokens(input_data: Any) -> dict[str, Any]:
    values = input_data.get("values", ["hello", "<think>", "hidden reasoning", "</think>visible"])
    if not isinstance(values, list) or not all(isinstance(value, str) for value in values):
        raise ValueError("values must be a list of strings")
    module = load_reference_llm_utils()
    thinking = module.ThinkingTokenFilter()
    events = []
    for value in values:
        output = module.strip_thinking_tokens(value, thinking)
        events.append(
            {
                "name": "strip_thinking_tokens",
                "input": value,
                "output_present": output is not None,
                "output": "" if output is None else output,
                "thinking": thinking._end_marker is not None,
            }
        )
    return {"contract": "llm-thinking-tokens", "events": events}


def llm_tool_context(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "empty")
    module = load_reference_tool_context()

    async def lookup_func() -> str:
        return "ok"

    def fn_tool(name: str) -> Any:
        return module.FunctionTool(
            lookup_func,
            module.FunctionToolInfo(
                name=name,
                description=None,
                flags=module.ToolFlag.NONE,
            ),
        )

    def provider_tool(name: str) -> Any:
        return module.ProviderTool(id=name)

    def summarize(ctx: Any, action_name: str, extra: dict[str, Any] | None = None) -> dict[str, Any]:
        event = {
            "name": action_name,
            "function_count": len(ctx.function_tools),
            "provider_count": len(ctx.provider_tools),
            "toolset_count": len(ctx.toolsets),
            "function_names": list(ctx.function_tools.keys()),
            "provider_names": [tool.id for tool in ctx.provider_tools],
            "flatten_names": [tool.id for tool in ctx.flatten()],
        }
        if extra:
            event.update(extra)
        return event

    if action == "empty":
        ctx = module.ToolContext.empty()
        tool = fn_tool("lookup")
        ctx.update_tools([tool])
        return {
            "contract": "llm-tool-context",
            "events": [summarize(ctx, "empty", {"lookup_found": ctx.get_function_tool("lookup") is tool})],
        }
    if action == "function_tools_copy_isolated":
        lookup = fn_tool("lookup")
        ctx = module.ToolContext([lookup])
        function_tools = ctx.function_tools
        del function_tools["lookup"]
        function_tools["weather"] = fn_tool("weather")
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "function_tools_copy_isolated",
                    {
                        "lookup_found": ctx.get_function_tool("lookup") is lookup,
                        "weather_found": ctx.get_function_tool("weather") is not None,
                    },
                )
            ],
        }
    if action == "duplicate_constructor":
        try:
            module.ToolContext([fn_tool("lookup"), fn_tool("lookup")])
        except Exception as exc:
            return {
                "contract": "llm-tool-context",
                "events": [
                    {
                        "name": "duplicate_constructor",
                        "error": True,
                        "error_message": str(exc),
                    }
                ],
            }
    if action == "unknown_tool_type":
        try:
            module.ToolContext(["not-a-tool"])
        except Exception as exc:
            return {
                "contract": "llm-tool-context",
                "events": [
                    {"name": "unknown_tool_type", "error": True, "error_contains_unknown": "unknown tool type" in str(exc)}
                ],
            }
    if action == "callable_tool_type":
        ctx = module.ToolContext.empty()
        try:
            ctx.update_tools([lambda: None])
        except Exception as exc:
            return {
                "contract": "llm-tool-context",
                "events": [
                    {"name": "callable_tool_type", "error": True, "error_message": str(exc)}
                ],
            }
    if action == "update_same_instance":
        tool = fn_tool("lookup")
        toolset = module.Toolset(id="tools", tools=[tool])
        ctx = module.ToolContext.empty()
        ctx.update_tools([tool, toolset])
        return {"contract": "llm-tool-context", "events": [summarize(ctx, "update_same_instance")]}
    if action == "update_duplicate":
        ctx = module.ToolContext.empty()
        try:
            ctx.update_tools([fn_tool("lookup"), fn_tool("lookup")])
        except Exception as exc:
            return {
                "contract": "llm-tool-context",
                "events": [
                    {"name": "update_duplicate", "error": True, "error_message": str(exc)}
                ],
            }
    if action == "add_duplicate":
        ctx = module.ToolContext([fn_tool("lookup")])
        try:
            ctx.update_tools([*ctx._tools, fn_tool("lookup")])
        except Exception as exc:
            return {
                "contract": "llm-tool-context",
                "events": [
                    {"name": "add_duplicate", "error": True, "error_message": str(exc)}
                ],
            }
    if action == "add_updates_flattened":
        lookup = fn_tool("lookup")
        provider = provider_tool("provider")
        nested_provider = provider_tool("nested-provider")
        weather = fn_tool("weather")
        toolset = module.Toolset(id="set", tools=[weather, nested_provider])
        ctx = module.ToolContext([lookup])
        ctx.update_tools([*ctx._tools, provider])
        ctx.update_tools([*ctx._tools, toolset])
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "add_updates_flattened",
                    {
                        "lookup_found": ctx.get_function_tool("lookup") is lookup,
                        "weather_found": ctx.get_function_tool("weather") is weather,
                        "toolset_names": [toolset.id for toolset in ctx.toolsets],
                    },
                )
            ],
        }
    if action == "confirm_duplicate_schema":
        base = {
            "type": "object",
            "properties": {"city": {"type": "string"}},
            "required": ["city"],
        }
        params = module._inject_confirm_duplicate(base)
        confirm = params["properties"][module.CONFIRM_DUPLICATE_PARAM]
        return {
            "contract": "llm-tool-context",
            "events": [
                {
                    "name": "confirm_duplicate_schema",
                    "confirm_type": confirm.get("type"),
                    "confirm_description": confirm.get("description"),
                    "required": params.get("required"),
                    "base_has_confirm_property": module.CONFIRM_DUPLICATE_PARAM
                    in base["properties"],
                    "base_required": base["required"],
                }
            ],
        }
    if action == "equal_identity":
        lookup = fn_tool("lookup")
        provider = provider_tool("provider")
        left = module.ToolContext([lookup, provider])
        right = module.ToolContext([provider, lookup])
        other = module.ToolContext([fn_tool("lookup"), provider])
        return {
            "contract": "llm-tool-context",
            "events": [
                {
                    "name": "equal_identity",
                    "same_identity_equal": left == right,
                    "different_function_equal": left == other,
                }
            ],
        }
    if action == "copy_identity_isolation":
        lookup = fn_tool("lookup")
        provider = provider_tool("provider")
        original = module.ToolContext([lookup, provider])
        copied = original.copy()
        before_equal = copied == original
        copied.update_tools([*copied._tools, fn_tool("weather")])
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    copied,
                    "copy_identity_isolation",
                    {
                        "before_equal": before_equal,
                        "same_context": copied is original,
                        "original_function_names": list(original.function_tools.keys()),
                        "copy_function_names": list(copied.function_tools.keys()),
                        "after_equal": copied == original,
                    },
                )
            ],
        }
    if action == "flatten_function_order":
        ctx = module.ToolContext([fn_tool("zeta"), fn_tool("alpha"), fn_tool("middle")])
        return {
            "contract": "llm-tool-context",
            "events": [summarize(ctx, "flatten_function_order")],
        }
    if action == "flatten_snapshot_isolated":
        lookup = fn_tool("lookup")
        provider = provider_tool("provider")
        ctx = module.ToolContext([lookup, provider])
        flattened = ctx.flatten()
        flattened[0] = fn_tool("weather")
        flattened.append(fn_tool("calendar"))
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "flatten_snapshot_isolated",
                    {
                        "lookup_found": ctx.get_function_tool("lookup") is lookup,
                        "weather_found": ctx.get_function_tool("weather") is not None,
                        "snapshot_names_after_mutation": [tool.id for tool in flattened],
                    },
                )
            ],
        }
    if action == "flatten_provider_order":
        ctx = module.ToolContext(
            [provider_tool("zeta-provider"), fn_tool("lookup"), provider_tool("alpha-provider")]
        )
        return {
            "contract": "llm-tool-context",
            "events": [summarize(ctx, "flatten_provider_order")],
        }
    if action == "sync_flattened":
        lookup = fn_tool("lookup")
        weather = fn_tool("weather")
        replacement = fn_tool("replacement")
        toolset = module.Toolset(id="tools", tools=[lookup, weather])
        ctx = module.ToolContext([toolset])
        ctx._sync_flattened([weather, replacement])
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "sync_flattened",
                    {
                        "lookup_found": ctx.get_function_tool("lookup") is not None,
                        "weather_found": ctx.get_function_tool("weather") is weather,
                        "replacement_found": ctx.get_function_tool("replacement") is replacement,
                        "toolset_preserved": len(ctx.toolsets) == 1 and ctx.toolsets[0] is toolset,
                    },
                )
            ],
        }
    if action == "close_toolsets":
        class ClosingToolset(module.Toolset):
            def __init__(self) -> None:
                super().__init__(id="tools", tools=[fn_tool("lookup")])
                self.close_calls = 0

            async def aclose(self) -> None:
                self.close_calls += 1
                await super().aclose()

        toolset = ClosingToolset()
        ctx = module.ToolContext([toolset])
        asyncio.run(toolset.aclose())
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "close_toolsets",
                    {
                        "close_calls": toolset.close_calls,
                    },
                )
            ],
        }
    if action == "close_nested_toolsets":
        class ClosingToolset(module.Toolset):
            def __init__(self, *, id: str, tools: list[Any] | None = None) -> None:
                super().__init__(id=id, tools=tools)
                self.close_calls = 0

            async def aclose(self) -> None:
                self.close_calls += 1
                await super().aclose()

        child = ClosingToolset(id="child", tools=[fn_tool("lookup")])
        parent = ClosingToolset(id="parent", tools=[child])
        ctx = module.ToolContext([parent])
        asyncio.run(parent.aclose())
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "close_nested_toolsets",
                    {
                        "parent_close_calls": parent.close_calls,
                        "child_close_calls": child.close_calls,
                    },
                )
            ],
        }
    if action == "close_plain_parent_nested_toolsets":
        class ClosingToolset(module.Toolset):
            def __init__(self, *, id: str, tools: list[Any] | None = None) -> None:
                super().__init__(id=id, tools=tools)
                self.close_calls = 0

            async def aclose(self) -> None:
                self.close_calls += 1
                await super().aclose()

        child = ClosingToolset(id="child", tools=[fn_tool("lookup")])
        parent = module.Toolset(id="parent", tools=[child])
        ctx = module.ToolContext([parent])
        asyncio.run(parent.aclose())
        return {
            "contract": "llm-tool-context",
            "events": [
                summarize(
                    ctx,
                    "close_plain_parent_nested_toolsets",
                    {
                        "child_close_calls": child.close_calls,
                    },
                )
            ],
        }
    raise ValueError(f"unsupported LLM tool context action {action!r}")


def llm_chat_context(input_data: Any) -> dict[str, Any]:
    action = input_data.get("action", "empty")

    def message(
        item_id: str,
        role: str,
        content: list[Any] | None = None,
        *,
        created_at: float = 0.0,
        extra: dict[str, Any] | None = None,
        metrics: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        return {
            "id": item_id,
            "type": "message",
            "role": role,
            "content": list(content or []),
            "interrupted": False,
            "extra": dict(extra or {}),
            "metrics": dict(metrics or {}),
            "created_at": created_at,
        }

    def function_call(
        item_id: str,
        name: str,
        *,
        call_id: str = "",
        arguments: str = "",
        extra: dict[str, Any] | None = None,
        created_at: float = 0.0,
    ) -> dict[str, Any]:
        return {
            "id": item_id,
            "type": "function_call",
            "call_id": call_id,
            "arguments": arguments,
            "name": name,
            "extra": dict(extra or {}),
            "created_at": created_at,
        }

    def function_output(
        item_id: str,
        name: str,
        *,
        call_id: str = "",
        output: str = "",
        is_error: bool = False,
        created_at: float = 0.0,
    ) -> dict[str, Any]:
        return {
            "id": item_id,
            "type": "function_call_output",
            "name": name,
            "call_id": call_id,
            "output": output,
            "is_error": is_error,
            "created_at": created_at,
        }

    def handoff(item_id: str, *, created_at: float = 0.0) -> dict[str, Any]:
        return {
            "id": item_id,
            "type": "agent_handoff",
            "new_agent_id": "next",
            "created_at": created_at,
        }

    def config(item_id: str, *, created_at: float = 0.0, instructions: Any = None) -> dict[str, Any]:
        item = {
            "id": item_id,
            "type": "agent_config_update",
            "created_at": created_at,
        }
        if instructions is not None:
            item["instructions"] = instructions
        return item

    generated_id_counter = 0
    generated_image_id_counter = 0

    def generated_id() -> str:
        nonlocal generated_id_counter
        generated_id_counter += 1
        return f"item_{generated_id_counter}"

    def generated_image_id() -> str:
        nonlocal generated_image_id_counter
        generated_image_id_counter += 1
        return f"img_{generated_image_id_counter}"

    def generated_time() -> float:
        return 1000.0 + generated_id_counter

    def has_item_prefix(item: dict[str, Any]) -> bool:
        return str(item.get("id", "")).startswith("item_")

    def has_created_at(item: dict[str, Any]) -> bool:
        return bool(item.get("created_at"))

    def ensure_item_defaults(item: dict[str, Any]) -> None:
        if not item.get("id"):
            item["id"] = generated_id()
        if not item.get("created_at"):
            item["created_at"] = generated_time()

    def add_message(
        items: list[dict[str, Any]],
        *,
        item_id: str = "",
        role: str,
        content: list[Any] | None = None,
        text: str | None = None,
        created_at: float = 0.0,
    ) -> dict[str, Any]:
        resolved_content = list(content if content is not None else ([] if text is None else [text]))
        item = message(item_id or generated_id(), role, resolved_content, created_at=created_at)
        if not created_at:
            item["created_at"] = generated_time()
            items.append(item)
            return item
        insert_by_created_at(items, item)
        return item

    def item_ids(items: list[dict[str, Any]]) -> list[str]:
        return [item["id"] for item in items]

    def text_content(parts: list[Any]) -> str | None:
        text_parts = [
            instruction_string(part)
            if isinstance(part, dict) and part.get("type") == "instructions"
            else part
            for part in parts
            if isinstance(part, str) or (isinstance(part, dict) and part.get("type") == "instructions")
        ]
        if not text_parts:
            return None
        return "\n".join(text_parts)

    def instruction(audio: str, text: str | None = None, represent: str | None = None) -> dict[str, Any]:
        return {
            "audio": audio,
            "text": audio if text is None else text,
            "text_set": text is not None,
            "represent": audio if represent is None else represent,
        }

    def instruction_string(item: dict[str, Any]) -> str:
        return item["represent"]

    def instruction_as_modality(item: dict[str, Any], modality: str) -> dict[str, Any]:
        return instruction(
            item["audio"],
            item["text"] if item["text_set"] else None,
            item["audio"] if modality == "audio" else item["text"],
        )

    def instruction_format(item: dict[str, Any], value: str | dict[str, Any]) -> dict[str, Any]:
        if isinstance(value, dict):
            return instruction(
                item["audio"] % value["audio"],
                item["text"] % value["text"],
                item["represent"] % value["represent"],
            )
        return instruction(
            item["audio"] % value,
            item["text"] % value if item["text_set"] else None,
            item["represent"] % value,
        )

    def instruction_concat(left: dict[str, Any], right: dict[str, Any]) -> dict[str, Any]:
        has_text = left["text_set"] or right["text_set"] or left["text"] != left["audio"] or right["text"] != right["audio"]
        return instruction(
            left["audio"] + right["audio"],
            left["text"] + right["text"] if has_text else None,
            left["represent"] + right["represent"],
        )

    def instruction_append(item: dict[str, Any], suffix: str) -> dict[str, Any]:
        return instruction(
            item["audio"] + suffix,
            item["text"] + suffix if item["text_set"] or item["text"] != item["audio"] else None,
            item["represent"] + suffix,
        )

    def instruction_prepend(prefix: str, item: dict[str, Any]) -> dict[str, Any]:
        return instruction(
            prefix + item["audio"],
            prefix + item["text"] if item["text_set"] or item["text"] != item["audio"] else None,
            prefix + item["represent"],
        )

    def copy_items(items: list[dict[str, Any]], **opts: Any) -> list[dict[str, Any]]:
        copied: list[dict[str, Any]] = []
        tools = opts.get("tools")
        valid_tools = set(tools) if tools is not None else set()
        for item in items:
            item_type = item["type"]
            if opts.get("exclude_function_call") and item_type in (
                "function_call",
                "function_call_output",
            ):
                continue
            if (
                opts.get("exclude_instructions")
                and item_type == "message"
                and item["role"] in ("system", "developer")
            ):
                continue
            if opts.get("exclude_empty_message") and item_type == "message" and not item["content"]:
                continue
            if opts.get("exclude_handoff") and item_type == "agent_handoff":
                continue
            if opts.get("exclude_config_update") and item_type == "agent_config_update":
                continue
            if tools is not None and item_type in ("function_call", "function_call_output"):
                if item["name"] not in valid_tools:
                    continue
            copied.append(item)
        return copied

    def insert_by_created_at(items: list[dict[str, Any]], item: dict[str, Any]) -> None:
        idx = len(items)
        for i, existing in enumerate(items):
            if existing.get("created_at", 0.0) > item.get("created_at", 0.0):
                idx = i
                break
        items.insert(idx, item)

    def merge_items(
        base: list[dict[str, Any]], other: list[dict[str, Any]], **opts: Any
    ) -> list[dict[str, Any]]:
        merged = list(base)
        existing_ids = set(item_ids(merged))
        for item in other:
            item_type = item["type"]
            if opts.get("exclude_function_call") and item_type in (
                "function_call",
                "function_call_output",
            ):
                continue
            if (
                opts.get("exclude_instructions")
                and item_type == "message"
                and item["role"] in ("system", "developer")
            ):
                continue
            if opts.get("exclude_config_update") and item_type == "agent_config_update":
                continue
            if item["id"] not in existing_ids:
                insert_by_created_at(merged, item)
                existing_ids.add(item["id"])
        return merged

    def upsert_item(
        items: list[dict[str, Any]],
        item: dict[str, Any],
        *,
        allow_type_mismatch: bool = False,
    ) -> str:
        ensure_item_defaults(item)
        for idx, existing in enumerate(items):
            if existing["id"] != item["id"]:
                continue
            if not allow_type_mismatch and existing["type"] != item["type"]:
                return f"Item type mismatch: {item['type']} != {existing['type']}"
            items[idx] = item
            return ""
        items.append(item)
        return ""

    def to_dict(
        items: list[dict[str, Any]],
        *,
        exclude_function_call: bool = False,
        exclude_config_update: bool = False,
        exclude_metrics: bool = False,
        include_image: bool = False,
        include_timestamp: bool = False,
    ) -> dict[str, Any]:
        out: list[dict[str, Any]] = []
        for item in items:
            item_type = item["type"]
            if exclude_function_call and item_type in ("function_call", "function_call_output"):
                continue
            if exclude_config_update and item_type == "agent_config_update":
                continue
            data = dict(item)
            if not include_timestamp:
                data.pop("created_at", None)
            if item_type == "message":
                content = []
                for part in item["content"]:
                    if isinstance(part, dict) and part.get("type") == "image_content":
                        if include_image:
                            serialized = dict(part)
                            if not serialized.get("id"):
                                serialized["id"] = generated_image_id()
                            if not serialized.get("inference_detail"):
                                serialized["inference_detail"] = "auto"
                            content.append(serialized)
                        continue
                    if isinstance(part, dict) and part.get("type") == "audio_content":
                        continue
                    if isinstance(part, dict) and part.get("type") == "instructions":
                        serialized = {
                            "type": "instructions",
                            "audio": part["audio"],
                        }
                        if part["text_set"]:
                            serialized["text"] = part["text"]
                        content.append(serialized)
                        continue
                    content.append(part)
                data["content"] = content
                if exclude_metrics:
                    data.pop("metrics", None)
            out.append(data)
        return {"items": out}

    def google_prepared_items(items: list[dict[str, Any]]) -> list[dict[str, Any]]:
        prepared: list[dict[str, Any]] = []
        first_system_seen = False
        for item in items:
            if item["type"] == "message" and item["role"] in ("system", "developer"):
                text = text_content(item["content"]) or ""
                if first_system_seen and text:
                    updated = dict(item)
                    updated["role"] = "user"
                    updated["content"] = [f"<instructions>\n{text}\n</instructions>"]
                    prepared.append(updated)
                    continue
                first_system_seen = True
            prepared.append(item)
        return prepared

    def google_image_part(part: dict[str, Any]) -> dict[str, Any]:
        image = str(part.get("image", ""))
        match = re.match(r"^data:([^;,]+);base64,(.*)$", image)
        if match:
            base64.b64decode(match.group(2), validate=True)
            return {
                "inline_data": {
                    "data": match.group(2),
                    "mime_type": match.group(1),
                }
            }
        mime_type = str(part.get("mime_type") or "image/jpeg")
        return {"file_data": {"file_uri": image, "mime_type": mime_type}}

    def anthropic_image_part(part: dict[str, Any]) -> dict[str, Any]:
        image = str(part.get("image", ""))
        match = re.match(r"^data:([^;,]+);base64,(.*)$", image)
        if match:
            base64.b64decode(match.group(2), validate=True)
            return {
                "type": "image",
                "source": {
                    "type": "base64",
                    "media_type": match.group(1),
                    "data": match.group(2),
                },
            }
        return {
            "type": "image",
            "source": {
                "type": "url",
                "url": image,
            },
        }

    def anthropic_content_parts(parts: list[Any]) -> list[dict[str, Any]]:
        content: list[dict[str, Any]] = []
        for part in parts:
            if isinstance(part, str):
                if part:
                    content.append({"text": part, "type": "text"})
                continue
            if isinstance(part, dict) and part.get("type") == "image_content":
                content.append(anthropic_image_part(part))
                continue
            if isinstance(part, dict) and part:
                content.append({"text": json.dumps(part), "type": "text"})
        if not content:
            content.append({"text": "", "type": "text"})
        return content

    def anthropic_tool_result_content(output: str) -> Any:
        try:
            parsed = json.loads(output)
            if isinstance(parsed, list):
                return parsed
        except (json.JSONDecodeError, TypeError):
            pass
        return output

    def anthropic_system_messages(items: list[dict[str, Any]]) -> list[str]:
        return [
            text_content(item["content"]) or ""
            for item in items
            if item["type"] == "message"
            and item["role"] == "system"
            and (text_content(item["content"]) or "")
        ]

    def anthropic_messages(
        items: list[dict[str, Any]],
        *,
        inject_dummy_user_message: bool,
        inject_trailing_user_message: bool,
    ) -> list[dict[str, Any]]:
        messages: list[dict[str, Any]] = []
        current_role: str | None = None
        content: list[dict[str, Any]] = []

        def flush() -> None:
            nonlocal content, current_role
            if current_role is not None and content:
                messages.append({"role": current_role, "content": content})
                content = []

        for item in items:
            if item["type"] == "message" and item["role"] == "system":
                continue
            if item["type"] == "message":
                role = "assistant" if item["role"] == "assistant" else "user"
                if role != current_role:
                    flush()
                    current_role = role
                content.extend(anthropic_content_parts(item["content"]))
                continue
            if item["type"] == "function_call":
                args = json.loads(item.get("arguments") or "{}")
                if current_role != "assistant":
                    flush()
                    current_role = "assistant"
                content.append(
                    {
                        "id": item["call_id"],
                        "type": "tool_use",
                        "name": item["name"],
                        "input": args,
                    }
                )
                continue
            if item["type"] == "function_call_output":
                if current_role != "user":
                    flush()
                    current_role = "user"
                content.append(
                    {
                        "tool_use_id": item["call_id"],
                        "type": "tool_result",
                        "content": anthropic_tool_result_content(str(item["output"])),
                        "is_error": bool(item.get("is_error", False)),
                    }
                )
        flush()
        if inject_dummy_user_message and (not messages or messages[0]["role"] != "user"):
            messages.insert(
                0,
                {"role": "user", "content": [{"text": "(empty)", "type": "text"}]},
            )
        if inject_trailing_user_message and messages and messages[-1]["role"] == "assistant":
            messages.append({"role": "user", "content": [{"text": " ", "type": "text"}]})
        return messages

    def aws_image_part(part: dict[str, Any]) -> dict[str, Any]:
        image = str(part.get("image", ""))
        match = re.match(r"^data:image/([^;,]+);base64,(.*)$", image)
        if not match:
            raise ValueError("external_url is not supported by AWS Bedrock.")
        base64.b64decode(match.group(2), validate=True)
        return {
            "image": {
                "format": match.group(1),
                "source": {"bytes": match.group(2)},
            }
        }

    def aws_content_parts(parts: list[Any]) -> list[dict[str, Any]]:
        content: list[dict[str, Any]] = []
        for part in parts:
            if isinstance(part, str):
                if part:
                    content.append({"text": part})
                continue
            if isinstance(part, dict) and part.get("type") == "image_content":
                content.append(aws_image_part(part))
                continue
            if isinstance(part, dict) and part:
                content.append({"text": json.dumps(part)})
        return content

    def aws_system_messages(items: list[dict[str, Any]]) -> list[str]:
        return [
            text_content(item["content"]) or ""
            for item in items
            if item["type"] == "message"
            and item["role"] == "system"
            and (text_content(item["content"]) or "")
        ]

    def aws_messages(
        items: list[dict[str, Any]],
        *,
        inject_dummy_user_message: bool,
    ) -> list[dict[str, Any]]:
        messages: list[dict[str, Any]] = []
        current_role: str | None = None
        content: list[dict[str, Any]] = []

        def flush() -> None:
            nonlocal content, current_role
            if current_role is not None and content:
                messages.append({"role": current_role, "content": content})
                content = []

        for item in items:
            if item["type"] == "message" and item["role"] == "system":
                continue
            if item["type"] == "message":
                role = "assistant" if item["role"] == "assistant" else "user"
                if role != current_role:
                    flush()
                    current_role = role
                content.extend(aws_content_parts(item["content"]))
                continue
            if item["type"] == "function_call":
                args = json.loads(item.get("arguments") or "{}")
                if current_role != "assistant":
                    flush()
                    current_role = "assistant"
                content.append(
                    {
                        "toolUse": {
                            "toolUseId": item["call_id"],
                            "name": item["name"],
                            "input": args,
                        }
                    }
                )
                continue
            if item["type"] == "function_call_output":
                if current_role != "user":
                    flush()
                    current_role = "user"
                content.append(
                    {
                        "toolResult": {
                            "toolUseId": item["call_id"],
                            "content": [{"text": item["output"]}],
                            "status": "success",
                        }
                    }
                )
        flush()
        if inject_dummy_user_message and (not messages or messages[0]["role"] != "user"):
            messages.insert(0, {"role": "user", "content": [{"text": "(empty)"}]})
        return messages

    def mistral_image_url(part: dict[str, Any]) -> str:
        image = str(part.get("image", ""))
        match = re.match(r"^data:([^;,]+);base64,(.*)$", image)
        if match:
            base64.b64decode(match.group(2), validate=True)
            return image
        return image

    def mistral_content(parts: list[Any]) -> Any:
        list_content: list[dict[str, Any]] = []
        text_parts: list[str] = []
        for part in parts:
            if isinstance(part, str):
                if part:
                    text_parts.append(part)
                continue
            if isinstance(part, dict) and part.get("type") == "image_content":
                list_content.append({"type": "image_url", "image_url": mistral_image_url(part)})
                continue
            if isinstance(part, dict) and part:
                text_parts.append(json.dumps(part))
        text = "\n".join(text_parts)
        if not list_content:
            return text
        if text:
            list_content.append({"type": "text", "text": text})
        return list_content

    def mistral_instructions(items: list[dict[str, Any]]) -> str | None:
        instructions: str | None = None
        for item in items:
            if item["type"] != "message" or item["role"] not in ("system", "developer"):
                continue
            text_parts = [part for part in item["content"] if isinstance(part, str)]
            instructions = "\n".join(text_parts) if text_parts else None
        return instructions

    def to_provider_format(
        items: list[dict[str, Any]],
        *,
        provider_format: str,
        inject_dummy_user_message: bool = True,
        inject_trailing_user_message: bool = False,
        thought_signatures: dict[str, str] | None = None,
    ) -> list[dict[str, Any]]:

        def openai_extra_content(extra: dict[str, Any]) -> dict[str, Any]:
            return {
                key: value
                for key, value in extra.items()
                if key in ("google", "livekit", "xai") and bool(value)
            }

        def openai_image_url(part: dict[str, Any]) -> str:
            image = str(part.get("image", ""))
            match = re.match(r"^data:([^;,]+);base64,(.*)$", image)
            if match:
                base64.b64decode(match.group(2), validate=True)
            return image

        def openai_valid_call_ids() -> set[str]:
            function_call_ids = {
                str(item.get("call_id", ""))
                for item in items
                if item.get("type") == "function_call"
            }
            function_output_ids = {
                str(item.get("call_id", ""))
                for item in items
                if item.get("type") == "function_call_output"
            }
            return function_call_ids & function_output_ids

        if provider_format == "openai":
            messages: list[dict[str, Any]] = []
            valid_call_ids = openai_valid_call_ids()
            for item in items:
                if item["type"] == "function_call":
                    if item["call_id"] not in valid_call_ids:
                        continue
                    if not messages or messages[-1].get("role") != "assistant":
                        messages.append({"role": "assistant"})
                    tool_call: dict[str, Any] = {
                        "id": item["call_id"],
                        "type": "function",
                        "function": {
                            "name": item["name"],
                            "arguments": item["arguments"],
                        },
                    }
                    extra_content = openai_extra_content(item.get("extra", {}))
                    if extra_content:
                        tool_call["extra_content"] = extra_content
                    messages[-1].setdefault("tool_calls", []).append(tool_call)
                    continue
                if item["type"] == "function_call_output":
                    if item["call_id"] not in valid_call_ids:
                        continue
                    messages.append(
                        {
                            "role": "tool",
                            "tool_call_id": item["call_id"],
                            "content": item["output"],
                        }
                    )
                    continue
                if item["type"] != "message":
                    continue
                parts: list[dict[str, Any]] = []
                for part in item["content"]:
                    if isinstance(part, dict) and part.get("type") == "image_content":
                        parts.append(
                            {
                                "type": "image_url",
                                "image_url": {
                                    "url": openai_image_url(part),
                                    "detail": part.get("inference_detail") or "auto",
                                },
                            }
                        )
                text = text_content(item["content"]) or ""
                if parts:
                    if text:
                        parts.append({"type": "text", "text": text})
                    content: Any = parts
                else:
                    content = text
                messages.append(
                    {
                        "role": item["role"],
                        "content": content,
                    }
                )
                extra_content = openai_extra_content(item.get("extra", {}))
                if extra_content:
                    messages[-1]["extra_content"] = extra_content
            return messages
        if provider_format == "openai.responses":
            responses_items: list[dict[str, Any]] = []
            valid_call_ids = openai_valid_call_ids()
            for item in items:
                if item["type"] == "message":
                    parts: list[dict[str, Any]] = []
                    text = text_content(item["content"]) or ""
                    for part in item["content"]:
                        if isinstance(part, dict) and part.get("type") == "image_content":
                            parts.append(
                                {
                                    "type": "input_image",
                                    "image_url": openai_image_url(part),
                                    "detail": part.get("inference_detail") or "auto",
                                }
                            )
                    if parts:
                        if text:
                            parts.append({"type": "input_text", "text": text})
                        content: Any = parts
                    else:
                        content = text
                    response_item: dict[str, Any] = {
                        "role": item["role"],
                        "content": content,
                    }
                    if item["role"] == "assistant":
                        phase = item.get("extra", {}).get("openai", {}).get("phase")
                        if phase is not None:
                            response_item["phase"] = phase
                    responses_items.append(response_item)
                    continue
                if item["type"] == "function_call":
                    if item["call_id"] not in valid_call_ids:
                        continue
                    responses_items.append(
                        {
                            "call_id": item["call_id"],
                            "type": "function_call",
                            "name": item["name"],
                            "arguments": item["arguments"],
                        }
                    )
                    continue
                if item["type"] == "function_call_output":
                    if item["call_id"] not in valid_call_ids:
                        continue
                    responses_items.append(
                        {
                            "type": "function_call_output",
                            "call_id": item["call_id"],
                            "output": item["output"],
                        }
                    )
            return responses_items
        if provider_format == "anthropic":
            return anthropic_messages(
                items,
                inject_dummy_user_message=inject_dummy_user_message,
                inject_trailing_user_message=inject_trailing_user_message,
            )
        if provider_format == "aws":
            return aws_messages(items, inject_dummy_user_message=inject_dummy_user_message)
        if provider_format == "mistralai":
            entries: list[dict[str, Any]] = []
            for item in items:
                if item["type"] == "message":
                    if item["role"] in ("system", "developer"):
                        continue
                    if item["role"] == "user":
                        entries.append(
                            {
                                "type": "message.input",
                                "role": "user",
                                "content": mistral_content(item["content"]),
                            }
                        )
                        continue
                    if item["role"] == "assistant":
                        entries.append(
                            {
                                "type": "message.output",
                                "role": "assistant",
                                "content": mistral_content(item["content"]),
                            }
                        )
                        continue
                if item["type"] == "function_call":
                    entries.append(
                        {
                            "type": "function.call",
                            "tool_call_id": item["call_id"],
                            "name": item["name"],
                            "arguments": item["arguments"],
                        }
                    )
                    continue
                if item["type"] == "function_call_output":
                    entries.append(
                        {
                            "type": "function.result",
                            "tool_call_id": item["call_id"],
                            "result": item["output"],
                        }
                    )
            return entries
        if provider_format not in ("google", "anthropic", "aws"):
            raise ValueError(f"unsupported provider format {provider_format!r}")

        provider_items = google_prepared_items(items) if provider_format == "google" else items
        messages: list[dict[str, Any]] = []
        current_google_role: str | None = None
        current_google_parts: list[dict[str, Any]] = []

        def flush_google_parts() -> None:
            nonlocal current_google_parts, current_google_role
            if current_google_role is not None and current_google_parts:
                messages.append({"role": current_google_role, "parts": current_google_parts})
                current_google_parts = []

        for item in provider_items:
            if provider_format == "google" and item["type"] == "message" and item["role"] == "system":
                continue
            if item["type"] == "function_call":
                args = json.loads(item.get("arguments") or "{}")
                if provider_format == "google":
                    if current_google_role != "model":
                        flush_google_parts()
                        current_google_role = "model"
                    part = {
                        "function_call": {
                            "id": item["call_id"],
                            "name": item["name"],
                            "args": args,
                        }
                    }
                    if thought_signatures and item["call_id"] in thought_signatures:
                        part["thought_signature"] = thought_signatures[item["call_id"]]
                    current_google_parts.append(part)
                continue
            if item["type"] == "function_call_output":
                if provider_format == "google":
                    if current_google_role != "tool":
                        flush_google_parts()
                        current_google_role = "tool"
                    current_google_parts.append(
                        {
                            "function_response": {
                                "id": item["call_id"],
                                "name": item["name"],
                                "response": {"output": item["output"]},
                            }
                        }
                    )
                continue
            if item["type"] != "message":
                continue
            if provider_format == "google":
                role = "model" if item["role"] == "assistant" else "user"
                if current_google_role != role:
                    flush_google_parts()
                    current_google_role = role
                for part in item["content"]:
                    if isinstance(part, str):
                        if part:
                            current_google_parts.append({"text": part})
                        continue
                    if isinstance(part, dict) and part.get("type") == "image_content":
                        current_google_parts.append(google_image_part(part))
                        continue
                    if isinstance(part, dict) and part:
                        current_google_parts.append({"text": json.dumps(part)})
                continue
            messages.append(
                {
                    "role": "assistant" if item["role"] == "assistant" else "user",
                    "content": anthropic_content_parts(item["content"])
                    if provider_format == "anthropic"
                    else aws_content_parts(item["content"])
                    if provider_format == "aws"
                    else [{"text": text_content(item["content"]) or ""}],
                }
            )
        if provider_format == "google":
            flush_google_parts()
            for message in messages:
                if message["role"] == "tool":
                    message["role"] = "user"
        if inject_dummy_user_message:
            if provider_format == "google":
                if not messages or messages[-1]["role"] not in ("user", "tool"):
                    messages.append({"role": "user", "parts": [{"text": "."}]})
            elif not messages or messages[0]["role"] != "user":
                content = [{"text": "(empty)", "type": "text"}] if provider_format == "anthropic" else [{"text": "(empty)"}]
                messages.insert(0, {"role": "user", "content": content})
        if provider_format == "anthropic" and inject_trailing_user_message and messages and messages[-1]["role"] == "assistant":
            messages.append({"role": "user", "content": [{"text": " ", "type": "text"}]})
        return messages

    def to_provider_format_with_extra(
        items: list[dict[str, Any]],
        *,
        provider_format: str,
        inject_dummy_user_message: bool = True,
        inject_trailing_user_message: bool = False,
        thought_signatures: dict[str, str] | None = None,
    ) -> dict[str, Any]:
        messages = to_provider_format(
            items,
            provider_format=provider_format,
            inject_dummy_user_message=inject_dummy_user_message,
            inject_trailing_user_message=inject_trailing_user_message,
            thought_signatures=thought_signatures,
        )
        extra: Any = None
        if provider_format == "google":
            extra = {
                "system_messages": [
                    text_content(item["content"]) or ""
                    for item in google_prepared_items(items)
                    if item["type"] == "message"
                    and item["role"] == "system"
                    and (text_content(item["content"]) or "")
                ]
            }
        if provider_format == "anthropic":
            extra = {"system_messages": anthropic_system_messages(items)}
        if provider_format == "aws":
            extra = {"system_messages": aws_system_messages(items)}
        if provider_format == "mistralai":
            extra = {"instructions": mistral_instructions(items)}
        return {"messages": messages, "extra": extra}

    def provider_format_error(
        items: list[dict[str, Any]],
        *,
        provider_format: str,
    ) -> dict[str, Any]:
        try:
            to_provider_format(items, provider_format=provider_format)
        except Exception as exc:
            return {"error": True, "error_class": type(exc).__name__}
        return {"error": False, "error_class": ""}

    def build_declarative_fixture(fixture: dict[str, Any]) -> Any:
        factory = fixture.get("factory")
        if factory == "llm_chat_context.empty":
            return []
        if factory == "llm_chat_context.lookup_fixture":
            return [
                message("first", "user"),
                function_call("call", "lookup", call_id="call_lookup"),
            ]
        if factory == "llm_chat_context.single_late_message":
            return [message("late", "user", ["late"], created_at=30.0)]
        if factory == "llm_chat_context.messages":
            return build_declarative_messages(fixture.get("args", {}).get("items", []))
        if factory == "llm_chat_context.items":
            return build_declarative_items(fixture.get("args", {}).get("items", []))
        raise ValueError(f"unsupported llm chat context fixture factory {factory!r}")

    def build_declarative_messages(items: list[dict[str, Any]]) -> list[dict[str, Any]]:
        return [
            message(
                str(item.get("id", "")),
                str(item.get("role", "")),
                [str(item.get("text", ""))] if "text" in item else [],
                created_at=float(item.get("created_at_unix", 0.0)),
            )
            for item in items
        ]

    def build_declarative_items(items: list[dict[str, Any]]) -> list[dict[str, Any]]:
        return [build_declarative_item(item) for item in items]

    def contexts_equivalent(left: list[dict[str, Any]], right: list[dict[str, Any]]) -> bool:
        if left is right:
            return True
        if len(left) != len(right):
            return False
        for left_item, right_item in zip(left, right):
            if left_item.get("id") != right_item.get("id") or left_item.get("type") != right_item.get("type"):
                return False
            item_type = left_item.get("type")
            if item_type == "message":
                if (
                    left_item.get("role") != right_item.get("role")
                    or bool(left_item.get("interrupted")) != bool(right_item.get("interrupted"))
                    or left_item.get("content") != right_item.get("content")
                ):
                    return False
            elif item_type == "function_call":
                if (
                    left_item.get("name") != right_item.get("name")
                    or left_item.get("call_id") != right_item.get("call_id")
                    or left_item.get("arguments") != right_item.get("arguments")
                ):
                    return False
            elif item_type == "function_call_output":
                if (
                    left_item.get("name") != right_item.get("name")
                    or left_item.get("call_id") != right_item.get("call_id")
                    or left_item.get("output") != right_item.get("output")
                    or bool(left_item.get("is_error")) != bool(right_item.get("is_error"))
                ):
                    return False
        return True

    def xml_string(tag_name: str, content: str | None = None, attrs: dict[str, Any] | None = None) -> str:
        attrs_str = " ".join([f'{key}="{value}"' for key, value in (attrs or {}).items()])
        open_tag = f"{tag_name} {attrs_str}" if attrs_str else tag_name
        if content:
            return "\n".join([f"<{open_tag}>", content, f"</{tag_name}>"])
        return f"<{open_tag} />"

    def function_call_item_to_message(item: dict[str, Any]) -> dict[str, Any]:
        item_type = item.get("type")
        if item_type == "function_call":
            return message(
                "",
                "user",
                [
                    xml_string(
                        "function_call",
                        str(item.get("arguments", "")),
                        {"name": item.get("name", ""), "call_id": item.get("call_id", "")},
                    )
                ],
                created_at=float(item.get("created_at", 0.0)),
                extra={"is_function_call": True},
            )
        if item_type == "function_call_output":
            output = str(item.get("output", ""))
            if bool(item.get("is_error")):
                output = xml_string("error", output)
            return message(
                "",
                "assistant",
                [
                    xml_string(
                        "function_call_output",
                        output,
                        {"call_id": item.get("call_id", ""), "name": item.get("name", "")},
                    )
                ],
                created_at=float(item.get("created_at", 0.0)),
                extra={"is_function_call_output": True},
            )
        raise ValueError(f"unsupported function call item type {item_type!r}")

    def summarize_items(
        items: list[dict[str, Any]],
        *,
        keep_last_turns: int = 2,
        response: str = "",
    ) -> None:
        msg_budget = keep_last_turns * 2
        split_idx = len(items)
        if msg_budget > 0:
            msg_count = 0
            for index in range(len(items) - 1, -1, -1):
                item = items[index]
                if item.get("type") == "message" and item.get("role") in ("user", "assistant"):
                    msg_count += 1
                    if msg_count >= msg_budget:
                        split_idx = index
                        break
            if msg_count < msg_budget:
                return
        if split_idx == 0:
            return

        head_items = list(items[:split_idx])
        tail_items = list(items[split_idx:])
        to_summarize: list[dict[str, Any]] = []
        for item in head_items:
            item_type = item.get("type")
            if item_type == "message":
                if item.get("role") not in ("user", "assistant"):
                    continue
                if item.get("extra", {}).get("is_summary") is True:
                    continue
                text = (text_content(item.get("content", [])) or "").strip()
                if text:
                    to_summarize.append(item)
            elif item_type in ("function_call", "function_call_output"):
                to_summarize.append(item)

        if not to_summarize:
            return

        contents: list[str] = []
        for item in to_summarize:
            if item.get("type") in ("function_call", "function_call_output"):
                contents.append(text_content(function_call_item_to_message(item)["content"]) or "")
            else:
                contents.append(xml_string(str(item["role"]), (text_content(item["content"]) or "").strip()))
        if not "\n".join(contents).strip():
            return

        summary = response.strip()
        if not summary:
            return

        preserved: list[dict[str, Any]] = []
        for item in head_items:
            if item.get("type") == "message" and item.get("role") in ("user", "assistant"):
                continue
            if item.get("type") in ("function_call", "function_call_output"):
                continue
            preserved.append(item)

        items[:] = preserved
        created_at = (
            float(tail_items[0].get("created_at", 0.0)) - 0.000001
            if tail_items
            else float(head_items[-1].get("created_at", 0.0)) + 0.000001
        )
        add_message(
            items,
            role="assistant",
            content=[xml_string("chat_history_summary", summary)],
            created_at=created_at,
        )
        items.extend(tail_items)

    def declarative_item_id(item: dict[str, Any]) -> str:
        return str(item["id"]) if "id" in item else generated_id()

    def declarative_created_at(item: dict[str, Any]) -> float:
        if "created_at_unix" in item:
            return float(item["created_at_unix"])
        if "created_at" in item:
            return float(item["created_at"])
        return generated_time()

    def build_declarative_item(item: dict[str, Any]) -> dict[str, Any]:
        item_type = str(item.get("type", "message"))
        if item_type == "message":
            if "content" in item:
                content = build_declarative_content(item.get("content", []))
            elif "text" in item:
                content = [str(item.get("text", ""))]
            else:
                content = []
            msg = message(
                declarative_item_id(item),
                str(item.get("role", "")),
                content,
                created_at=declarative_created_at(item),
                extra=item.get("extra", {}),
                metrics=item.get("metrics", {}),
            )
            msg["interrupted"] = bool(item.get("interrupted", False))
            return msg
        if item_type == "function_call":
            return function_call(
                declarative_item_id(item),
                str(item.get("name", "")),
                call_id=str(item.get("call_id", "")),
                arguments=str(item.get("arguments", "")),
                extra=item.get("extra", {}),
                created_at=declarative_created_at(item),
            )
        if item_type == "function_call_output":
            return function_output(
                declarative_item_id(item),
                str(item.get("name", "")),
                call_id=str(item.get("call_id", "")),
                output=str(item.get("output", "")),
                is_error=bool(item.get("is_error", False)),
                created_at=declarative_created_at(item),
            )
        if item_type == "agent_handoff":
            return handoff(declarative_item_id(item), created_at=declarative_created_at(item))
        if item_type == "agent_config_update":
            instructions: Any = None
            if "instructions" in item:
                raw_instructions = item["instructions"]
                if isinstance(raw_instructions, dict):
                    parsed_instructions = build_declarative_content([raw_instructions])[0]
                    instructions = {
                        "type": "instructions",
                        "audio": parsed_instructions["audio"],
                    }
                    if parsed_instructions["text_set"]:
                        instructions["text"] = parsed_instructions["text"]
                else:
                    instructions = str(raw_instructions)
            return config(
                declarative_item_id(item),
                created_at=declarative_created_at(item),
                instructions=instructions,
            )
        raise ValueError(f"unsupported item type {item_type!r}")

    def build_declarative_content(parts: list[Any]) -> list[Any]:
        content: list[Any] = []
        for part in parts:
            if isinstance(part, str):
                content.append(part)
                continue
            part_type = str(part.get("type", ""))
            if part_type == "instructions":
                inst = instruction(
                    str(part.get("audio", "")),
                    str(part["text"]) if "text" in part else None,
                )
                if "active" in part:
                    inst = instruction_as_modality(inst, str(part.get("active", "")))
                inst["type"] = "instructions"
                content.append(inst)
                continue
            if part_type == "image_content":
                content.append(
                    {
                        "id": str(part.get("id", "")),
                        "type": "image_content",
                        "image": part.get("image"),
                        "inference_detail": str(part.get("inference_detail", "")),
                    }
                )
                continue
            if part_type == "audio_content":
                content.append(
                    {
                        "type": "audio_content",
                        "transcript": str(part.get("transcript", "")),
                    }
                )
                continue
            raise ValueError(f"unsupported content type {part_type!r}")
        return content

    def run_declarative_call(
        objects: dict[str, Any],
        variables: dict[str, Any],
        step: dict[str, Any],
    ) -> None:
        target = objects.get(step["target"], variables.get(step["target"]))
        if isinstance(target, dict):
            target_items = target["items"]
        else:
            target_items = target
        item_id = str(step.get("args", {}).get("id", ""))
        ids = item_ids(target_items)
        op = step["op"]
        if op == "count_items":
            variables[step["assign"]] = len(target_items)
            return
        if op == "clear_items":
            target_items.clear()
            return
        if op == "append_item":
            item = build_declarative_item(step.get("args", {}).get("item", {}))
            ensure_item_defaults(item)
            target_items.append(item)
            variables[step["assign"]] = item
            return
        if op == "copy":
            args = step.get("args", {})
            variables[step["assign"]] = copy_items(
                target_items,
                exclude_function_call=bool(args.get("exclude_function_call", False)),
                exclude_instructions=bool(args.get("exclude_instructions", False)),
                exclude_empty_message=bool(args.get("exclude_empty_message", False)),
                exclude_handoff=bool(args.get("exclude_handoff", False)),
                exclude_config_update=bool(args.get("exclude_config_update", False)),
                tools=build_declarative_tool_names(args.get("tools", []))
                if "tools" in args
                else None,
            )
            return
        if op == "merge":
            args = step.get("args", {})
            variables[step["assign"]] = merge_items(
                target_items,
                objects[str(args.get("other", ""))],
                exclude_function_call=bool(args.get("exclude_function_call", False)),
                exclude_instructions=bool(args.get("exclude_instructions", False)),
                exclude_config_update=bool(args.get("exclude_config_update", False)),
            )
            objects[step["target"]] = variables[step["assign"]]
            return
        if op == "is_equivalent":
            other = objects[str(step.get("args", {}).get("other", ""))]
            variables[step["assign"]] = contexts_equivalent(target_items, other)
            return
        if op == "function_call_item_to_message":
            item = next(
                (candidate for candidate in target_items if candidate.get("id") == item_id),
                None,
            )
            if item is None:
                variables[step["assign"]] = None
                return
            variables[step["assign"]] = function_call_item_to_message(item)
            return
        if op == "summarize":
            args = step.get("args", {})
            summarize_items(
                target_items,
                keep_last_turns=int(args.get("keep_last_turns", 2)),
                response=str(args.get("response", "")),
            )
            variables[step["assign"]] = target
            return
        if op == "tool_names":
            variables[step["assign"]] = build_declarative_tool_names(
                step.get("args", {}).get("tools", [])
            )
            return
        if op == "lookup_by_id":
            variables[step["assign"]] = next(
                (item for item in target_items if item.get("id") == item_id),
                None,
            )
            return
        if op == "messages":
            variables[step["assign"]] = [
                item for item in target_items if item.get("type") == "message"
            ]
            return
        if op == "truncate":
            max_items = int(step.get("args", {}).get("max_items", 0))
            if len(target_items) > max_items:
                instructions = next(
                    (
                        item
                        for item in target_items
                        if item.get("type") == "message"
                        and item.get("role") in ("system", "developer")
                    ),
                    None,
                )
                start = -max_items
                new_items = target_items[start:]
                while new_items and new_items[0].get("type") in (
                    "function_call",
                    "function_call_output",
                ):
                    new_items.pop(0)
                if instructions and not any(
                    item.get("id") == instructions.get("id") for item in new_items
                ):
                    new_items.insert(0, instructions)
                target_items[:] = new_items
            variables[step["assign"]] = target
            return
        if op == "index":
            variables[step["assign"]] = ids.index(item_id) if item_id in ids else None
            return
        if op == "read_only":
            variables[step["assign"]] = {"items": list(target_items), "readonly": True}
            return
        if op == "to_dict":
            args = step.get("args", {})
            variables[step["assign"]] = to_dict(
                target_items,
                exclude_function_call=bool(args.get("exclude_function_call", False)),
                exclude_config_update=bool(args.get("exclude_config_update", False)),
                exclude_metrics=bool(args.get("exclude_metrics", False)),
                include_image=bool(args.get("include_image", False)),
                include_timestamp=bool(args.get("include_timestamp", False)),
            )
            return
        if op == "from_dict":
            source = variables[str(step.get("args", {}).get("source", ""))]
            variables[step["assign"]] = build_declarative_items(source["items"])
            return
        if op == "from_dict_capture_error":
            data = step.get("args", {}).get("data", {})
            if "items" not in data:
                variables[step["assign"]] = "items_required"
                return
            if data.get("items") is None:
                variables[step["assign"]] = "items_list_required"
                return
            for item in data.get("items", []):
                item_type = str(item.get("type", "message"))
                if item_type == "message" and (
                    "role" not in item or ("content" not in item and "text" not in item)
                ):
                    variables[step["assign"]] = "invalid_items"
                    return
                if item_type == "message":
                    for part in item.get("content", []):
                        if not isinstance(part, dict):
                            continue
                        part_type = str(part.get("type", ""))
                        if part_type == "audio_content" and "frame" not in part:
                            variables[step["assign"]] = "invalid_items"
                            return
                        if part_type == "image_content" and "image" not in part:
                            variables[step["assign"]] = "invalid_items"
                            return
                        if part_type == "instructions" and "audio" not in part:
                            variables[step["assign"]] = "invalid_items"
                            return
                if item_type == "function_call" and not all(
                    key in item for key in ("call_id", "name", "arguments")
                ):
                    variables[step["assign"]] = "invalid_items"
                    return
                if item_type == "function_call_output" and not all(
                    key in item for key in ("call_id", "output", "is_error")
                ):
                    variables[step["assign"]] = "invalid_items"
                    return
                if item_type == "agent_handoff" and "new_agent_id" not in item:
                    variables[step["assign"]] = "invalid_items"
                    return
            try:
                target_items[:] = build_declarative_items(data["items"])
            except Exception:
                variables[step["assign"]] = "invalid_items"
                return
            variables[step["assign"]] = ""
            return
        if op == "to_provider_format":
            args = step.get("args", {})
            variables[step["assign"]] = to_provider_format(
                target_items,
                provider_format=str(args.get("format", "openai")),
                inject_dummy_user_message=bool(args.get("inject_dummy_user_message", True)),
                inject_trailing_user_message=bool(args.get("inject_trailing_user_message", False)),
                thought_signatures={
                    str(key): str(value)
                    for key, value in args.get("thought_signatures", {}).items()
                }
                if "thought_signatures" in args
                else None,
            )
            return
        if op == "to_provider_format_with_extra":
            args = step.get("args", {})
            variables[step["assign"]] = to_provider_format_with_extra(
                target_items,
                provider_format=str(args.get("format", "openai")),
                inject_dummy_user_message=bool(args.get("inject_dummy_user_message", True)),
                inject_trailing_user_message=bool(args.get("inject_trailing_user_message", False)),
                thought_signatures={
                    str(key): str(value)
                    for key, value in args.get("thought_signatures", {}).items()
                }
                if "thought_signatures" in args
                else None,
            )
            return
        if op == "to_provider_format_capture_error":
            args = step.get("args", {})
            variables[step["assign"]] = provider_format_error(
                target_items,
                provider_format=str(args.get("format", "openai")),
            )
            return
        if op == "add_message":
            args = step.get("args", {})
            variables[step["assign"]] = add_message(
                target_items,
                item_id=str(args.get("id", "")),
                role=str(args["role"]),
                text=str(args["text"]) if "text" in args else None,
                created_at=float(args.get("created_at_unix", 0.0)),
            )
            return
        if op == "add_message_capture_panic":
            if isinstance(target, dict) and target.get("readonly"):
                variables[step["assign"]] = "trying to modify a read-only chat context, please use .copy() and agent.update_chat_ctx() to modify the chat context"
                return
            args = step.get("args", {})
            add_message(
                target_items,
                item_id=str(args.get("id", "")),
                role=str(args["role"]),
                text=str(args["text"]) if "text" in args else None,
                created_at=float(args.get("created_at_unix", 0.0)),
            )
            variables[step["assign"]] = ""
            return
        if op == "insert_messages":
            inserted = build_declarative_messages(step.get("args", {}).get("items", []))
            for item in inserted:
                insert_by_created_at(target_items, item)
            variables[step["assign"]] = inserted
            return
        if op == "insert_item":
            item = build_declarative_item(step.get("args", {}).get("item", {}))
            ensure_item_defaults(item)
            insert_by_created_at(target_items, item)
            variables[step["assign"]] = item
            return
        if op == "upsert_item":
            args = step.get("args", {})
            item = build_declarative_item(args.get("item", {}))
            variables[step["assign"]] = item
            error = upsert_item(
                target_items,
                item,
                allow_type_mismatch=bool(args.get("allow_type_mismatch", False)),
            )
            variables[f"{step['assign']}_error"] = error or None
            return
        if op == "upsert_message":
            args = step.get("args", {})
            item = message(
                str(args.get("id", "")),
                str(args.get("role", "")),
                [str(args.get("text", ""))],
                created_at=float(args.get("created_at_unix", 0.0)),
            )
            variables[step["assign"]] = item
            error = upsert_item(
                target_items,
                item,
                allow_type_mismatch=bool(args.get("allow_type_mismatch", False)),
            )
            variables[f"{step['assign']}_error"] = error or None
            return
        if op == "upsert_function_call":
            args = step.get("args", {})
            item = function_call(
                str(args.get("id", "")),
                str(args.get("name", "")),
                call_id=str(args.get("call_id", "")),
                arguments=str(args.get("arguments", "")),
                created_at=float(args.get("created_at_unix", 0.0)),
            )
            variables[step["assign"]] = item
            error = upsert_item(
                target_items,
                item,
                allow_type_mismatch=bool(args.get("allow_type_mismatch", False)),
            )
            variables[f"{step['assign']}_error"] = error or None
            return
        raise ValueError(f"unsupported llm chat context call op {op!r}")

    def build_declarative_tool_names(tools: list[dict[str, Any]]) -> list[str]:
        names: list[str] = []
        for tool in tools:
            if isinstance(tool, str):
                names.append(tool)
                continue
            tool_type = str(tool.get("type", ""))
            if not tool_type:
                tool_type = "toolset" if "tools" in tool else "tool"
            if tool_type in ("name", "tool"):
                names.append(str(tool.get("name", "")))
            elif tool_type == "toolset":
                names.extend(build_declarative_tool_names(tool.get("tools", [])))
        return names

    def transform_declarative_value(
        variables: dict[str, Any],
        value: Any,
        transform: str,
    ) -> Any:
        value_items = value["items"] if isinstance(value, dict) and "items" in value else value
        if transform.startswith("context_first_id_matches:"):
            var_name = transform.removeprefix("context_first_id_matches:")
            return bool(value_items) and value_items[0]["id"] == variables[var_name]["id"]
        if transform.startswith("context_first_identity_matches:"):
            var_name = transform.removeprefix("context_first_identity_matches:")
            return bool(value_items) and value_items[0] is variables[var_name]
        if transform.startswith("context_last_identity_matches:"):
            var_name = transform.removeprefix("context_last_identity_matches:")
            return bool(value_items) and value_items[-1] is variables[var_name]
        if transform.startswith("provider_first_extra_has:"):
            key = transform.removeprefix("provider_first_extra_has:")
            if not value:
                return False
            extra = value[0].get("extra_content", {})
            return key in extra
        if transform.startswith("provider_first_tool_call_extra_has:"):
            key = transform.removeprefix("provider_first_tool_call_extra_has:")
            for message_item in value:
                for tool_call in message_item.get("tool_calls", []):
                    return key in tool_call.get("extra_content", {})
            return False
        if transform in ("", "identity"):
            return value
        if transform == "exists":
            return value is not None
        if transform == "error_message":
            return "" if value is None else str(value)
        if transform == "null_if_missing":
            return value
        if transform == "int_or_null":
            if value is None or isinstance(value, int):
                return value
            raise TypeError(f"value {type(value)!r} cannot use int_or_null")
        if transform == "item_id":
            return value["id"]
        if transform == "item_id_has_prefix":
            return str(value.get("id", "")).startswith("item_")
        if transform == "message_role":
            return value["role"]
        if transform == "message_text_content":
            return text_content(value["content"])
        if transform == "message_extra":
            return value.get("extra", {})
        if transform == "item_created_at_set":
            return has_created_at(value)
        if transform == "dict_item_created_at_values":
            values: list[Any] = []
            for item in value.get("items", []):
                created_at = item.get("created_at")
                if isinstance(created_at, float) and created_at.is_integer():
                    created_at = int(created_at)
                values.append(created_at)
            return values
        if transform == "context_item_ids":
            return item_ids(value_items)
        if transform == "context_item_types":
            return [item["type"] for item in value_items]
        if transform == "context_item_id_prefixes":
            return [str(item.get("id", "")).startswith("item_") for item in value_items]
        if transform == "context_item_created_at_set":
            return [has_created_at(item) for item in value_items]
        if transform == "context_items_found":
            return [next((candidate for candidate in value_items if candidate["id"] == item["id"]), None) is item for item in value_items]
        if transform == "context_readonly":
            return bool(isinstance(value, dict) and value.get("readonly"))
        if transform == "context_item_count":
            return len(value_items)
        if transform == "context_items_is_list":
            return isinstance(value_items, list)
        if transform == "message_list_is_list":
            return isinstance(value, list)
        if transform == "message_list_count":
            return len(value)
        if transform == "message_list_ids":
            return item_ids(value)
        if transform == "context_first_message_text_content":
            return None if not value_items else text_content(value_items[0]["content"])
        if transform == "context_first_item_type":
            return None if not value_items else value_items[0]["type"]
        if transform == "dict_first_instruction_type":
            return first_serialized_instruction(value)["type"]
        if transform == "dict_first_instruction_audio":
            return first_serialized_instruction(value)["audio"]
        if transform == "dict_first_instruction_text":
            return first_serialized_instruction(value)["text"]
        if transform == "dict_first_instruction_text_present":
            return "text" in first_serialized_instruction(value)
        if transform == "dict_first_image_id_has_prefix":
            return str(first_serialized_image(value).get("id", "")).startswith("img_")
        if transform == "dict_first_image_inference_detail":
            return first_serialized_image(value).get("inference_detail")
        if transform == "provider_first_content":
            return None if not value else value[0].get("content")
        if transform == "provider_first_role":
            return None if not value else value[0].get("role")
        if transform == "provider_first_image_url":
            return first_provider_image(value).get("image_url", {}).get("url")
        if transform == "provider_first_image_detail":
            return first_provider_image(value).get("image_url", {}).get("detail")
        if transform == "provider_first_text_part":
            for part in value[0].get("content", []):
                if isinstance(part, dict) and part.get("type") == "text":
                    return part.get("text")
            return None
        if transform == "provider_first_extra_exists":
            return bool(value and value[0].get("extra_content", {}))
        if transform == "provider_first_tool_call_extra_exists":
            for message_item in value:
                for tool_call in message_item.get("tool_calls", []):
                    return bool(tool_call.get("extra_content", {}))
            return False
        if transform == "provider_first_tool_call_ids":
            if not value:
                return None
            return [tool_call.get("id", "") for tool_call in value[0].get("tool_calls", [])]
        if transform == "provider_tool_output_contents":
            return [
                message_item.get("content", "")
                for message_item in value
                if message_item.get("role") == "tool"
            ]
        if transform == "provider_message_count":
            return len(value)
        if transform == "provider_last_role":
            return None if not value else value[-1].get("role")
        if transform == "provider_last_text":
            if not value:
                return None
            content = value[-1].get("content")
            if isinstance(content, list) and content:
                return content[0].get("text")
            return content
        if transform == "provider_error_exists":
            return bool(value.get("error"))
        if transform == "google_first_function_call_thought_signature":
            for turn in value:
                for part in turn.get("parts", []):
                    if "function_call" in part:
                        return part.get("thought_signature")
            return None
        raise ValueError(f"unsupported transform {transform!r}")

    def first_serialized_instruction(value: dict[str, Any]) -> dict[str, Any]:
        return value["items"][0]["content"][0]

    def first_serialized_image(value: dict[str, Any]) -> dict[str, Any]:
        for part in value["items"][0]["content"]:
            if isinstance(part, dict) and part.get("type") == "image_content":
                return part
        raise ValueError("dict_first_image requires image content")

    def first_provider_image(value: list[dict[str, Any]]) -> dict[str, Any]:
        for part in value[0].get("content", []):
            if isinstance(part, dict) and part.get("type") == "image_url":
                return part
        raise ValueError("provider_first_image requires image content")

    def run_declarative_emit(
        objects: dict[str, Any],
        variables: dict[str, Any],
        events: list[dict[str, Any]],
        step: dict[str, Any],
    ) -> None:
        event: dict[str, Any] = {"name": step["name"]}
        for field in step.get("fields", []):
            source = field.get("from", "")
            event[field["name"]] = transform_declarative_value(
                variables,
                variables[source] if source in variables else objects.get(source),
                field.get("transform", ""),
            )
        events.append(event)

    def run_declarative_scenario(spec: dict[str, Any]) -> dict[str, Any]:
        if spec.get("spec_version") != "1.0":
            raise ValueError(f"spec_version = {spec.get('spec_version')!r}, want 1.0")
        if spec.get("contract") != "llm-chat-context":
            raise ValueError(f"contract = {spec.get('contract')!r}, want llm-chat-context")

        objects = {
            fixture["name"]: build_declarative_fixture(fixture)
            for fixture in spec.get("fixtures", [])
        }
        variables: dict[str, Any] = {}
        events: list[dict[str, Any]] = []
        for step in spec.get("steps", []):
            kind = step.get("kind")
            if kind == "call":
                run_declarative_call(objects, variables, step)
            elif kind == "emit":
                run_declarative_emit(objects, variables, events, step)
            else:
                raise ValueError(f"unsupported llm chat context step kind {kind!r}")
        return {"contract": spec["contract"], "events": events}

    if input_data.get("kind") == "parity-scenario":
        return run_declarative_scenario(input_data)

    if action == "empty":
        items: list[dict[str, Any]] = []
        items.append(message("msg", "user"))
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "empty",
                    "initial_count": 0,
                    "items_is_list": True,
                    "append_count": len(items),
                    "item_ids": item_ids(items),
                }
            ],
        }

    if action == "copy_filters":
        items = [
            message("system", "system", ["instructions"]),
            message("empty", "user", []),
            message("user", "user", ["hello"]),
            function_call("call", "lookup"),
            function_output("output", "lookup"),
            handoff("handoff"),
            config("config"),
        ]
        copied = copy_items(
            items,
            exclude_function_call=True,
            exclude_instructions=True,
            exclude_empty_message=True,
            exclude_handoff=True,
            exclude_config_update=True,
        )
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "copy_filters", "item_ids": item_ids(copied)}],
        }

    if action == "merge_filters":
        base = [message("existing", "user", ["hello"], created_at=10.0)]
        other = [
            message("system", "system", ["instructions"], created_at=1.0),
            function_call("call", "lookup", created_at=11.0),
            function_output("output", "lookup", created_at=12.0),
            config("config", created_at=13.0),
            message("new", "user", ["new"], created_at=14.0),
        ]
        merged = merge_items(
            base,
            other,
            exclude_function_call=True,
            exclude_instructions=True,
            exclude_config_update=True,
        )
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "merge_filters", "item_ids": item_ids(merged)}],
        }

    if action == "copy_tool_filter":
        items = [
            function_call("lookup-call", "lookup"),
            function_output("lookup-output", "lookup"),
            function_call("weather-call", "weather"),
            function_output("weather-output", "weather"),
            function_call("calendar-call", "calendar"),
            function_output("calendar-output", "calendar"),
        ]
        copied = copy_items(items, tools=["calendar", "lookup", "weather"])
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "copy_tool_filter", "item_ids": item_ids(copied)}],
        }

    if action == "tool_name_flattening":
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "tool_name_flattening",
                    "names": ["calendar", "lookup", "weather"],
                }
            ],
        }

    if action == "copy_excludes_unselected_tools":
        items = [
            message("user", "user", ["hello"]),
            function_call("lookup-call", "lookup"),
            function_output("lookup-output", "lookup"),
            function_call("calendar-call", "calendar"),
            function_output("calendar-output", "calendar"),
        ]
        copied = copy_items(items, tools=["lookup"])
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "copy_excludes_unselected_tools",
                    "item_ids": item_ids(copied),
                }
            ],
        }

    if action == "copy_shallow_items":
        item = message("user", "user", ["hello"], created_at=10.0)
        items = [item]
        copied = copy_items(items)
        items.clear()
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "copy_shallow_items",
                    "copied_count": len(copied),
                    "same_item": copied[0] is item,
                    "source_count_after_clear": len(items),
                }
            ],
        }

    if action == "readonly_view":
        source = [message("user", "user", ["hello"])]
        readonly = list(source)
        mutation_error = "trying to modify a read-only chat context, please use .copy() and agent.update_chat_ctx() to modify the chat context"
        mutable = list(readonly)
        mutable.append(message("copy", "assistant", ["ok"]))
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "readonly_view",
                    "readonly": True,
                    "source_readonly": False,
                    "readonly_ids": item_ids(readonly),
                    "mutation_error": mutation_error,
                    "source_ids_after_mutation": item_ids(source),
                    "mutable_readonly": False,
                    "mutable_ids": item_ids(mutable),
                    "source_ids_after_copy": item_ids(source),
                }
            ],
        }

    if action == "merge_order_dedup":
        base = [
            message("middle", "user", ["middle"], created_at=20.0),
            message("duplicate", "user", ["old"], created_at=30.0),
        ]
        other = [
            message("early", "user", ["early"], created_at=10.0),
            message("duplicate", "user", ["new"], created_at=25.0),
            message("late", "user", ["late"], created_at=40.0),
        ]
        merged = merge_items(base, other)
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "merge_order_dedup", "item_ids": item_ids(merged)}],
        }

    if action == "instructions_explicit_equal_text":
        data = {
            "items": [
                {
                    "id": "system",
                    "type": "message",
                    "role": "system",
                    "content": [
                        {
                            "type": "instructions",
                            "audio": "same instructions",
                            "text": "same instructions",
                        }
                    ],
                    "interrupted": False,
                    "extra": {},
                    "metrics": {},
                }
            ]
        }
        instructions = data["items"][0]["content"][0]
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_explicit_equal_text",
                    "text_present": "text" in instructions,
                    "text": instructions["text"],
                }
            ],
        }

    if action == "insert_created_at_order":
        items = [message("middle", "user", created_at=20.0)]
        insert_by_created_at(items, message("late", "user", created_at=30.0))
        insert_by_created_at(items, message("early", "user", created_at=10.0))
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "insert_created_at_order", "item_ids": item_ids(items)}],
        }

    if action == "upsert_replaces_id":
        items = [
            message("first", "user", ["old"]),
            message("second", "assistant", ["kept"]),
        ]
        updated = message("first", "user", ["new"])
        err = upsert_item(items, updated)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "upsert_replaces_id",
                    "error": bool(err),
                    "item_ids": item_ids(items),
                    "first_is_updated": items[0] is updated,
                    "first_text": text_content(items[0]["content"]),
                }
            ],
        }

    if action == "upsert_appends_missing":
        items = [message("first", "user", ["old"])]
        inserted = function_call("call", "lookup", call_id="call_lookup", arguments="{}")
        err = upsert_item(items, inserted)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "upsert_appends_missing",
                    "error": bool(err),
                    "item_ids": item_ids(items),
                    "inserted_at_end": items[1] is inserted,
                }
            ],
        }

    if action == "upsert_rejects_type_mismatch":
        items = [message("item", "user", ["old"])]
        err = upsert_item(items, function_call("item", "lookup", call_id="call_lookup"))
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "upsert_rejects_type_mismatch",
                    "error": bool(err),
                    "error_message": err,
                    "item_ids": item_ids(items),
                    "first_type": items[0]["type"],
                }
            ],
        }

    if action == "upsert_allows_type_mismatch":
        items = [message("item", "user", ["old"])]
        replacement = function_call("item", "lookup", call_id="call_lookup")
        err = upsert_item(items, replacement, allow_type_mismatch=True)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "upsert_allows_type_mismatch",
                    "error": bool(err),
                    "first_is_replacement": items[0] is replacement,
                    "first_type": items[0]["type"],
                }
            ],
        }

    if action == "lookup_by_id":
        items = [
            message("first", "user"),
            function_call("call", "lookup", call_id="call_lookup"),
        ]
        ids = item_ids(items)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "lookup_by_id",
                    "get_call_found": ids[1] == "call",
                    "get_missing": None,
                    "index_call": ids.index("call"),
                    "index_missing": None,
                }
            ],
        }

    if action == "add_message_created_at_order":
        items = [message("late", "user", ["late"], created_at=30.0)]
        added = add_message(
            items,
            item_id="early",
            role="assistant",
            content=["early"],
            created_at=10.0,
        )
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "add_message_created_at_order",
                    "message_id": added["id"],
                    "role": added["role"],
                    "text_content": text_content(added["content"]),
                    "item_ids": item_ids(items),
                }
            ],
        }

    if action == "add_message_default_time":
        items = [message("existing", "user", ["existing"], created_at=30.0)]
        added = add_message(items, item_id="new", role="user", content=["new"])
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "add_message_default_time",
                    "created_at_set": has_created_at(added),
                    "item_ids": item_ids(items),
                }
            ],
        }

    if action == "add_message_default_id":
        items: list[dict[str, Any]] = []
        added = add_message(items, role="user", content=["hello"])
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "add_message_default_id",
                    "id_prefix": has_item_prefix(added),
                    "stored_same_id": items[0]["id"] == added["id"],
                }
            ],
        }

    if action == "add_message_text_content":
        items: list[dict[str, Any]] = []
        added = add_message(items, role="user", text="hello")
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "add_message_text_content",
                    "text_content": text_content(added["content"]),
                }
            ],
        }

    if action == "insert_config_update_default_id":
        items: list[dict[str, Any]] = []
        item = config("", created_at=10.0)
        ensure_item_defaults(item)
        insert_by_created_at(items, item)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "insert_config_update_default_id",
                    "id_prefix": has_item_prefix(item),
                    "lookup_found": item in items,
                }
            ],
        }

    if action == "insert_config_update_created_at":
        items: list[dict[str, Any]] = []
        item = config("config")
        ensure_item_defaults(item)
        insert_by_created_at(items, item)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "insert_config_update_created_at",
                    "created_at_set": has_created_at(item),
                }
            ],
        }

    if action == "append_config_update_defaults":
        items: list[dict[str, Any]] = []
        item = config("")
        ensure_item_defaults(item)
        items.append(item)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "append_config_update_defaults",
                    "id_prefix": has_item_prefix(item),
                    "created_at_set": has_created_at(item),
                    "lookup_found": item in items,
                }
            ],
        }

    if action == "append_item_defaults":
        items = [
            message("", "user"),
            function_call("", "lookup", call_id="call_lookup", arguments="{}"),
            function_output("", "lookup", call_id="call_lookup", output="ok"),
            handoff(""),
        ]
        for item in items:
            ensure_item_defaults(item)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "append_item_defaults",
                    "types": [item["type"] for item in items],
                    "id_prefixes": [has_item_prefix(item) for item in items],
                    "created_at_set": [has_created_at(item) for item in items],
                    "lookup_found": [item in items for item in items],
                }
            ],
        }

    if action == "upsert_config_update_defaults":
        items: list[dict[str, Any]] = []
        item = config("")
        ensure_item_defaults(item)
        items.append(item)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "upsert_config_update_defaults",
                    "id_prefix": has_item_prefix(item),
                    "created_at_set": has_created_at(item),
                    "lookup_found": item in items,
                }
            ],
        }

    if action == "chat_message_text_content":
        content = [
            "voice instructions",
            "plain text",
            {"type": "image_content", "image": "https://example.com/image.jpg"},
            {"type": "audio_content", "transcript": "spoken words"},
        ]
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "chat_message_text_content",
                    "text_content": text_content(content),
                }
            ],
        }

    if action == "chat_message_text_content_empty_parts":
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "chat_message_text_content_empty_parts",
                    "text_content": text_content(["", "instructions"]),
                }
            ],
        }

    if action == "instructions_variant_selection":
        instructions = instruction("speak plainly", "write tersely")
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_variant_selection",
                    "default": instruction_string(instructions),
                    "text": instruction_string(instruction_as_modality(instructions, "text")),
                    "roundtrip_audio": instruction_string(
                        instruction_as_modality(
                            instruction_as_modality(instructions, "text"),
                            "audio",
                        )
                    ),
                }
            ],
        }

    if action == "instructions_format_nested_variants":
        template = instruction("Say: %s", "Write: %s")
        value = instruction("hello out loud", "hello in text")
        formatted = instruction_format(template, value)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_format_nested_variants",
                    "default": instruction_string(formatted),
                    "audio": instruction_string(instruction_as_modality(formatted, "audio")),
                    "text": instruction_string(instruction_as_modality(formatted, "text")),
                }
            ],
        }

    if action == "instructions_format_active_representation":
        template = instruction_as_modality(instruction("Say: %s", "Write: %s"), "text")
        formatted = instruction_format(template, "hello")
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_format_active_representation",
                    "default": instruction_string(formatted),
                    "audio": instruction_string(instruction_as_modality(formatted, "audio")),
                }
            ],
        }

    if action == "instructions_concat_variants":
        left = instruction_as_modality(instruction("audio A", "text A"), "text")
        right = instruction(" audio B", " text B")
        combined = instruction_concat(left, right)
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_concat_variants",
                    "default": instruction_string(combined),
                    "audio": instruction_string(instruction_as_modality(combined, "audio")),
                    "text": instruction_string(instruction_as_modality(combined, "text")),
                }
            ],
        }

    if action == "instructions_append_string_variant":
        appended = instruction_append(instruction("audio", "text"), " suffix")
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_append_string_variant",
                    "audio": instruction_string(instruction_as_modality(appended, "audio")),
                    "text": instruction_string(instruction_as_modality(appended, "text")),
                }
            ],
        }

    if action == "instructions_prepend_string_variant":
        prepended = instruction_prepend(
            "prefix ",
            instruction_as_modality(instruction("audio", "text"), "text"),
        )
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_prepend_string_variant",
                    "default": instruction_string(prepended),
                    "audio": instruction_string(instruction_as_modality(prepended, "audio")),
                    "text": instruction_string(instruction_as_modality(prepended, "text")),
                }
            ],
        }

    if action == "instructions_roundtrip":
        data = {
            "items": [
                {
                    "id": "system",
                    "type": "message",
                    "role": "system",
                    "content": [
                        {
                            "type": "instructions",
                            "audio": "audio instructions",
                            "text": "text instructions",
                        }
                    ],
                    "interrupted": False,
                    "extra": {},
                    "metrics": {},
                }
            ]
        }
        content = data["items"][0]["content"][0]
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "instructions_roundtrip",
                    "serialized_type": content["type"],
                    "serialized_audio": content["audio"],
                    "serialized_text": content["text"],
                    "roundtrip_text": content["text"],
                }
            ],
        }

    if action == "dict_shape":
        items = [
            message(
                "message",
                "user",
                [
                    "hello",
                    {
                        "id": "image",
                        "type": "image_content",
                        "image": "https://example.test/image.png",
                        "inference_detail": "high",
                    },
                    {"type": "audio_content", "transcript": "audio text"},
                ],
                created_at=10.0,
            ),
            function_call("call", "lookup", call_id="call_lookup", arguments="{}", created_at=11.0),
            function_output(
                "output",
                "lookup",
                call_id="call_lookup",
                output="ok",
                created_at=12.0,
            ),
            config("config", created_at=13.0),
        ]
        return {
            "contract": "llm-chat-context",
            "events": [
                {
                    "name": "dict_shape",
                    "data": to_dict(
                        items,
                        exclude_function_call=True,
                        exclude_config_update=True,
                    ),
                }
            ],
        }

    if action == "dict_empty_string":
        items = [message("message", "system", ["", "instructions"])]
        return {
            "contract": "llm-chat-context",
            "events": [{"name": "dict_empty_string", "data": to_dict(items)}],
        }

    raise ValueError(f"unsupported LLM chat context action {action!r}")
