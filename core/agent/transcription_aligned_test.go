package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/tts"
)

// newAlignedTestSynchronizer expects TTS-timed text and plays from a clock the test moves.
func newAlignedTestSynchronizer(rate float64) (*TranscriptSynchronizer, *atomic.Int64) {
	var played atomic.Int64
	syncer := NewTranscriptSynchronizer(rate)
	syncer.ExpectTimedText()
	syncer.SetPlayoutClock(func() time.Duration { return time.Duration(played.Load()) })
	syncer.PushAudio(&model.AudioFrame{SampleRate: 1000, SamplesPerChannel: 3000}) // 3 s pushed
	return syncer, &played
}

func drainTranscript(t *testing.T, syncer *TranscriptSynchronizer) string {
	t.Helper()
	var got string
	deadline := time.After(2 * time.Second)
	for {
		select {
		case text, ok := <-syncer.EventCh():
			if !ok {
				return got
			}
			got += text
		case <-deadline:
			t.Fatal("synchronizer did not close its event channel")
			return got
		}
	}
}

func assertNoTranscriptEvent(t *testing.T, syncer *TranscriptSynchronizer, wait time.Duration) {
	t.Helper()
	select {
	case text := <-syncer.EventCh():
		t.Fatalf("emitted %q before it was due", text)
	case <-time.After(wait):
	}
}

func pushTimedWords(syncer *TranscriptSynchronizer, words ...string) {
	for i, word := range words {
		syncer.PushTimedText(tts.TimedString{Text: word, StartTime: float64(i), EndTime: float64(i) + 0.9})
	}
}

// Aligned words are released only once playout reaches their start, and an interrupt stores
// exactly what was released.
func TestAlignedTranscriptHeldUntilPlayout(t *testing.T) {
	syncer, played := newAlignedTestSynchronizer(0)
	pushTimedWords(syncer, "satu ", "dua ", "tiga ")

	assertNoTranscriptEvent(t, syncer, 150*time.Millisecond) // nothing played yet: "satu " at 0 s is not out
	played.Store(int64(1500 * time.Millisecond))
	time.Sleep(200 * time.Millisecond)
	syncer.Discard()

	if got := drainTranscript(t, syncer); got != "satu dua " {
		t.Fatalf("interrupted aligned transcript = %q, want the two words whose start was played", got)
	}
	if reason := syncer.TimedTextFallback(); reason != "" {
		t.Fatalf("fallback reason = %q, want none on a timed segment", reason)
	}
}

func TestAlignedTranscriptCloseFlushesPlayedOutSegment(t *testing.T) {
	syncer, _ := newAlignedTestSynchronizer(0)
	syncer.PushText("teks asli dari LLM ")
	pushTimedWords(syncer, "satu ", "dua ", "tiga ")

	syncer.Close()

	if got := drainTranscript(t, syncer); got != "satu dua tiga " {
		t.Fatalf("closed aligned transcript = %q, want every timed word and no LLM text", got)
	}
}

// With no TTS text at all, aligned mode must store no less than the paced caption would.
func TestAlignedTranscriptFallsBackToPacedWithoutTimings(t *testing.T) {
	syncer, played := newAlignedTestSynchronizer(4)
	syncer.PushText("satu tiga lima enam ") // 2 syllables per word at 4 syll/s: 2 words per second
	waitForTranscriptBuffer(t, syncer, "satu tiga lima enam ")
	played.Store(int64(time.Second))

	assertNoTranscriptEvent(t, syncer, 250*time.Millisecond) // undecided: the paced caption is held back
	syncer.Discard()

	if got := drainTranscript(t, syncer); got != "satu tiga " {
		t.Fatalf("fallback transcript = %q, want the paced prefix for 1 s played", got)
	}
	if reason := syncer.TimedTextFallback(); reason != "no_tts_text" {
		t.Fatalf("fallback reason = %q, want no_tts_text", reason)
	}
}

func TestAlignedTranscriptFallbackCloseFlushesOriginalText(t *testing.T) {
	syncer, _ := newAlignedTestSynchronizer(4)
	syncer.PushText("satu tiga lima enam ")
	waitForTranscriptBuffer(t, syncer, "satu tiga lima enam ")

	syncer.Close()

	if got := drainTranscript(t, syncer); got != "satu tiga lima enam " {
		t.Fatalf("fallback closed transcript = %q, want the whole original text", got)
	}
}

// Sentence-level TTS text (StreamAdapter: start time only) has no word timing, so it is paced
// like plain text rather than released at its sentence start.
func TestAlignedTranscriptPacesUntimedTTSText(t *testing.T) {
	syncer, played := newAlignedTestSynchronizer(4)
	syncer.PushText("original ")
	syncer.PushTimedText(tts.TimedString{Text: "satu tiga lima enam ", StartTime: 0})
	played.Store(int64(time.Second))
	time.Sleep(250 * time.Millisecond)
	syncer.Discard()

	if got := drainTranscript(t, syncer); got != "satu tiga " {
		t.Fatalf("untimed TTS transcript = %q, want the paced prefix of the TTS text", got)
	}
	if reason := syncer.TimedTextFallback(); reason != "untimed_tts_text" {
		t.Fatalf("fallback reason = %q, want untimed_tts_text", reason)
	}
}

// Timestamps that restart (per-message instead of per-context) would release words early;
// the segment drops to pacing instead.
func TestAlignedTranscriptBackwardTimingFallsBackToPaced(t *testing.T) {
	syncer, played := newAlignedTestSynchronizer(4)
	pushTimedWords(syncer, "satu ", "dua ")
	played.Store(int64(1500 * time.Millisecond))
	time.Sleep(200 * time.Millisecond)
	syncer.PushTimedText(tts.TimedString{Text: "tiga ", StartTime: 0.1, EndTime: 0.5})
	time.Sleep(100 * time.Millisecond)
	syncer.Discard()

	if got := drainTranscript(t, syncer); got != "satu dua " {
		t.Fatalf("backward-timed transcript = %q, want only the words released before the restart", got)
	}
	if reason := syncer.TimedTextFallback(); reason != "timing_backwards" {
		t.Fatalf("fallback reason = %q, want timing_backwards", reason)
	}
}

func TestTranscriptSynchronizerIgnoresTimedTextUnlessExpected(t *testing.T) {
	syncer := NewTranscriptSynchronizer(20)
	syncer.PushText("llm text ")
	syncer.PushTimedText(tts.TimedString{Text: "tts text ", StartTime: 0, EndTime: 0.5})
	waitForTranscriptBuffer(t, syncer, "llm text ")

	syncer.Close()

	if got := drainTranscript(t, syncer); got != "llm text " {
		t.Fatalf("transcript = %q, want plain paced text when timed text is not expected", got)
	}
}

// ElevenLabs sends the last word's timing on a frame-less final message; it must still reach
// the caption, or every aligned reply loses its last word.
func TestPipelineAgentAlignedTranscriptKeepsTimingFromFramelessMessage(t *testing.T) {
	l := &fakeGenerationLLM{stream: &fakeGenerationLLMStream{chunks: []*llm.ChatChunk{
		{Delta: &llm.ChoiceDelta{Content: "Halo, apa kabar?"}},
	}}}
	session := NewAgentSession(NewAgent("test"), nil, AgentSessionOptions{UseTTSAlignedTranscript: true})
	agent := NewPipelineAgent(nil, nil, l, &fakePipelineTTS{
		capabilities: tts.TTSCapabilities{Streaming: true, AlignedTranscript: true},
		stream: &fakePipelineTTSStream{
			frames: []*model.AudioFrame{
				{Data: make([]byte, 4000), SampleRate: 1000, NumChannels: 1, SamplesPerChannel: 2000},
				nil, // final message: timing only
			},
			timedTranscripts: [][]tts.TimedString{
				{{Text: "Halo, ", StartTime: 0.0, EndTime: 0.4}},
				{{Text: "apa kabar?", StartTime: 0.4, EndTime: 1.0}},
			},
		},
	}, llm.NewChatContext())
	agent.session = session
	agent.ctx = context.Background()
	events := session.AgentOutputTranscribedEvents()

	agent.generateReply()

	for deadline := time.After(2 * time.Second); ; {
		select {
		case ev := <-events:
			if !ev.IsFinal {
				continue
			}
			if ev.Transcript != "Halo, apa kabar?" {
				t.Fatalf("final aligned transcript = %q, want the word timed on the frame-less message too", ev.Transcript)
			}
			return
		case <-deadline:
			t.Fatal("no final aligned transcript")
		}
	}
}
