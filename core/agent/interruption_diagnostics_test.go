package agent

import (
	"github.com/cavos-io/rtp-agent/core/stt"
	"testing"
	"time"
)

func TestAdaptiveVADOwnershipLogsStartCooldownOnce(t *testing.T) {
	a := newAdaptiveTranscriptActivity(t)
	log := &recordingLogger{}
	if err := a.Session.SetLogger(log); err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	a.onAgentSpeechStarted(base)
	a.startAdaptiveOverlap(base.Add(100*time.Millisecond), nil)
	a.startAdaptiveOverlap(base.Add(200*time.Millisecond), nil)
	fields := log.infoFields["bargein.vad_owned"]
	if fields["offset_from_agent_start_ms"] != float64(100) || fields["trigger"] != "start_cooldown" {
		t.Fatalf("ownership fields = %#v, want first start-cooldown onset at 100ms", fields)
	}
	n := 0
	for _, msg := range log.infoMessages {
		if msg == "bargein.vad_owned" {
			n++
		}
	}
	if n != 1 || !a.adaptiveVADOwned.Load() {
		t.Fatalf("ownership logs/state = %d/%v, want 1/true", n, a.adaptiveVADOwned.Load())
	}
}

func TestAdaptiveFinalTranscriptDoesNotClaimVADOwnership(t *testing.T) {
	a := newAdaptiveTranscriptActivity(t)
	log := &recordingLogger{}
	if err := a.Session.SetLogger(log); err != nil {
		t.Fatal(err)
	}
	a.onAgentSpeechStarted(time.Now().Add(-2 * time.Second))
	a.OnFinalTranscript(&stt.SpeechEvent{
		Type:         stt.SpeechEventFinalTranscript,
		Alternatives: []stt.SpeechData{{Text: "Oke.", Confidence: 1}},
	})
	if a.adaptiveVADOwned.Load() {
		t.Fatal("final transcript claimed VAD ownership without an acoustic onset")
	}
	for _, msg := range log.infoMessages {
		if msg == "bargein.vad_owned" {
			t.Fatal("final transcript emitted VAD ownership diagnostics")
		}
	}
	a.cancelPendingEOUDetection()
}

func TestInterruptionPauseLogsTrigger(t *testing.T) {
	a := newAdaptiveTranscriptActivity(t)
	a.onAgentSpeechStarted(time.Now().Add(-2 * time.Second))
	a.adaptiveVADOwned.Store(true)
	log := &recordingLogger{}
	if err := a.Session.SetLogger(log); err != nil {
		t.Fatal(err)
	}
	a.Session.SetAudioOutputController(&recordingAudioOutputController{canPause: true})
	speech := NewSpeechHandle(true, DefaultInputDetails())
	a.currentSpeech = speech
	defer speech.MarkDone()
	a.interruptByAudioActivity("final transcript", "transcript", "Oke.")
	fields := log.infoFields["false_interruption.paused"]
	if fields["trigger"] != "final transcript" || fields["adaptive_vad_owned"] != true {
		t.Fatalf("pause attribution = %#v", fields)
	}
	a.cancelFalseInterruptionTimer()
}

func TestAdaptiveModelPauseLogsVerdictTrigger(t *testing.T) {
	a := newAdaptiveTranscriptActivity(t)
	a.onAgentSpeechStarted(time.Now().Add(-2 * time.Second))
	log := &recordingLogger{}
	if err := a.Session.SetLogger(log); err != nil {
		t.Fatal(err)
	}
	a.Session.SetAudioOutputController(&recordingAudioOutputController{canPause: true})
	speech := NewSpeechHandle(true, DefaultInputDetails())
	a.currentSpeech = speech
	defer speech.MarkDone()
	a.setSpeaking(true)
	a.OnInterruption(OverlappingSpeechEvent{IsInterruption: true, DetectedAt: time.Now()})
	fields := log.infoFields["false_interruption.paused"]
	if fields["trigger"] != "adaptive model verdict" || fields["adaptive_vad_owned"] != false {
		t.Fatalf("model pause attribution = %#v", fields)
	}
	a.cancelFalseInterruptionTimer()
}
