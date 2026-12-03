"""Run VAD endpointing before and after a late STT final on the reference runtime."""
import asyncio
import json
from pathlib import Path
import runpy
import sys

root = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(root / "refs/agents/livekit-agents"))
reference = runpy.run_path(str(root / "refs/agents/tests/test_audio_recognition_turn_detection.py"))


async def run(scenario):
    ar = reference["TestSTTFlushAtEOT"]()._recognition()
    ar._turn_detector = None
    ar._turn_detector_stream = None
    events = []

    def flush():
        events.append("flush")
        return True

    def commit(info):
        events.append("commit " + info.new_transcript)
        return False

    ar._stt_pipeline.flush.side_effect = flush
    ar._hooks.on_end_of_turn.side_effect = commit
    chat = reference["_make_chat_ctx_stub"]()
    ar._run_eou_detection(chat, trigger="vad")
    await ar._end_of_turn_task
    events.append("final")
    ar._audio_transcript = scenario["transcript"]
    ar._audio_interim_transcript = ""
    ar._run_eou_detection(chat, trigger="stt")
    await ar._end_of_turn_task
    return {"contract": scenario["contract"], "events": events}


print(json.dumps(asyncio.run(run(json.loads(Path(sys.argv[1]).read_text())))))
