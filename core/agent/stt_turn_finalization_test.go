package agent

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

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
		start()
		pause(false)
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		select {
		case <-old.ended:
			t.Fatal("incomplete turn was half-closed")
		default:
		}
		start()
		pause(true)
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		select {
		case <-old.ended:
		default:
			t.Fatal("complete turn was not half-closed")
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
}
