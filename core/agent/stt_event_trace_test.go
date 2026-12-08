package agent

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/library/telemetry"
)

func TestSTTEventTraceScenario(t *testing.T) {
	path := os.Getenv("STT_TRACE_SCENARIO")
	if path == "" {
		path = "../../scripts/parity-fixtures/stt-event-traces.json"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Contract string
		Events   []struct {
			Type         stt.SpeechEventType
			ReceivedAt   float64 `json:"received_at"`
			Alternatives []string
		}
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	recorder := turnSpanRecorder(t)
	a := newAdaptiveTranscriptActivity(t)
	a.Agent.TurnDetection = TurnDetectionModeManual
	p := NewPipelineAgent(nil, nil, nil, nil, nil)
	p.session, p.ctx = a.Session, context.Background()
	for _, event := range fixture.Events {
		switch event.Type {
		case "hold":
			a.holdSTTWhileAgentSpeaking = true
		case "commit":
			a.releaseAdaptiveTranscripts(time.Time{}, time.Time{})
			if _, err := a.CommitUserTurn(p.ctx, CommitUserTurnOptions{SkipReply: true, TranscriptTimeout: -1}); err != nil {
				t.Fatal(err)
			}
		case "clear":
			a.ClearUserTurn()
		case "close":
			a.Stop()
		default:
			ev := &stt.SpeechEvent{Type: event.Type, ReceivedAt: unixSecondsToTime(event.ReceivedAt)}
			for _, text := range event.Alternatives {
				ev.Alternatives = append(ev.Alternatives, stt.SpeechData{Text: text, Confidence: 1})
			}
			p.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{ev}})
		}
	}
	var turns []json.RawMessage
	for _, span := range recorder.Ended() {
		if span.Name() != "user_turn" {
			continue
		}
		raw := json.RawMessage(spanAttributeValues(span.Attributes())[telemetry.AttrSTTEvents].AsString())
		var events []sttTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		if len(events) == 1 && !span.StartTime().Equal(unixSecondsToTime(events[0].ReceivedAt)) {
			t.Fatalf("incomplete span start %v, receipt %v", span.StartTime(), events[0].ReceivedAt)
		}
		turns = append(turns, raw)
	}
	if len(turns) != 3 {
		t.Fatalf("got %d user turns", len(turns))
	}
	var first []sttTraceEvent
	if err := json.Unmarshal(turns[0], &first); err != nil {
		t.Fatal(err)
	}
	want := []sttTraceEvent{{101.25, stt.SpeechEventInterimTranscript, 3}, {101.125, stt.SpeechEventPreflightTranscript, 7}, {101.5, stt.SpeechEventFinalTranscript, 5}, {101.75, stt.SpeechEventFinalTranscript, 0}}
	if !slices.Equal(first, want) {
		t.Fatalf("first turn events = %+v", first)
	}
	result, err := json.Marshal(map[string]any{"contract": fixture.Contract, "events": turns})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("STT_TRACE %s", result)
}

func TestSTTEventTraceRetainsAllArrivals(t *testing.T) {
	r := turnSpanRecorder(t)
	a := newAdaptiveTranscriptActivity(t)
	p := NewPipelineAgent(nil, nil, nil, nil, nil)
	p.session, p.ctx = a.Session, context.Background()
	before := time.Now()
	events := []*stt.SpeechEvent{{Type: stt.SpeechEventRecognitionUsage}}
	for range 130 {
		events = append(events, &stt.SpeechEvent{Type: stt.SpeechEventInterimTranscript})
	}
	p.sttLoop(&fakePipelineRecognizeStream{events: events})
	a.Stop()
	span := spanByName(t, r.Ended(), "user_turn")
	var got []sttTraceEvent
	if err := json.Unmarshal([]byte(spanAttributeValues(span.Attributes())[telemetry.AttrSTTEvents].AsString()), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 130 {
		t.Fatalf("event count = %d", len(got))
	}
	for _, ev := range got {
		if ev.Type != stt.SpeechEventInterimTranscript || ev.TranscriptLength != 0 || ev.ReceivedAt < timeToUnixSeconds(before) || ev.ReceivedAt > timeToUnixSeconds(span.EndTime()) {
			t.Fatalf("unexpected event %+v", ev)
		}
	}
}

func TestSTTEventTraceAutomaticTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := turnSpanRecorder(t)
		agent := NewAgent("test")
		agent.TurnDetection = TurnDetectionModeSTT
		session := NewAgentSession(agent, nil, AgentSessionOptions{MinEndpointingDelay: 0.01})
		a := NewAgentActivity(agent, session)
		defer a.Stop()
		session.activity = a
		p := NewPipelineAgent(nil, nil, nil, nil, nil)
		p.ctx, p.session = context.Background(), session
		start := time.Now()
		p.sttLoop(&fakePipelineRecognizeStream{events: []*stt.SpeechEvent{
			{Type: stt.SpeechEventFinalTranscript, ReceivedAt: start, Alternatives: []stt.SpeechData{{Text: "automatic", Confidence: 1}}},
			{Type: stt.SpeechEventEndOfSpeech},
		}})
		time.Sleep(time.Second)
		synctest.Wait()
		span := spanByName(t, r.Ended(), "user_turn")
		var got []sttTraceEvent
		if err := json.Unmarshal([]byte(spanAttributeValues(span.Attributes())[telemetry.AttrSTTEvents].AsString()), &got); err != nil {
			t.Fatal(err)
		}
		want := []sttTraceEvent{{timeToUnixSeconds(start), stt.SpeechEventFinalTranscript, 9}}
		if !slices.Equal(got, want) {
			t.Fatalf("automatic turn events = %+v", got)
		}
	})
}
