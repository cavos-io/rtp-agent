package agent

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// pauseTrackingOutput records every output pause, whoever issues it, so the caption clock
// can leave paused time out of what the caller heard.
type pauseTrackingOutput struct {
	AudioOutputController
	mu    sync.Mutex
	spans []pauseSpan // ponytail: never pruned; a call holds a few dozen pauses at most
}

type pauseSpan struct{ start, end time.Time } // zero end: still paused

func (p *pauseTrackingOutput) PauseAudioOutput() {
	p.mu.Lock()
	now := time.Now()
	// Restart an open span: it may be one the transport already ended on its own, and this
	// request must stay recognisable as new.
	p.closeOpenLocked(now)
	p.spans = append(p.spans, pauseSpan{start: now})
	p.mu.Unlock()
	p.AudioOutputController.PauseAudioOutput()
}

func (p *pauseTrackingOutput) ResumeAudioOutput() {
	p.mu.Lock()
	p.closeOpenLocked(time.Now())
	p.mu.Unlock()
	p.AudioOutputController.ResumeAudioOutput()
}

func (p *pauseTrackingOutput) closeOpenLocked(at time.Time) {
	if n := len(p.spans); n > 0 && p.spans[n-1].end.IsZero() {
		if at.Before(p.spans[n-1].start) {
			at = p.spans[n-1].start
		}
		p.spans[n-1].end = at
	}
}

// count is the number of pauses recorded so far; arm() keeps it to tell earlier pauses apart.
func (p *pauseTrackingOutput) count() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.spans)
}

// playing is called once a reply's first frame is out, with the transport's start time. A
// pause recorded before the reply was armed cannot still hold, since the reply's audio is on
// the wire: the transport ended it on its own (some unpause on clear), so it ends by the
// start time at the latest. A pause recorded after arming is a real barge-in and keeps counting.
func (p *pauseTrackingOutput) playing(armedSpans int, at time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range min(armedSpans, len(p.spans)) {
		span := &p.spans[i]
		if span.end.IsZero() || span.end.After(at) {
			span.end = at
			if at.Before(span.start) {
				span.end = span.start
			}
		}
	}
}

// pausedSince is the paused time between from and now.
func (p *pauseTrackingOutput) pausedSince(from time.Time) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var total time.Duration
	for _, span := range p.spans {
		end := span.end
		if end.IsZero() {
			end = now
		}
		start := span.start
		if start.Before(from) {
			start = from
		}
		if overlap := end.Sub(start); overlap > 0 {
			total += overlap
		}
	}
	return total
}

type playbackTiming struct {
	mu         sync.Mutex
	notified   bool
	armed      bool
	armedSpans int // pauses recorded before this reply was armed
	startedAt  time.Time
	pauses     *pauseTrackingOutput
}

func observePlaybackTiming(session *AgentSession) (*playbackTiming, func()) {
	timing := &playbackTiming{}
	if session != nil {
		timing.pauses, _ = session.AudioOutputController().(*pauseTrackingOutput)
		if output, ok := session.AudioPlaybackController().(AudioPlaybackStartNotifier); ok {
			timing.notified = true
			unsubscribe := output.OnPlaybackStarted(func(at time.Time) {
				timing.mu.Lock()
				defer timing.mu.Unlock()
				if timing.armed && timing.startedAt.IsZero() && !at.IsZero() {
					timing.startedAt = at
					timing.pauses.playing(timing.armedSpans, at)
				}
			})
			if unsubscribe != nil {
				return timing, unsubscribe
			}
		}
	}
	return timing, func() {}
}

func (t *playbackTiming) arm() {
	t.mu.Lock()
	if !t.armed {
		t.armedSpans = t.pauses.count()
	}
	t.armed = true
	t.mu.Unlock()
}

// started reports whether the transport confirmed that audio reached the wire.
func (t *playbackTiming) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.notified && !t.startedAt.IsZero()
}

// playedFor is how long audio has been playing: wall time since the first written frame,
// minus output pauses since then. Zero before the first write.
func (t *playbackTiming) playedFor() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.startedAt.IsZero() {
		return 0
	}
	return max(time.Since(t.startedAt)-t.pauses.pausedSince(t.startedAt), 0)
}

func (t *playbackTiming) published() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.armed && !t.notified && t.startedAt.IsZero() {
		t.startedAt = time.Now()
	}
	return t.startedAt
}

func finalizeTTSPlaybackTiming(data *TTSGenerationData) {
	if data == nil || data.stopPlaybackTiming == nil {
		return
	}
	data.stopPlaybackTiming()
	data.stopPlaybackTiming = nil
	if at := data.playbackTiming.published(); !at.IsZero() {
		data.StartedSpeakingAt = timeToUnixSeconds(at)
	}
}

func (s *AgentSession) claimAnsweredUserTurn(stopped float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stopped <= s.lastAnsweredUserSpeechAt {
		return false
	}
	s.lastAnsweredUserSpeechAt = stopped
	return true
}

func (s *AgentSession) measureAssistantE2E(ctx context.Context, metrics map[string]any, ttsGen *TTSGenerationData, user *llm.ChatMessage, interrupted bool) map[string]any {
	dimensions := s.turnMetricDimensions
	dimensions.Interrupted = interrupted
	stopped, ok := userSpeechStop(user)
	if !ok {
		telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeMissingUserSpeechStop, dimensions)
		return metrics
	}
	if !s.claimAnsweredUserTurn(stopped) {
		telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeDuplicateUserTurn, dimensions)
		return metrics
	}
	telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeEligible, dimensions)
	if ttsGen == nil || !ttsGen.ForwardedAudio {
		telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeNoAudioPublished, dimensions)
		return metrics
	}
	started := ttsGen.StartedSpeakingAt
	if started == 0 {
		telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeMissingAudioStart, dimensions)
		return metrics
	}
	duration := started - stopped
	if started < 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0 {
		telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeInvalidDuration, dimensions)
		return metrics
	}
	if metrics == nil {
		metrics = make(map[string]any)
	}
	metrics["e2e_latency"] = duration
	trace.SpanFromContext(ctx).SetAttributes(attribute.Float64(telemetry.AttrE2ELatency, duration))
	telemetry.RecordE2EOutcome(ctx, telemetry.E2EOutcomeEmitted, dimensions)
	return metrics
}

func userSpeechStop(user *llm.ChatMessage) (float64, bool) {
	if user == nil {
		return 0, false
	}
	stopped, ok := user.Metrics["stopped_speaking_at"].(float64)
	return stopped, ok
}

func addTurnTimelineMetrics(metrics map[string]any, genData *LLMGenerationData, ttsGen *TTSGenerationData) {
	if genData == nil || genData.StartedAt.IsZero() {
		return
	}
	metrics["llm_started_at"] = timeToUnixSeconds(genData.StartedAt)
	if ttsGen == nil || ttsGen.SynthesisStartedAt.IsZero() {
		return
	}
	metrics["tts_synthesis_started_at"] = timeToUnixSeconds(ttsGen.SynthesisStartedAt)
	if ttfs := ttsGen.SynthesisStartedAt.Sub(genData.StartedAt); ttfs >= 0 {
		metrics["llm_node_ttfs"] = ttfs.Seconds()
	}
}
