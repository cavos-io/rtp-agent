package agent

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/core/vad"
)

type flushTestStream struct {
	fakePipelineRecognizeStream
	count   atomic.Int32
	onFlush func()
	results chan *stt.SpeechEvent
}

func (s *flushTestStream) Next() (*stt.SpeechEvent, error) {
	select {
	case ev := <-s.results:
		return ev, nil
	case <-s.closedCh:
		return nil, io.EOF
	}
}

func (*flushTestStream) ManualFlush() bool { return true }
func (s *flushTestStream) Flush() error {
	s.count.Add(1)
	if s.onFlush != nil {
		s.onFlush()
	}
	return nil
}

type flushTestSTT struct {
	fakePipelineSTT
	live *flushTestStream
}

func (p *flushTestSTT) Stream(context.Context, string) (stt.RecognizeStream, error) {
	return p.live, nil
}

func setupFlushTest(t *testing.T, mode TurnDetectionMode) (*AgentActivity, *PipelineAgent, *flushTestStream, chan *llm.ChatMessage) {
	t.Helper()
	user := &turnCompletedAgent{Agent: NewAgent("test"), turns: make(chan *llm.ChatMessage, 2)}
	user.TurnDetection = mode
	user.VAD = &fakePipelineVAD{}
	session := NewAgentSession(user, nil, AgentSessionOptions{MinEndpointingDelay: .1, MaxEndpointingDelay: .1})
	stream := &flushTestStream{results: make(chan *stt.SpeechEvent, 1), fakePipelineRecognizeStream: fakePipelineRecognizeStream{closedCh: make(chan struct{})}}
	pipeline := NewPipelineAgent(nil, &flushTestSTT{live: stream}, nil, nil, nil)
	session.Assistant = pipeline
	a := NewAgentActivity(user, session)
	session.activity = a
	ctx, cancel := context.WithCancel(context.Background())
	if err := pipeline.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	t.Cleanup(func() { cancel(); a.Stop(); synctest.Wait() })
	return a, pipeline, stream, user.turns
}
func flushTestFinal(a *AgentActivity, text string) {
	a.OnFinalTranscript(&stt.SpeechEvent{Alternatives: []stt.SpeechData{{Text: text, Language: "en", Confidence: 1}}})
}

func TestManualFlushWaitsForFreshFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, stream, _ := setupFlushTest(t, TurnDetectionModeManual)
		flushTestFinal(a, "first")
		frame := &model.AudioFrame{SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1, Data: []byte{1, 0}}
		p.OnAudioFrame(a.ctx, frame)
		stream.onFlush = func() {
			if len(stream.frames) != 1 {
				t.Error("flush overtook queued audio")
			}
			flushTestFinal(a, "second")
		}
		got, err := a.CommitUserTurn(a.ctx, CommitUserTurnOptions{SkipReply: true})
		if err != nil || got != "first second" || stream.count.Load() != 1 {
			t.Fatalf("commit = %q, %v; flushes = %d", got, err, stream.count.Load())
		}
		p.OnAudioFrame(a.ctx, frame)
		synctest.Wait()
		if len(stream.frames) != 2 {
			t.Fatal("stream did not accept audio after flush")
		}
	})
}

func TestManualFlushSkipsReplacedStream(t *testing.T) {
	p := NewPipelineAgent(nil, &fakePipelineSTT{}, nil, nil, nil)
	old, next := &flushTestStream{}, &flushTestStream{}
	p.sttStream = old
	done := make(chan bool, 1)
	go func() { done <- p.flushSTT(context.Background(), old, func() bool { return true }) }()
	input := <-p.audioInCh
	p.sttStream = next
	input.flush()
	if <-done || old.count.Load() != 0 || next.count.Load() != 0 {
		t.Fatal("delivered stale flush")
	}
}

func TestSTTFlushReferenceScenario(t *testing.T) {
	path := os.Getenv("STT_FLUSH_SCENARIO")
	if path == "" {
		path = "../../scripts/parity-fixtures/stt-flush.json"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct {
		Contract   string `json:"contract"`
		Transcript string `json:"transcript"`
	}
	if err = json.Unmarshal(data, &scenario); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		events := []string{}
		stream.onFlush = func() { events = append(events, "flush") }
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech})
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if stream.count.Load() != 1 || len(turns) != 0 {
			t.Fatalf("before final: flushes %d, commits %d", stream.count.Load(), len(turns))
		}
		events = append(events, "final")
		flushTestFinal(a, scenario.Transcript)
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		select {
		case msg := <-turns:
			events = append(events, "commit "+msg.TextContent())
		default:
			t.Fatal("late final did not commit")
		}
		if !reflect.DeepEqual(events, []string{"flush", "final", "commit " + scenario.Transcript}) || len(turns) != 0 {
			t.Fatalf("events %v", events)
		}
		out, err := json.Marshal(map[string]any{"contract": scenario.Contract, "events": events})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("FLUSH_TRACE %s", out)
	})
}

func TestSTTFlushHalfDelayAndCancellation(t *testing.T) {
	for _, resume := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a, _, stream, _ := setupFlushTest(t, TurnDetectionModeVAD)
			a.Agent.TurnDetector = WrapTextTurnDetector(thresholdTurnDetector{probability: .2})
			stopped := timeToUnixSeconds(time.Now().Add(-20 * time.Millisecond))
			a.runEOUDetection(EndOfTurnInfo{NewTranscript: "first", Language: "en", StoppedSpeakingAt: &stopped, TranscriptConfidence: 1})
			time.Sleep(29 * time.Millisecond)
			synctest.Wait()
			if stream.count.Load() != 0 {
				t.Fatal("flushed before midpoint")
			}
			if resume {
				a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
			}
			time.Sleep(2 * time.Millisecond)
			synctest.Wait()
			if (stream.count.Load() == 1) == resume {
				t.Fatalf("resume=%v flushes=%d", resume, stream.count.Load())
			}
		})
	}
}

func TestManualFlushTimeoutWithRecentFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, _ := setupFlushTest(t, TurnDetectionModeManual)
		flushTestFinal(a, "already final")
		start := time.Now()
		got, err := a.CommitUserTurn(a.ctx, CommitUserTurnOptions{TranscriptTimeout: 80 * time.Millisecond, SkipReply: true})
		if err != nil || got != "already final" || time.Since(start) != 80*time.Millisecond || stream.count.Load() != 1 {
			t.Fatalf("commit %q, %v after %s with %d flushes", got, err, time.Since(start), stream.count.Load())
		}
	})
}

func TestManualModeOnlyExplicitCommitFlushesSTT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeManual)
		sendFinal := func(text string) {
			stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: text, Language: "en", Confidence: 1}}}
		}
		sendFinal("first")
		synctest.Wait()
		if stream.count.Load() != 0 || len(turns) != 0 || !a.pendingFinalTranscriptPresent() {
			t.Fatalf("before explicit commit: flushes=%d turns=%d pending=%v", stream.count.Load(), len(turns), a.pendingFinalTranscriptPresent())
		}
		stream.onFlush = func() { sendFinal("second") }
		start := time.Now()
		got, err := a.Session.CommitUserTurn(a.ctx, CommitUserTurnOptions{})
		synctest.Wait()
		if err != nil || got != "first second" || stream.count.Load() != 1 || len(turns) != 1 || time.Since(start) != 0 {
			t.Fatalf("explicit commit = %q, %v after %s; flushes=%d turns=%d", got, err, time.Since(start), stream.count.Load(), len(turns))
		}
	})
}

func TestManualModeVADPauseDoesNotStartRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _, _ := setupFlushTest(t, TurnDetectionModeManual)
		var calls atomic.Int32
		p.recovery = newSTTRecoveryCoordinator(a.ctx, func() (stt.STT, error) { calls.Add(1); return &recoveryTestSTT{}, nil })
		defer p.recovery.Close()
		p.vadLoop(&fakePipelineVADStream{events: []*vad.VADEvent{{Type: vad.VADEventStartOfSpeech}, {Type: vad.VADEventEndOfSpeech, Frames: recoveryFrames(1)}}})
		time.Sleep(sttRecoveryGrace)
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatalf("manual VAD pause created %d recovery providers", calls.Load())
		}
	})
}

func TestManualModeStopDrainsWithoutFlushingSTT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeManual)
		a.Session.started = true
		flushTestFinal(a, "pending")
		if err := a.Session.Stop(a.ctx); err != nil {
			t.Fatal(err)
		}
		if stream.count.Load() != 0 || len(turns) != 1 {
			t.Fatalf("stop: flushes=%d turns=%d", stream.count.Load(), len(turns))
		}
	})
}
