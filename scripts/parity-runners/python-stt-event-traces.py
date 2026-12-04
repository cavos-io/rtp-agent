"""Export transcript arrival metadata from the checked-out Python framework."""
import asyncio
import json
from pathlib import Path
import sys
from unittest.mock import MagicMock

root = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(root / "refs/agents/livekit-agents"))
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from livekit.agents import AgentSession, llm, stt
from livekit.agents.telemetry import set_tracer_provider, tracer
from livekit.agents.voice.audio_recognition import AudioRecognition
from livekit.agents.voice.endpointing import BaseEndpointing


async def main(scenario):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    set_tracer_provider(provider)
    session = AgentSession(vad=None, turn_handling={"turn_detection": "manual"})
    root_span = tracer.start_span("agent_session")
    session._root_span_context = trace.set_span_in_context(root_span)
    hooks = MagicMock()
    hooks.retrieve_chat_ctx.return_value = llm.ChatContext()
    hooks.on_end_of_turn.return_value = True
    ar = AudioRecognition(session, hooks=hooks, endpointing=BaseEndpointing(min_delay=0, max_delay=0),
                          stt=None, vad=None, interruption_detection=None, turn_detection="manual")
    for event in scenario["events"]:
        kind = event["type"]
        if kind == "hold":
            ar._transcript_gate_active = True
        elif kind == "commit":
            ar._flush_held_transcripts()
            ar._run_eou_detection(llm.ChatContext(), trigger="manual")
            await ar._end_of_turn_task
        elif kind == "clear":
            ar._clear_user_turn()
        elif kind == "close":
            await ar._aclose()
        else:
            await ar._on_stt_event(stt.SpeechEvent(
                type=stt.SpeechEventType(kind), created_at=event["received_at"],
                alternatives=[stt.SpeechData(text=text, language="en") for text in event.get("alternatives", [])],
            ))
    root_span.end()
    events = [json.loads(span.attributes["lk.stt.events"]) for span in exporter.get_finished_spans()
              if span.name == "user_turn"]
    print(json.dumps({"contract": scenario["contract"], "events": events}))
    provider.shutdown()


asyncio.run(main(json.loads(Path(sys.argv[1]).read_text())))
