package agent

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
)

type staleFinalTestStream struct {
	fakePipelineRecognizeStream
	results chan *stt.SpeechEvent
}

func (s *staleFinalTestStream) Next() (*stt.SpeechEvent, error) {
	select {
	case event := <-s.results:
		return event, nil
	case <-s.closedCh:
		return nil, io.EOF
	}
}

type staleFinalTestSTT struct {
	fakePipelineSTT
	live *staleFinalTestStream
}

func (s *staleFinalTestSTT) Stream(context.Context, string) (stt.RecognizeStream, error) {
	return s.live, nil
}

type staleFinalTestLLM struct {
	requests chan string
}

func (l *staleFinalTestLLM) Chat(_ context.Context, chatCtx *llm.ChatContext, _ ...llm.ChatOption) (llm.LLMStream, error) {
	items := chatCtx.Items
	for i := len(items) - 1; i >= 0; i-- {
		if msg, ok := items[i].(*llm.ChatMessage); ok && msg.Role == llm.ChatRoleUser {
			l.requests <- msg.TextContent()
			break
		}
	}
	return &fakeGenerationLLMStream{}, nil
}

func TestChirpFinalBeforePlaybackCutoffDoesNotCommit(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		end, absolute        float64
		priorVAD, wantCommit bool
		secondPlayback       bool
	}{
		{name: "relative_stale_control", end: .25, priorVAD: true},
		{name: "untimed_no_fresh_vad", wantCommit: true},
		{name: "absolute_stale_prior_vad", absolute: -2.75, priorVAD: true},
		{name: "absolute_stale_cleared_vad", absolute: -2.75},
		{name: "stale_in_second_playback", absolute: -.25, secondPlayback: true},
		{name: "absolute_fresh_cleared_vad", absolute: .25, wantCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				user := &turnCompletedAgent{Agent: NewAgent("test"), turns: make(chan *llm.ChatMessage, 4)}
				user.TurnDetection = TurnDetectionModeVAD
				user.VAD = &fakePipelineVAD{}
				model := &staleFinalTestLLM{requests: make(chan string, 4)}
				user.LLM = model
				session := NewAgentSession(user, nil, AgentSessionOptions{
					MinEndpointingDelay: .1, MaxEndpointingDelay: .1, BackchannelBoundaryEndSet: true,
				})
				stream := &staleFinalTestStream{
					results:                     make(chan *stt.SpeechEvent, 1),
					fakePipelineRecognizeStream: fakePipelineRecognizeStream{closedCh: make(chan struct{})},
				}
				pipeline := NewPipelineAgent(nil, &staleFinalTestSTT{live: stream}, model, nil, nil)
				session.Assistant = pipeline
				a := NewAgentActivity(user, session)
				session.activity = a
				a.Start()
				ctx, cancel := context.WithCancel(context.Background())
				if err := pipeline.Start(ctx, session); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cancel(); a.Stop(); synctest.Wait() })
				synctest.Wait()
				if tc.secondPlayback {
					session.UpdateAgentState(AgentStateSpeaking)
					session.UpdateAgentState(AgentStateListening)
					time.Sleep(time.Second)
				}
				cutoff := time.Now()

				if tc.priorVAD {
					a.userTurnMu.Lock()
					a.userSpeechStartedAt = cutoff.Add(-3 * time.Second)
					a.userTurnMu.Unlock()
				}
				session.UpdateAgentState(AgentStateSpeaking)
				session.UpdateAgentState(AgentStateListening)
				time.Sleep(500 * time.Millisecond)
				ev := &stt.SpeechEvent{
					Type:         stt.SpeechEventFinalTranscript,
					Alternatives: []stt.SpeechData{{Text: "satu", EndTime: tc.end, Confidence: 1}},
				}
				if tc.absolute != 0 {
					end := timeToUnixSeconds(cutoff.Add(time.Duration(tc.absolute * float64(time.Second))))
					ev.SpeechEndTime = &end
				}
				stream.results <- ev
				synctest.Wait()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				want := 0
				if tc.wantCommit {
					want = 1
				}
				if turns, requests := len(user.turns), len(model.requests); turns != want || requests != want {
					t.Fatalf("turn completions = %d and LLM requests = %d, want %d of each", turns, requests, want)
				}
				if want == 1 && <-model.requests != "satu" {
					t.Fatal("expected the valid final in the LLM request")
				}
			})
		})
	}
}

func TestHeldBargeInDoesNotClaimStaleEndOnlyFinal(t *testing.T) {
	user := NewAgent("test")
	user.TurnDetection = TurnDetectionModeVAD
	user.VAD = &fakePipelineVAD{}
	session := NewAgentSession(user, nil, AgentSessionOptions{BackchannelBoundaryEndSet: true})
	a := NewAgentActivity(user, session)
	defer a.Stop()
	session.activity = a
	session.UpdateAgentState(AgentStateSpeaking)
	cutoff := time.Now()
	a.holdUserTranscriptsUntil(cutoff)
	end := timeToUnixSeconds(cutoff.Add(-time.Second))
	a.OnFinalTranscript(&stt.SpeechEvent{
		Type: stt.SpeechEventFinalTranscript, SpeechEndTime: &end,
		Alternatives: []stt.SpeechData{{Text: "stale previous words", Confidence: 1}},
	})
	if len(a.heldSTTEvents) != 1 {
		t.Fatal("expected the final to be held during playback")
	}
	if a.commitHeldBargeIn() || a.pendingFinalTranscriptPresent() {
		t.Fatal("stale held final claimed the interruption")
	}
}

type staleFinalResumeController struct {
	recordingAudioOutputController
	onResume func()
}

func (c *staleFinalResumeController) ResumeAudioOutput() {
	c.onResume()
}

func TestHeldBargeInDropsStaleFinalThatArrivesDuringResume(t *testing.T) {
	user := NewAgent("test")
	user.TurnDetection = TurnDetectionModeVAD
	user.VAD = &fakePipelineVAD{}
	session := NewAgentSession(user, nil, AgentSessionOptions{BackchannelBoundaryEndSet: true})
	a := NewAgentActivity(user, session)
	defer a.Stop()
	session.activity = a
	session.UpdateAgentState(AgentStateSpeaking)
	cutoff := time.Now()
	a.holdUserTranscriptsUntil(cutoff)

	final := func(text string, end time.Time) *stt.SpeechEvent {
		stamp := timeToUnixSeconds(end)
		return &stt.SpeechEvent{
			Type: stt.SpeechEventFinalTranscript, SpeechEndTime: &stamp,
			Alternatives: []stt.SpeechData{{Text: text, Confidence: 1}},
		}
	}
	valid := final("valid caller words", cutoff.Add(10*time.Millisecond))
	a.OnFinalTranscript(valid)
	controller := &staleFinalResumeController{
		recordingAudioOutputController: recordingAudioOutputController{canPause: true},
		onResume: func() {
			a.OnFinalTranscript(final("stale earlier words", cutoff.Add(-time.Second)))
		},
	}
	session.SetAudioOutputController(controller)
	if !a.commitHeldBargeIn() {
		t.Fatal("valid final did not claim the interruption")
	}
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	if a.pendingUserTranscript != valid.Alternatives[0].Text {
		t.Fatalf("pending transcript = %q, want only the valid final", a.pendingUserTranscript)
	}
}
