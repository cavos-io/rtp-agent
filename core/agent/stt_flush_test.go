package agent

import (
	"context"
	"encoding/json"
	"io"
	"math"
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
	"github.com/cavos-io/rtp-agent/library/telemetry"
)

type flushTestStream struct {
	fakePipelineRecognizeStream
	count    atomic.Int32
	onFlush  func()
	flushErr error
	noAudio  bool
	results  chan *stt.SpeechEvent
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
func (s *flushTestStream) FlushTurnBoundary() (bool, error) {
	err := s.Flush()
	return !s.noAudio && err == nil, err
}
func (s *flushTestStream) Flush() error {
	s.count.Add(1)
	if s.onFlush != nil {
		s.onFlush()
	}
	return s.flushErr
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
	go func() { done <- p.flushSTT(context.Background(), old, func() bool { return true }, nil) }()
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

// Callback offsets and backdated speech anchors from AJ_JsZyYeAWBU9C,
// relative to 18:21:24 WIB. The first final arrives after the next VAD start.
func TestFlushedVADSegmentReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := turnSpanRecorder(t)
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		a.Agent.MinEndpointingDelay, a.Agent.MaxEndpointingDelay = .25, 2.5
		detector := &fakeStreamDetector{}
		a.Agent.TurnDetector = detector
		rt := &a.Session.turnStream
		if err := rt.configure(a.ctx, detector); err != nil {
			t.Fatal(err)
		}
		detector.streams[0].timeout = time.Second
		rt.activate(a)
		base := time.Now()
		at := func(us int) {
			t.Helper()
			d := time.Until(base.Add(time.Duration(us) * time.Microsecond))
			if d < 0 {
				t.Fatal("replay advanced past event", us)
			}
			time.Sleep(d)
			synctest.Wait()
		}
		start := func(callback, anchor int) {
			at(callback)
			a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech, Timestamp: float64(callback) / 1e6, SpeechDuration: float64(callback-anchor) / 1e6})
		}
		end := func(callback, anchor, prediction int, probability float64) {
			at(callback)
			a.OnVADInferenceDone(&vad.VADEvent{Type: vad.VADEventInferenceDone, RawAccumulatedSilence: .25})
			call := <-detector.streams[0].calls
			a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech, Timestamp: float64(callback) / 1e6, SilenceDuration: float64(callback-anchor) / 1e6})
			at(prediction)
			call.reply <- AudioTurnResult{Probability: probability, IsComplete: probability > .5}
			synctest.Wait()
		}
		transcript := func(us int, kind stt.SpeechEventType, text string) {
			at(us)
			stream.results <- &stt.SpeechEvent{Type: kind, ReceivedAt: time.Now(), Alternatives: []stt.SpeechData{{Text: text, Language: "id-ID", Confidence: 1}}}
			if kind == stt.SpeechEventFinalTranscript {
				stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
			}
			synctest.Wait()
		}
		const second = "Ada yang bisa saya bantu hari ini?"
		start(154000, 26416)
		transcript(646964, stt.SpeechEventInterimTranscript, "Halo")
		end(733000, 478006, 797732, .5588073134422302)
		start(993000, 865180)
		transcript(1033001, stt.SpeechEventFinalTranscript, "Halo.")
		transcript(1612739, stt.SpeechEventInterimTranscript, "Ada yang")
		transcript(2147071, stt.SpeechEventInterimTranscript, "Ada yang bisa saya")
		end(2553000, 2297823, 2611069, .9808988571166992)
		transcript(2611796, stt.SpeechEventInterimTranscript, "Ada yang bisa saya bantu hari")
		transcript(2967781, stt.SpeechEventFinalTranscript, second)
		at(3400000)
		if stream.count.Load() != 2 || len(turns) != 2 {
			t.Fatalf("flushes=%d commits=%d", stream.count.Load(), len(turns))
		}
		for _, want := range []struct {
			text               string
			start, stop, final int
			events             []int
		}{{"Halo.", 26416, 478006, 1033001, []int{646964, 1033001}}, {second, 865180, 2297823, 2967781, []int{1612739, 2147071, 2611796, 2967781}}} {
			msg := <-turns
			if msg.TextContent() != want.text {
				t.Fatalf("commit %q, want %q", msg.TextContent(), want.text)
			}
			for k, offset := range map[string]int{"started_speaking_at": want.start, "stopped_speaking_at": want.stop} {
				stamp, ok := msg.Metrics[k].(float64)
				expected := timeToUnixSeconds(base.Add(time.Duration(offset) * time.Microsecond))
				if !ok || math.Abs(stamp-expected) > 1e-6 {
					t.Errorf("%q %s=%v, want %v", want.text, k, msg.Metrics[k], expected)
				}
			}
			found := false
			for _, span := range recorder.Ended() {
				attrs := spanAttributeValues(span.Attributes())
				if span.Name() != "user_turn" || attrs[telemetry.AttrUserTranscript].AsString() != want.text {
					continue
				}
				found = true
				for k, us := range map[string]int{telemetry.AttrTranscriptionDelay: want.final - want.stop, telemetry.AttrEndOfTurnDelay: want.final - want.stop} {
					v, ok := attrs[k]
					if !ok || math.Abs(v.AsFloat64()-float64(us)/1e6) > 1e-6 {
						t.Errorf("%q %s=%v, want %d us", want.text, k, v.AsInterface(), us)
					}
				}
				var events []sttTraceEvent
				if err := json.Unmarshal([]byte(attrs[telemetry.AttrSTTEvents].AsString()), &events); err != nil || len(events) != len(want.events) {
					t.Fatalf("%q STT events %v", want.text, events)
				}
				for i, event := range events {
					expected := timeToUnixSeconds(base.Add(time.Duration(want.events[i]) * time.Microsecond))
					kind := stt.SpeechEventInterimTranscript
					if i == len(events)-1 {
						kind = stt.SpeechEventFinalTranscript
					}
					if event.Type != kind || math.Abs(event.ReceivedAt-expected) > 1e-6 {
						t.Errorf("%q STT event %d = %+v, want %s at %v", want.text, i, event, kind, expected)
					}
				}
				if span.StartTime().Sub(base).Round(time.Microsecond) != time.Duration(want.start)*time.Microsecond || span.EndTime().Sub(base).Round(time.Microsecond) != time.Duration(want.final)*time.Microsecond {
					t.Errorf("%q span %v..%v", want.text, span.StartTime().Sub(base), span.EndTime().Sub(base))
				}
				children := 0
				for _, child := range recorder.Ended() {
					if child.Name() == "user_speaking" && child.Parent().SpanID() == span.SpanContext().SpanID() {
						children++
						if child.StartTime().Sub(base).Round(time.Microsecond) != time.Duration(want.start)*time.Microsecond || child.EndTime().Sub(base).Round(time.Microsecond) != time.Duration(want.stop)*time.Microsecond {
							t.Errorf("%q wrong speaking interval", want.text)
						}
					}
				}
				if children != 1 {
					t.Errorf("%q has %d speaking spans", want.text, children)
				}
			}
			if !found {
				t.Errorf("missing turn %q", want.text)
			}
		}
	})
}

func TestFailedVADFlushKeepsResumedTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		stream.flushErr = io.ErrUnexpectedEOF
		start := &vad.VADEvent{Type: vad.VADEventStartOfSpeech}
		stop := &vad.VADEvent{Type: vad.VADEventEndOfSpeech}
		a.OnStartOfSpeech(start)
		a.OnEndOfSpeech(stop)
		synctest.Wait()
		if stream.count.Load() != 1 {
			t.Fatal("missing flush attempt")
		}
		a.OnStartOfSpeech(start)
		stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: "still speaking", Confidence: 1}}}
		synctest.Wait()
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 0 {
			t.Fatal("failed flush claimed a final during resumed speech")
		}
		a.OnEndOfSpeech(stop)
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 1 {
			t.Fatalf("got %d commits", len(turns))
		}
	})
}

// AJ_4rDwHGfqPAVn: "Adik" was received during playout and released at
// the next VAD start, over a second after its final had arrived.
func TestHeldFinalPrecedesNextVADTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := turnSpanRecorder(t)
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		a.Session.UpdateAgentState(AgentStateSpeaking)
		a.userTurnMu.Lock()
		a.holdSTTWhileAgentSpeaking = true
		a.userTurnMu.Unlock()
		base := time.Now()
		send := func(kind stt.SpeechEventType, text string) {
			stream.results <- &stt.SpeechEvent{Type: kind, ReceivedAt: time.Now(), Alternatives: []stt.SpeechData{{Text: text, Confidence: 1}}}
			synctest.Wait()
		}
		send(stt.SpeechEventInterimTranscript, "Adik")
		time.Sleep(1157 * time.Millisecond)
		send(stt.SpeechEventFinalTranscript, "Adik")
		time.Sleep(1230 * time.Millisecond)
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech, SpeechDuration: .128})
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 1 {
			t.Fatalf("held final still pending after next onset: commits=%d", len(turns))
		}
		first := <-turns
		if first.TextContent() != "Adik" || first.Metrics["transcription_delay"] != nil || first.Metrics["stopped_speaking_at"] != nil {
			t.Fatalf("held turn: %q %+v", first.TextContent(), first.Metrics)
		}
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech})
		time.Sleep(500 * time.Millisecond)
		send(stt.SpeechEventFinalTranscript, "Halo.")
		if len(turns) != 1 {
			t.Fatalf("new turn commits=%d", len(turns))
		}
		second := <-turns
		if second.TextContent() != "Halo." || math.Abs(second.Metrics["transcription_delay"].(float64)-.5) > 1e-6 {
			t.Fatalf("new turn: %q %+v", second.TextContent(), second.Metrics)
		}
		for _, span := range recorder.Ended() {
			attrs := spanAttributeValues(span.Attributes())
			if span.Name() == "user_turn" && attrs[telemetry.AttrUserTranscript].AsString() == "Adik" {
				if span.StartTime().After(base.Add(time.Microsecond)) {
					t.Fatalf("held span starts after its first interim: %v", span.StartTime().Sub(base))
				}
				if _, ok := attrs[telemetry.AttrTranscriptionDelay]; ok {
					t.Fatal("held turn borrowed VAD timing")
				}
				return
			}
		}
		t.Fatal("missing held user_turn")
	})
}

// A final may arrive after the acoustic onset but before its delayed VAD
// callback. The previous flush identifies the segment despite that overlap.
func TestFlushedFinalBeforeResumedVADCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		a.Agent.MinEndpointingDelay = 0.75
		base := time.Now()
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
		time.Sleep(650 * time.Millisecond)
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech, SilenceDuration: .256})
		synctest.Wait()
		if stream.count.Load() != 1 {
			t.Fatal("missing VAD flush")
		}
		time.Sleep(312 * time.Millisecond)
		stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: "Halo.", Confidence: 1}}}
		synctest.Wait()
		time.Sleep(28 * time.Millisecond)
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech, SpeechDuration: .128})
		time.Sleep(800 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 1 {
			t.Fatalf("commits during resumed speech=%d", len(turns))
		}
		msg := <-turns
		if msg.TextContent() != "Halo." || math.Abs(msg.Metrics["transcription_delay"].(float64)-.568) > 1e-6 || math.Abs(msg.Metrics["stopped_speaking_at"].(float64)-timeToUnixSeconds(base.Add(394*time.Millisecond))) > 1e-6 {
			t.Fatalf("previous turn = %q, metrics=%v", msg.TextContent(), msg.Metrics)
		}
	})
}

func TestSTTFlushKeepsSpeechResumedWithinSmartTurnWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := turnSpanRecorder(t)
		a, _, stream, _ := setupFlushTest(t, TurnDetectionModeVAD)
		a.Agent.MinEndpointingDelay, a.Agent.MaxEndpointingDelay = .25, 1
		detector := &fakeStreamDetector{}
		a.Agent.TurnDetector = detector
		runtime := &a.Session.turnStream
		if err := runtime.configure(a.ctx, detector); err != nil {
			t.Fatal(err)
		}
		runtime.activate(a)
		t.Cleanup(func() { _ = runtime.close() })

		var wantEvents []sttTraceEvent
		send := func(kind stt.SpeechEventType, transcript string) {
			now := time.Now()
			wantEvents = append(wantEvents, sttTraceEvent{ReceivedAt: timeToUnixSeconds(now), Type: kind, TranscriptLength: len(transcript)})
			stream.results <- &stt.SpeechEvent{Type: kind, ReceivedAt: now, Alternatives: []stt.SpeechData{{Text: transcript, Confidence: 1}}}
			synctest.Wait()
		}
		firstStart := time.Now()
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
		time.Sleep(650 * time.Millisecond)
		a.OnVADInferenceDone(&vad.VADEvent{Type: vad.VADEventInferenceDone, Timestamp: .65, RawAccumulatedSilence: .25})
		call := nextTurnCall(t, detector.streams[0])
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech, Timestamp: .65, SilenceDuration: .25})
		call.reply <- AudioTurnResult{Probability: .2142, IsComplete: false}
		time.Sleep(249 * time.Millisecond)
		synctest.Wait()
		if stream.count.Load() != 0 {
			t.Fatal("flushed before the 500ms midpoint")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if stream.count.Load() != 1 {
			t.Fatal("missing flush at the midpoint")
		}

		// The callback arrives 540ms after speech ended, with onset at 412ms.
		time.Sleep(40 * time.Millisecond)
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech, Timestamp: .94, SpeechDuration: .128})
		send(stt.SpeechEventInterimTranscript, "book")
		send(stt.SpeechEventFinalTranscript, "book a table")
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if len(a.Session.History().Messages()) != 0 {
			t.Fatal("committed during resumed speech")
		}
		send(stt.SpeechEventInterimTranscript, "for two")
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech, Timestamp: 1.44})
		send(stt.SpeechEventFinalTranscript, "for two tonight")
		time.Sleep(time.Second)
		synctest.Wait()
		const want = "book a table for two tonight"
		messages := a.Session.History().Messages()
		if len(messages) != 1 {
			t.Fatalf("got %d commits, want one", len(messages))
		}
		if got := messages[0].TextContent(); got != want {
			t.Fatalf("committed %q, want %q", got, want)
		}
		startedTurns := 0
		for _, span := range recorder.Started() {
			if span.Name() == "user_turn" {
				startedTurns++
			}
		}
		if startedTurns != 1 {
			t.Fatalf("started %d user_turn spans, want one", startedTurns)
		}
		for _, span := range recorder.Ended() {
			if span.Name() != "user_turn" {
				continue
			}
			attrs := spanAttributeValues(span.Attributes())
			if !span.StartTime().Equal(firstStart) || attrs[telemetry.AttrUserTranscript].AsString() != want {
				t.Fatalf("user_turn started at %v with transcript %q", span.StartTime(), attrs[telemetry.AttrUserTranscript].AsString())
			}
			var events []sttTraceEvent
			if err := json.Unmarshal([]byte(attrs[telemetry.AttrSTTEvents].AsString()), &events); err != nil || !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("user_turn STT events = %v, want %v (error: %v)", events, wantEvents, err)
			}
			var speakingStarts []time.Duration
			for _, child := range recorder.Ended() {
				if child.Name() == "user_speaking" && child.Parent().SpanID() == span.SpanContext().SpanID() {
					speakingStarts = append(speakingStarts, child.StartTime().Sub(firstStart))
				}
			}
			if !reflect.DeepEqual(speakingStarts, []time.Duration{0, 812 * time.Millisecond}) {
				t.Fatalf("user_speaking starts = %v, want [0s 812ms]", speakingStarts)
			}
			return
		}
		t.Fatal("missing ended user_turn span")
	})
}

func TestSilentFlushDoesNotClaimResumedSpeech(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		start := &vad.VADEvent{Type: vad.VADEventStartOfSpeech}
		stop := &vad.VADEvent{Type: vad.VADEventEndOfSpeech}
		a.OnStartOfSpeech(start)
		time.Sleep(150 * time.Millisecond)
		a.OnEndOfSpeech(stop)
		synctest.Wait()
		if stream.count.Load() != 1 {
			t.Fatal("expected a flush for the first segment")
		}
		time.Sleep(200 * time.Millisecond)
		a.OnStartOfSpeech(start)
		stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript}
		stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: "second", Confidence: 1}}}
		synctest.Wait()
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 0 {
			t.Fatal("committed before resumed speech ended")
		}
		a.OnEndOfSpeech(stop)
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(turns) != 1 {
			t.Fatalf("got %d commits, want one", len(turns))
		}
		if text := (<-turns).TextContent(); text != "second" {
			t.Fatalf("committed %q, want second", text)
		}
	})
}

func TestManualCommitAcknowledgesEmptyFinal(t *testing.T) {
	for _, previous := range []string{"", "already final"} {
		synctest.Test(t, func(t *testing.T) {
			a, _, stream, _ := setupFlushTest(t, TurnDetectionModeManual)
			if previous != "" {
				flushTestFinal(a, previous)
			}
			stream.onFlush = func() { stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript} }
			start := time.Now()
			got, err := a.CommitUserTurn(a.ctx, CommitUserTurnOptions{SkipReply: true, TranscriptTimeout: time.Second})
			if err != nil || got != previous || time.Since(start) != 0 {
				t.Fatalf("commit %q after %v: %v", got, time.Since(start), err)
			}
		})
	}
}

func TestManualCommitNoOpFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, _ := setupFlushTest(t, TurnDetectionModeManual)
		stream.noAudio = true
		flushTestFinal(a, "hello")
		start := time.Now()
		got, err := a.CommitUserTurn(a.ctx, CommitUserTurnOptions{SkipReply: true, TranscriptTimeout: time.Second})
		if err != nil || got != "hello" || time.Since(start) != 0 || stream.count.Load() != 1 {
			t.Fatalf("commit %q after %v: %v", got, time.Since(start), err)
		}
	})
}

func TestUnansweredFlushRoutesResumedSpeech(t *testing.T) {
	for _, interim := range []string{"", "noise", "book"} {
		synctest.Test(t, func(t *testing.T) {
			a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
			start := &vad.VADEvent{Type: vad.VADEventStartOfSpeech}
			end := &vad.VADEvent{Type: vad.VADEventEndOfSpeech}
			send := func(kind stt.SpeechEventType, text string) {
				stream.results <- &stt.SpeechEvent{Type: kind, Alternatives: []stt.SpeechData{{Text: text, Confidence: 1}}}
				synctest.Wait()
			}
			a.OnStartOfSpeech(start)
			if interim != "" {
				send(stt.SpeechEventInterimTranscript, interim)
			}
			a.OnEndOfSpeech(end)
			synctest.Wait()
			if stream.count.Load() != 1 {
				t.Fatal("missing first boundary")
			}
			a.OnStartOfSpeech(start)
			send(stt.SpeechEventInterimTranscript, "book a table")
			if a.pendingInterimTranscript != "book a table" {
				t.Fatal("resumed interim did not reach active turn")
			}
			send(stt.SpeechEventFinalTranscript, "book a table for two")
			time.Sleep(time.Second)
			synctest.Wait()
			if len(turns) != 0 {
				t.Fatal("committed during resumed speech")
			}
			a.OnEndOfSpeech(end)
			time.Sleep(time.Second)
			synctest.Wait()
			if len(turns) != 1 || (<-turns).TextContent() != "book a table for two" {
				t.Fatal("wrong final turn")
			}
		})
	}
}

func TestTimedLateFinalWithoutInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, stream, turns := setupFlushTest(t, TurnDetectionModeVAD)
		start := &vad.VADEvent{Type: vad.VADEventStartOfSpeech}
		end := &vad.VADEvent{Type: vad.VADEventEndOfSpeech}
		a.OnStartOfSpeech(start)
		old := timeToUnixSeconds(time.Now())
		time.Sleep(100 * time.Millisecond)
		a.OnEndOfSpeech(end)
		synctest.Wait()
		time.Sleep(200 * time.Millisecond)
		a.OnStartOfSpeech(start)
		stream.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, SpeechStartTime: &old, Alternatives: []stt.SpeechData{{Text: "first", Confidence: 1}}}
		synctest.Wait()
		if len(turns) != 1 || (<-turns).TextContent() != "first" {
			t.Fatal("lost the timestamped late final")
		}
	})
}
