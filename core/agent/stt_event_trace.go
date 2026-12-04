package agent

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type sttTraceEvent struct {
	ReceivedAt       float64             `json:"received_at"`
	Type             stt.SpeechEventType `json:"type"`
	TranscriptLength int                 `json:"transcript_length"`
}

// Called at transcript ingress, before filtering, buffering, or replay.
func (a *AgentActivity) recordSTTEvent(ev *stt.SpeechEvent) {
	event := traceSpeechEvent(ev)
	a.userTurnMu.Lock()
	if !a.sttTraceClosed {
		a.pendingSTTEvents = append(a.pendingSTTEvents, event)
	}
	a.userTurnMu.Unlock()
}

func traceSpeechEvent(ev *stt.SpeechEvent) sttTraceEvent {
	event := sttTraceEvent{ReceivedAt: timeToUnixSeconds(ev.ReceivedAt), Type: ev.Type}
	if len(ev.Alternatives) > 0 {
		event.TranscriptLength = utf8.RuneCountInString(ev.Alternatives[0].Text)
	}
	return event
}

func (a *AgentActivity) closeSTTEventTrace() []sttTraceEvent {
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	a.sttTraceClosed = true
	events := a.pendingSTTEvents
	a.pendingSTTEvents = nil
	return events
}

func stampSTTEvents(span trace.Span, events []sttTraceEvent) {
	if len(events) > 0 && span.IsRecording() {
		if encoded, err := json.Marshal(events); err == nil {
			span.SetAttributes(attribute.String(telemetry.AttrSTTEvents, string(encoded)))
		}
	}
}

func (a *AgentActivity) finishIncompleteSTTTurn(events []sttTraceEvent) {
	if len(events) == 0 {
		return
	}
	start := unixSecondsToTime(events[0].ReceivedAt)
	// A completion hook can clear the following turn while its own span is
	// still open. The incomplete turn must own a separate span in that case.
	if !a.userTurnCompletionMu.TryLock() {
		_, span := telemetry.StartSpan(a.ctx, "user_turn", trace.WithTimestamp(start))
		stampSTTEvents(span, events)
		span.End()
		return
	}
	defer a.userTurnCompletionMu.Unlock()
	span := a.Session.ensureUserTurnSpan(a.ctx, start)
	stampSTTEvents(span, events)
	a.Session.finishUserTurnSpan(span)
}
