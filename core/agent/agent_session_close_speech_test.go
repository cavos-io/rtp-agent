package agent

import (
	"context"
	"testing"
	"time"
)

// closeSoon marks the session closing before it interrupts the speech. A direct Stop that wins
// the lifecycle lock in that window must still interrupt, or runCancel kills the speech (B6).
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
