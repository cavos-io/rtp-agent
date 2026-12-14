package agent

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/core/vad"
)

type finalizingTestSTT struct {
	fakePipelineSTT
	creates chan *finalizingTestStream
}

func (*finalizingTestSTT) SupportsTurnFinalization() bool { return true }
func (p *finalizingTestSTT) Stream(ctx context.Context, _ string) (stt.RecognizeStream, error) {
	s := &finalizingTestStream{
		ctx: ctx, fakePipelineRecognizeStream: fakePipelineRecognizeStream{closedCh: make(chan struct{})},
		results: make(chan *stt.SpeechEvent, 8), ended: make(chan struct{}),
	}
	p.creates <- s
	return s, nil
}

type finalizingTestStream struct {
	fakePipelineRecognizeStream
	ctx     context.Context
	results chan *stt.SpeechEvent
	ended   chan struct{}
}

func (s *finalizingTestStream) EndInput() error { close(s.ended); return nil }
func (s *finalizingTestStream) Next() (*stt.SpeechEvent, error) {
	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-s.closedCh:
		return nil, io.EOF
	case result, ok := <-s.results:
		if !ok {
			return nil, io.EOF
		}
		return result, nil
	}
}

func TestTurnFinalizationKeepsIncompleteSpeechAndRoutesLateFinal(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		complete, nativeFinal bool
		empty                 bool
		recovered             string
	}{
		{name: "confirmed", complete: true},
		{name: "incomplete deadline"},
		{name: "native final cancels deadline", nativeFinal: true},
		{name: "empty finalization recognizes turn audio", complete: true, empty: true, recovered: "pesanan apa ya"},
		{name: "empty finalization and empty recognition", complete: true, empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				detector := &fakeStreamDetector{}
				provider := &finalizingTestSTT{creates: make(chan *finalizingTestStream, 4)}
				base := &turnCompletedAgent{Agent: NewAgent("test"), turns: make(chan *llm.ChatMessage, 4)}
				base.VAD, base.STT, base.TurnDetector = &fakePipelineVAD{}, provider, detector
				base.TurnDetection = TurnDetectionModeVAD
				s := NewAgentSession(base, nil, AgentSessionOptions{MinEndpointingDelay: .25, MaxEndpointingDelay: 1})
				pipeline := NewPipelineAgent(nil, provider, nil, nil, nil)
				s.Assistant = pipeline
				a := NewAgentActivity(base, s)
				s.activity = a
				ctx, cancel := context.WithCancel(t.Context())
				if err := pipeline.Start(ctx, s); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cancel(); a.Stop(); synctest.Wait() })
				synctest.Wait()
				if err := s.turnStream.configure(a.ctx, detector); err != nil {
					t.Fatal(err)
				}
				s.turnStream.activate(a)
				start := func() {
					a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
				}
				pause := func(complete bool) {
					time.Sleep(500 * time.Millisecond)
					a.OnVADInferenceDone(&vad.VADEvent{Type: vad.VADEventInferenceDone, RawAccumulatedSilence: .25})
					call := nextTurnCall(t, detector.streams[0])
					a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech, SilenceDuration: .25})
					call.reply <- AudioTurnResult{IsComplete: complete}
					synctest.Wait()
				}
				old := <-provider.creates
				pipeline.OnAudioFrame(ctx, &model.AudioFrame{Data: []byte{2, 0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1})
				time.Sleep(time.Second)
				synctest.Wait()
				start()
				pause(false)
				// VAD reports the end 250 ms after actual speech stops. Audio
				// resumes after a 1.8 s pause, and VAD reports onset 250 ms later.
				time.Sleep(1550 * time.Millisecond)
				pipeline.OnAudioFrame(ctx, &model.AudioFrame{Data: []byte{1, 0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1})
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				select {
				case <-old.ended:
					t.Fatal("incomplete turn was half-closed")
				default:
				}
				start()
				pause(tc.complete)
				if tc.nativeFinal {
					time.Sleep(time.Second)
					old.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: "saya mau bayar besok pagi", Language: "id-ID", Confidence: 1}}}
					synctest.Wait()
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if len(base.turns) != 1 || len(provider.creates) != 0 {
						t.Fatalf("native final produced %d commits and %d replacement streams", len(base.turns), len(provider.creates))
					}
					select {
					case <-old.ended:
						t.Fatal("native final did not cancel finalization")
					default:
					}
					return
				}
				if tc.complete {
					time.Sleep(449 * time.Millisecond)
					synctest.Wait()
					select {
					case <-old.ended:
						t.Fatal("complete turn half-closed before 450 ms from the VAD end")
					default:
					}
					time.Sleep(time.Millisecond)
				} else {
					time.Sleep(2249 * time.Millisecond)
					synctest.Wait()
					select {
					case <-old.ended:
						t.Fatal("incomplete turn half-closed before 2.5 s from speech end")
					default:
					}
					time.Sleep(time.Millisecond)
				}
				synctest.Wait()
				select {
				case <-old.ended:
				default:
					t.Fatal("turn was not half-closed at the deadline")
				}
				if tc.empty {
					close(old.results)
					synctest.Wait()
					<-provider.creates
					fallback := <-provider.creates
					select {
					case <-fallback.ended:
					default:
						t.Fatal("turn audio stream was not half-closed")
					}
					if len(fallback.frames) != 1 {
						t.Fatalf("turn audio stream got %d frames, want 1", len(fallback.frames))
					}
					if tc.recovered != "" {
						fallback.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: tc.recovered, Language: "id-ID", Confidence: 1}}}
					}
					close(fallback.results)
					synctest.Wait()
					if tc.recovered == "" {
						if len(base.turns) != 0 {
							t.Fatalf("got %d commits, want none", len(base.turns))
						}
						return
					}
					if len(base.turns) != 1 {
						t.Fatalf("got %d commits, want one", len(base.turns))
					}
					if got := (<-base.turns).TextContent(); got != tc.recovered {
						t.Fatalf("recovered turn = %q", got)
					}
					return
				}
				start()
				for _, text := range []string{"saya mau bayar", "besok pagi"} {
					old.results <- &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: text, Language: "id-ID", Confidence: 1}}}
				}
				close(old.results)
				synctest.Wait()
				if len(base.turns) != 1 {
					t.Fatalf("got %d commits, want one", len(base.turns))
				}
				if got := (<-base.turns).TextContent(); got != "saya mau bayar besok pagi" {
					t.Fatalf("old turn = %q", got)
				}
				if len(provider.creates) != 1 {
					t.Fatalf("got %d replacement streams, want one", len(provider.creates))
				}
			})
		})
	}
}

func TestTurnFinalizationDrainsChirpContinuationAfterHalo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		detector := &fakeStreamDetector{}
		provider := &finalizingTestSTT{creates: make(chan *finalizingTestStream, 2)}
		base := &batchReplyAgent{turnCompletedAgent{Agent: NewAgent("test"), turns: make(chan *llm.ChatMessage, 2)}}
		base.VAD, base.STT, base.TurnDetector = &fakePipelineVAD{}, provider, detector
		s := NewAgentSession(base, nil, AgentSessionOptions{MinEndpointingDelay: .25, MaxEndpointingDelay: 2.5})
		replies := s.SpeechCreatedEvents()
		transcripts := s.UserInputTranscribedEvents()
		pipeline := NewPipelineAgent(nil, provider, nil, nil, nil)
		s.Assistant = pipeline
		a := NewAgentActivity(base, s)
		s.activity = a
		if err := s.turnStream.configure(a.ctx, detector); err != nil {
			t.Fatal(err)
		}
		s.turnStream.activate(a)
		ctx, cancel := context.WithCancel(t.Context())
		if err := pipeline.Start(ctx, s); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); a.Stop(); _ = s.turnStream.close(); synctest.Wait() })
		old := <-provider.creates

		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
		time.Sleep(300 * time.Millisecond)
		firstEnd := timeToUnixSeconds(time.Now())
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech})
		time.Sleep(400 * time.Millisecond)
		a.OnStartOfSpeech(&vad.VADEvent{Type: vad.VADEventStartOfSpeech})
		old.results <- &stt.SpeechEvent{
			Type: stt.SpeechEventFinalTranscript, SpeechEndTime: &firstEnd,
			Alternatives: []stt.SpeechData{{Text: "Halo.", Language: "id-ID", Confidence: 1}},
		}
		synctest.Wait()
		time.Sleep(time.Second)
		secondEnd := timeToUnixSeconds(time.Now())
		a.OnVADInferenceDone(&vad.VADEvent{Type: vad.VADEventInferenceDone, RawAccumulatedSilence: .2})
		prediction := nextTurnCall(t, detector.streams[0])
		a.OnEndOfSpeech(&vad.VADEvent{Type: vad.VADEventEndOfSpeech})
		prediction.reply <- AudioTurnResult{Probability: .98, IsComplete: true}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(base.turns) != 0 || len(replies) != 0 {
			t.Fatal("replied to Halo while Chirp still had audio to finalize")
		}
		select {
		case <-old.ended:
		default:
			t.Fatal("confirmed turn did not half-close Chirp")
		}

		old.results <- &stt.SpeechEvent{
			Type: stt.SpeechEventFinalTranscript, SpeechEndTime: &secondEnd,
			Alternatives: []stt.SpeechData{{Text: " Ada yang bisa saya bantu hari ini?", Language: "id-ID", Confidence: 1}},
		}
		close(old.results)
		synctest.Wait()
		if len(base.turns) != 1 || len(replies) != 1 || len(transcripts) != 2 {
			t.Fatalf("got %d turns, %d replies and %d transcript events", len(base.turns), len(replies), len(transcripts))
		}
		if got := (<-base.turns).TextContent(); got != "Halo. Ada yang bisa saya bantu hari ini?" {
			t.Fatalf("turn transcript = %q", got)
		}
		for _, want := range []float64{firstEnd, secondEnd} {
			got := <-transcripts
			if got.SpeechEndTime == nil || *got.SpeechEndTime != want {
				t.Fatalf("speech end for %q = %v, want %v", got.Transcript, got.SpeechEndTime, want)
			}
		}
	})
}
