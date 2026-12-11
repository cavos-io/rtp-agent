package agent

import (
	"context"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/core/vad"
)

func newSpeechStartPipeline(mode TurnDetectionMode) (*PipelineAgent, *AgentSession, *AgentActivity) {
	base := NewAgent("test")
	session := NewAgentSession(base, nil, AgentSessionOptions{TurnDetection: mode})
	activity := NewAgentActivity(base, session)
	session.activity = activity
	pipeline := NewPipelineAgent(nil, &fakePipelineSTT{}, nil, nil, llm.NewChatContext())
	pipeline.session = session
	pipeline.ctx = context.Background()
	session.Assistant = pipeline
	return pipeline, session, activity
}

func vadEvents(events ...*vad.VADEvent) *fakePipelineVADStream {
	return &fakePipelineVADStream{events: events}
}

func sttStart(at time.Time) *stt.SpeechEvent {
	value := float64(at.UnixNano()) / 1e9
	return &stt.SpeechEvent{Type: stt.SpeechEventStartOfSpeech, SpeechStartTime: &value}
}

func sawUserSpeaking(events <-chan UserStateChangedEvent) bool {
	for {
		select {
		case ev := <-events:
			if ev.NewState == UserStateSpeaking {
				return true
			}
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
}

func TestLocalVADStartsSpeechBeforeSTT(t *testing.T) {
	for _, mode := range []TurnDetectionMode{TurnDetectionModeSTT, TurnDetectionModeVAD} {
		t.Run(string(mode), func(t *testing.T) {
			p, session, _ := newSpeechStartPipeline(mode)
			session.agentState = AgentStateSpeaking
			events := session.UserStateChangedEvents()
			p.vadLoop(vadEvents(&vad.VADEvent{Type: vad.VADEventStartOfSpeech, SpeechDuration: 0.1}))
			if !sawUserSpeaking(events) {
				t.Fatal("local VAD did not announce speech before an STT event")
			}
		})
	}
}

func TestNativeSTTSpeechStartFollowsTurnMode(t *testing.T) {
	for _, mode := range []TurnDetectionMode{TurnDetectionModeSTT, TurnDetectionModeVAD, TurnDetectionModeManual} {
		t.Run(string(mode), func(t *testing.T) {
			p, _, a := newSpeechStartPipeline(mode)
			at := time.Now().Add(-2 * time.Second)
			p.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{sttStart(at)}})
			if a.isUserSpeaking() != (mode == TurnDetectionModeSTT) {
				t.Fatalf("speaking = %v in mode %s", a.isUserSpeaking(), mode)
			}
			if mode == TurnDetectionModeSTT {
				a.userTurnMu.Lock()
				started := a.userSpeechStartedAt
				a.userTurnMu.Unlock()
				if gap := started.Sub(at); gap < -time.Microsecond || gap > time.Microsecond {
					t.Fatalf("speech start offset from provider timestamp = %v", gap)
				}
				p.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{{Type: stt.SpeechEventEndOfSpeech}}})
				if a.isUserSpeaking() {
					t.Fatal("STT end failed to end speech")
				}
			}
		})
	}
}

func TestAdaptiveInterruptionHoldsNativeSTTBoundaries(t *testing.T) {
	p, session, a := newSpeechStartPipeline(TurnDetectionModeSTT)
	session.agentState = AgentStateSpeaking
	session.Options.InterruptionMode = InterruptionModeAdaptive
	a.adaptiveInterruptionStream = &testInterruptionStream{events: make(chan OverlappingSpeechEvent)}
	a.holdSTTWhileAgentSpeaking = true
	p.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{sttStart(time.Now()), {Type: stt.SpeechEventEndOfSpeech}}})
	if a.isUserSpeaking() || len(a.heldSTTEvents) != 2 {
		t.Fatalf("speaking = %v, held = %d", a.isUserSpeaking(), len(a.heldSTTEvents))
	}
	if a.heldSTTEvents[0].Type != stt.SpeechEventStartOfSpeech || a.heldSTTEvents[1].Type != stt.SpeechEventEndOfSpeech {
		t.Fatal("held boundaries out of order")
	}
}

func TestLocalVADInterruptsActiveSpeechWithoutNativeEvents(t *testing.T) {
	for _, mode := range []TurnDetectionMode{TurnDetectionModeSTT, TurnDetectionModeVAD} {
		t.Run(string(mode), func(t *testing.T) {
			pipeline, session, activity := newSpeechStartPipeline(mode)
			session.Options.MinInterruptionDuration = 0.05
			current := NewSpeechHandle(true, DefaultInputDetails())
			defer current.MarkDone()
			activity.currentSpeech = current
			session.agentState = AgentStateSpeaking
			pipeline.vadLoop(vadEvents(
				&vad.VADEvent{Type: vad.VADEventStartOfSpeech},
				&vad.VADEvent{Type: vad.VADEventInferenceDone, Speaking: true, SpeechDuration: 0.06},
			))
			waitForInterrupted(t, current)
		})
	}
}

func TestLocalVADInManualModeLeavesCurrentSpeechPlaying(t *testing.T) {
	pipeline, session, activity := newSpeechStartPipeline(TurnDetectionModeManual)
	session.Options.MinInterruptionDuration = 0.05
	current := NewSpeechHandle(true, DefaultInputDetails())
	defer current.MarkDone()
	activity.currentSpeech = current
	session.agentState = AgentStateSpeaking
	events := session.UserStateChangedEvents()

	pipeline.vadLoop(vadEvents(
		&vad.VADEvent{Type: vad.VADEventStartOfSpeech},
		&vad.VADEvent{Type: vad.VADEventInferenceDone, Speaking: true, SpeechDuration: 0.1},
		&vad.VADEvent{Type: vad.VADEventEndOfSpeech},
	))

	if !sawUserSpeaking(events) {
		t.Fatal("manual mode lost the VAD start event")
	}
	if current.IsInterrupted() {
		t.Fatal("manual mode interrupted playback on VAD inference")
	}
	if activity.isUserSpeaking() {
		t.Fatal("manual mode lost the VAD end event")
	}
}

func TestRepeatedProviderStartKeepsOpenSpeechEpoch(t *testing.T) {
	pipeline, _, activity := newSpeechStartPipeline(TurnDetectionModeSTT)
	first := time.Now().Add(-time.Second)
	pipeline.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{sttStart(first)}})
	epoch := activity.speechEpoch()
	pipeline.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{sttStart(time.Now())}})
	if epoch == 0 || activity.speechEpoch() != epoch {
		t.Fatal("a second start split the open turn")
	}
	activity.userTurnMu.Lock()
	started := activity.userSpeechStartedAt
	activity.userTurnMu.Unlock()
	if delta := started.Sub(first); delta < -time.Microsecond || delta > time.Microsecond {
		t.Fatalf("repeated speech start shifted the onset by %v", delta)
	}
}
