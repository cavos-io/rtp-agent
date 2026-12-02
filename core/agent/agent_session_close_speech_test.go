package agent

import (
	"context"
	"testing"
	"time"
)

func TestStopInterruptsSpeechWhileCloseSoonIsPending(t *testing.T) {
	agent := NewAgent("test")
	session := NewAgentSession(agent, nil, AgentSessionOptions{SessionCloseTranscriptTimeout: 0.05, SessionCloseTranscriptTimeoutSet: true})
	activity := NewAgentActivity(agent, session)
	speech := NewSpeechHandle(true, InputDetails{})
	activity.currentSpeech = speech
	session.activity = activity
	session.started = true
	session.closing = true

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := session.Stop(ctx); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
	if !speech.IsInterrupted() {
		t.Fatal("Stop skipped the interrupt because closeSoon had marked the session closing")
	}
}
