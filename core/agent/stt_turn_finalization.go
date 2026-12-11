package agent

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/stt"
)

const (
	sttIncompleteTurnFinalizationDelay = 2500 * time.Millisecond
	sttTurnDrainTimeout                = 4 * time.Second
	sttTurnAudioWindow                 = 15 * time.Second
	sttTurnAudioPreroll                = 500 * time.Millisecond
)

type sttTurnFrame struct {
	at    time.Time
	frame *model.AudioFrame
}

type finalizingSTTTurn struct {
	activity *AgentActivity
	info     EndOfTurnInfo
	provider stt.STT
	audio    []*model.AudioFrame
	timer    *time.Timer
	cancel   context.CancelFunc
	expired  bool
}

func (va *PipelineAgent) supportsSTTTurnFinalization() bool {
	va.mu.Lock()
	defer va.mu.Unlock()
	provider, ok := va.stt.(stt.TurnFinalizationProvider)
	_, canEnd := va.sttStream.(stt.InputEnding)
	return ok && canEnd && va.sttStreamCancel != nil && provider.SupportsTurnFinalization()
}

func (va *PipelineAgent) finalizeSTTTurn(ctx context.Context, a *AgentActivity, epoch uint64) {
	va.mu.Lock()
	old, provider, root := va.sttStream, va.stt, va.rootCtx
	va.mu.Unlock()
	ending, ok := old.(stt.InputEnding)
	if !ok || root == nil || ctx.Err() != nil {
		return
	}

	nextCtx, cancelNext := context.WithCancel(root)
	next, err := provider.Stream(nextCtx, "")
	if err != nil {
		cancelNext()
		if ctx.Err() == nil {
			a.Session.Logger().Warnw("failed to open next STT turn stream", err)
		}
		return
	}
	seedSTTStreamTiming(next)
	var turn *finalizingSTTTurn
	defer func() {
		if turn == nil {
			cancelNext()
			_ = next.Close()
			return
		}
		// Only this RPC is half-closed. The pipeline can already write to next.
		if err := ending.EndInput(); err != nil {
			a.Session.Logger().Warnw("failed to half-close completed STT turn", err)
			if turn.cancel != nil {
				turn.cancel()
			}
			_ = old.Close()
		}
	}()

	va.sttFinalMu.Lock()
	defer va.sttFinalMu.Unlock()
	a.speechBoundaryMu.Lock()
	defer a.speechBoundaryMu.Unlock()
	va.sttWriteMu.Lock()
	defer va.sttWriteMu.Unlock()

	if ctx.Err() != nil || a.speechEpoch() != epoch || a.isUserSpeaking() ||
		a.pendingFinalTranscriptPresent() || a.Session.isTearingDown() {
		return
	}
	a.userTurnMu.Lock()
	startedAt := a.userTurnStartedAt
	if startedAt.IsZero() {
		startedAt = a.userSpeechStartedAt
	}
	started, stopped := timeToUnixSeconds(startedAt), timeToUnixSeconds(a.userSpeechStoppedAt)
	info := EndOfTurnInfo{
		StartedSpeakingAt: &started, StoppedSpeakingAt: &stopped,
		detectorCommitted: true, sttRequestIDs: a.pendingSTTRequestIDs,
	}
	a.userTurnMu.Unlock()

	a.Session.mu.Lock()
	va.mu.Lock()
	if va.sttStream != old || va.vadSpeechStarted || a.Session.userSpeakingSpan != nil || a.Session.userTurnClaims != 0 {
		va.mu.Unlock()
		a.Session.mu.Unlock()
		return
	}
	info.detachedSpan = a.Session.userTurnSpan
	a.Session.userTurnSpan, a.Session.userTurnCtx = nil, nil

	turn = &finalizingSTTTurn{
		activity: a, info: info, cancel: va.sttStreamCancel,
		provider: provider, audio: va.sttTurnAudioSince(startedAt),
	}
	if va.finalizingSTT == nil {
		va.finalizingSTT = make(map[stt.RecognizeStream]*finalizingSTTTurn)
	}
	va.finalizingSTT[old] = turn
	va.sttStream, va.sttStreamProvider, va.sttStreamCancel, va.lastSTTFrame = next, provider, cancelNext, nil
	turn.timer = time.AfterFunc(sttTurnDrainTimeout, func() {
		va.mu.Lock()
		turn.expired = true
		va.mu.Unlock()
		if turn.cancel != nil {
			turn.cancel()
		}
		_ = old.Close()
	})
	va.mu.Unlock()
	a.Session.mu.Unlock()
	a.clearPendingUserTurn()
	a.clearCommittedSpeechTiming(epoch)
	a.Session.turnStream.reset(a, false)

	go va.sttLoop(next)
}

func (va *PipelineAgent) handleFinalizingSTTEvent(stream stt.RecognizeStream, event *stt.SpeechEvent, err error) bool {
	va.mu.Lock()
	turn := va.finalizingSTT[stream]
	if turn == nil {
		va.mu.Unlock()
		return false
	}
	if err == nil {
		if event.RequestID != "" {
			turn.info.sttRequestIDs = append(turn.info.sttRequestIDs, event.RequestID)
		}
		if event.Type == stt.SpeechEventFinalTranscript && len(event.Alternatives) > 0 {
			alt := event.Alternatives[0]
			if text := strings.TrimSpace(alt.Text); text != "" {
				turn.info.NewTranscript = strings.TrimSpace(turn.info.NewTranscript + " " + text)
				turn.info.TranscriptConfidence = alt.Confidence
				turn.info.Language = alt.Language
			}
		}
		va.mu.Unlock()
		if event.Type == stt.SpeechEventRecognitionUsage {
			va.emitSTTMetrics(event)
		}
		return true
	}
	if turn.timer != nil {
		turn.timer.Stop()
	}
	expired := turn.expired
	delete(va.finalizingSTT, stream)
	va.mu.Unlock()
	if turn.cancel != nil {
		turn.cancel()
	}
	_ = stream.Close()

	if expired || !errors.Is(err, io.EOF) || turn.activity.ctx.Err() != nil ||
		(turn.info.NewTranscript == "" && !va.recognizeFinalizedSTTTurn(turn)) {
		if turn.info.detachedSpan != nil {
			turn.info.detachedSpan.End()
		}
		return true
	}
	if turn.info.StoppedSpeakingAt != nil {
		turn.info.TranscriptionDelay = max(0, time.Since(unixSecondsToTime(*turn.info.StoppedSpeakingAt)).Seconds())
		turn.info.TranscriptionDelaySet = true
	}
	turn.activity.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
		Language: turn.info.Language, Transcript: turn.info.NewTranscript, IsFinal: true,
	})
	if _, err := turn.activity.completeUserTurn(turn.activity.ctx, turn.info); err != nil {
		turn.activity.Session.Logger().Warnw("failed to complete finalized STT turn", err)
	}
	return true
}

func (va *PipelineAgent) recognizeFinalizedSTTTurn(turn *finalizingSTTTurn) bool {
	logger := turn.activity.Session.Logger()
	logger.Infow("STT turn finalization returned no transcript, recognizing turn audio again", "frames", len(turn.audio))
	if len(turn.audio) == 0 || turn.provider == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(turn.activity.ctx, sttRecoveryTimeout)
	defer cancel()
	event, err := recognizeFrames(ctx, turn.provider, turn.audio, "")
	if err != nil || event == nil {
		logger.Warnw("STT turn audio recognition found no transcript", err)
		return false
	}
	if event.RequestID != "" {
		turn.info.sttRequestIDs = append(turn.info.sttRequestIDs, event.RequestID)
	}
	alt := event.Alternatives[0]
	turn.info.NewTranscript = strings.TrimSpace(alt.Text)
	turn.info.TranscriptConfidence = alt.Confidence
	turn.info.Language = alt.Language
	return true
}

func (va *PipelineAgent) keepSTTTurnAudio(frame *model.AudioFrame, now time.Time) {
	clone := *frame
	clone.Data = append([]byte(nil), frame.Data...)
	va.sttTurnAudio = append(va.sttTurnAudio, sttTurnFrame{at: now, frame: &clone})
	drop := 0
	for drop < len(va.sttTurnAudio) && now.Sub(va.sttTurnAudio[drop].at) > sttTurnAudioWindow {
		drop++
	}
	va.sttTurnAudio = va.sttTurnAudio[drop:]
}

func (va *PipelineAgent) sttTurnAudioSince(startedAt time.Time) []*model.AudioFrame {
	if startedAt.IsZero() {
		return nil
	}
	from := startedAt.Add(-sttTurnAudioPreroll)
	var frames []*model.AudioFrame
	for _, kept := range va.sttTurnAudio {
		if !kept.at.Before(from) {
			frames = append(frames, kept.frame)
		}
	}
	return frames
}
