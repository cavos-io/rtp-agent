package agent

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/trace"
)

// The recognizer delivers the rest of a flushed utterance in stream order.
// Its turn may still be awaiting a final when VAD opens the next speaking span.
type flushedSpeechSegment struct {
	stream         stt.RecognizeStream
	info           EndOfTurnInfo
	belowThreshold bool
	interim        string
	nextStart      time.Time
}

// Called at VAD onset with the session and user-turn locks held.
func (a *AgentActivity) detachFlushedSegmentLocked(nextStart time.Time) bool {
	seg := a.flushedSegment
	a.flushedSegment = nil
	s := a.Session
	if seg == nil || s == nil || s.userTurnSpan == nil || s.userSpeakingSpan != nil || s.userTurnClaims != 0 || a.pendingUserTranscriptPresent {
		return false
	}
	seg.info.detachedSpan = s.userTurnSpan
	seg.info.detectorCommitted = true // a later final must not reset the resumed detector
	seg.info.sttRequestIDs, seg.info.sttEvents = a.pendingSTTRequestIDs, a.pendingSTTEvents
	seg.interim = a.pendingInterimTranscript
	seg.nextStart = nextStart
	a.flushedSegments = append(a.flushedSegments, seg)
	s.userTurnCtx, s.userTurnSpan = nil, nil
	a.pendingSTTRequestIDs, a.pendingSTTEvents = nil, nil
	a.pendingInterimTranscript, a.pendingPreflightTranscript = "", ""
	a.userTurnStartedAt = time.Time{}
	return true
}

func (a *AgentActivity) discardFlushedSegments(stream stt.RecognizeStream) {
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	if stream == nil || (a.flushedSegment != nil && a.flushedSegment.stream == stream) {
		a.flushedSegment = nil
	}
	a.flushedSegments = slices.DeleteFunc(a.flushedSegments, func(seg *flushedSpeechSegment) bool {
		if stream != nil && seg.stream != stream {
			return false
		}
		seg.end()
		return true
	})
}

// Untimed transcripts need evidence linking them to the old speech. A flush
// request alone does not guarantee a reply (for example after a VAD false onset).
func (seg *flushedSpeechSegment) ownsTranscript(ev *stt.SpeechEvent) bool {
	if ev.SpeechStartTime != nil {
		return *ev.SpeechStartTime < timeToUnixSeconds(seg.nextStart)
	}
	if len(ev.Alternatives) == 0 || ev.Alternatives[0].Text == "" {
		return ev.Type == stt.SpeechEventFinalTranscript
	}
	if seg.interim == "" {
		return false
	}
	normalize := func(text string) string {
		return strings.ToLower(strings.TrimFunc(strings.TrimSpace(text), unicode.IsPunct))
	}
	prior := normalize(seg.interim)
	return prior != "" && normalize(ev.Alternatives[0].Text) == prior
}

// Route ordered transcript events to the oldest unresolved flush on their own
// stream. Aligned speech timestamps take precedence when a flush was silent.
func (a *AgentActivity) takeFlushedTranscript(stream stt.RecognizeStream, ev *stt.SpeechEvent) (*EndOfTurnInfo, bool) {
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	for i := 0; i < len(a.flushedSegments); {
		seg := a.flushedSegments[i]
		if seg.stream != stream {
			i++
			continue
		}
		if !seg.ownsTranscript(ev) {
			seg.end()
			a.flushedSegments = slices.Delete(a.flushedSegments, i, i+1)
			continue
		}
		seg.info.sttEvents = append(seg.info.sttEvents, traceSpeechEvent(ev))
		if ev.RequestID != "" && !slices.Contains(seg.info.sttRequestIDs, ev.RequestID) {
			seg.info.sttRequestIDs = append(seg.info.sttRequestIDs, ev.RequestID)
		}
		if ev.Type != stt.SpeechEventFinalTranscript {
			return nil, true
		}
		a.flushedSegments = slices.Delete(a.flushedSegments, i, i+1)
		return &seg.info, true
	}
	// An empty final resolves the flush without creating a user message.
	if ev.Type == stt.SpeechEventFinalTranscript && (len(ev.Alternatives) == 0 || ev.Alternatives[0].Text == "") && a.flushedSegment != nil && a.flushedSegment.stream == stream {
		a.flushedSegment = nil
	}
	return nil, false
}

func (seg *flushedSpeechSegment) end() {
	stampSTTEvents(seg.info.detachedSpan, seg.info.sttEvents)
	seg.info.detachedSpan.End()
}

func (a *AgentActivity) handleFlushedSegment(stream stt.RecognizeStream, ev *stt.SpeechEvent) bool {
	info, owned := a.takeFlushedTranscript(stream, ev)
	if !owned {
		return false
	}
	if len(ev.Alternatives) > 0 {
		alt := ev.Alternatives[0]
		a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{Language: alt.Language, Transcript: alt.Text, IsFinal: info != nil, SpeakerID: alt.SpeakerID})
		if info != nil {
			info.NewTranscript, info.Language, info.TranscriptConfidence = alt.Text, alt.Language, alt.Confidence
		}
	}
	if info == nil {
		return true
	}
	if info.NewTranscript == "" || rejectsZeroConfidenceTranscript(info.NewTranscript, info.TranscriptConfidence) {
		stampSTTEvents(info.detachedSpan, info.sttEvents)
		info.detachedSpan.End()
		return true
	}
	info.TranscriptionDelay = max(0, timeToUnixSeconds(ev.ReceivedAt)-*info.StoppedSpeakingAt)
	info.TranscriptionDelaySet = true
	a.completeDetachedTurn(info)
	return true
}

func (a *AgentActivity) completeDetachedTurn(info *EndOfTurnInfo) {
	go func() {
		if !waitEndpointing(a.ctx, time.Until(info.endpointingNotBefore).Seconds()) {
			stampSTTEvents(info.detachedSpan, info.sttEvents)
			info.detachedSpan.End()
			return
		}
		if _, err := a.completeUserTurn(a.ctx, *info); err != nil {
			a.Session.Logger().Errorw("flushed user turn completion failed", err)
		}
	}()
}

func (a *AgentActivity) discardFlushedSegment(segment *flushedSpeechSegment) {
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	if a.flushedSegment == segment {
		a.flushedSegment = nil
	}
	if i := slices.Index(a.flushedSegments, segment); i >= 0 {
		segment.end()
		a.flushedSegments = slices.Delete(a.flushedSegments, i, i+1)
	}
}

// Called under eouMu, the session lock and userTurnMu, before installing the
// new VAD onset. A final may beat that callback or be released by its hold gate.
func (a *AgentActivity) takeCompletedSegmentLocked(nextStart time.Time, vadTurn bool) *EndOfTurnInfo {
	s := a.Session
	if !vadTurn || !a.pendingUserTranscriptPresent || s == nil || s.userTurnClaims != 0 || s.userSpeakingSpan != nil {
		return nil
	}
	seg := a.flushedSegment
	if seg == nil && !(a.pendingReplayedFinal && a.lastFinalTranscriptTime.Before(nextStart)) {
		return nil
	}
	info := EndOfTurnInfo{NewTranscript: a.pendingUserTranscript, Language: a.pendingUserLanguage, TranscriptConfidence: a.pendingTranscriptConfidence, detectorCommitted: true, sttRequestIDs: a.pendingSTTRequestIDs}
	if seg != nil {
		info.StartedSpeakingAt, info.StoppedSpeakingAt = seg.info.StartedSpeakingAt, seg.info.StoppedSpeakingAt
		info.endpointingNotBefore = seg.info.endpointingNotBefore
	} else if validSpeechTiming(a.pendingStartedSpeakingAt, a.pendingStoppedSpeakingAt) && *a.pendingStoppedSpeakingAt <= timeToUnixSeconds(a.lastFinalTranscriptTime) {
		info.StartedSpeakingAt, info.StoppedSpeakingAt = a.pendingStartedSpeakingAt, a.pendingStoppedSpeakingAt
	}
	if info.StoppedSpeakingAt != nil {
		info.TranscriptionDelay = max(0, timeToUnixSeconds(a.lastFinalTranscriptTime)-*info.StoppedSpeakingAt)
		info.TranscriptionDelaySet = true
	}
	info.detachedSpan = s.userTurnSpan
	if info.detachedSpan == nil {
		start := a.lastFinalTranscriptTime
		if len(a.pendingSTTEvents) > 0 {
			start = unixSecondsToTime(a.pendingSTTEvents[0].ReceivedAt)
		}
		_, info.detachedSpan = telemetry.StartSpan(a.ctx, "user_turn", trace.WithTimestamp(start))
	}
	s.userTurnSpan, s.userTurnCtx = nil, nil
	info.sttEvents = a.clearPendingUserTurnLocked()
	return &info
}
