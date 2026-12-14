package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/stt"
)

const (
	sttTurnFinalizationDeadline        = 450 * time.Millisecond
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
	activity        *AgentActivity
	info            EndOfTurnInfo
	provider        stt.STT
	audio           []*model.AudioFrame
	timer           *time.Timer
	cancel          context.CancelFunc
	drainErr        error
	mergeSegments   bool
	finalAt         time.Time
	confidenceSum   float64
	confidenceCount int
	backchannels    []adaptiveBackchannelSegment
	previousDrain   <-chan struct{}
	drainDone       chan struct{}
}

func (va *PipelineAgent) supportsSTTTurnFinalization() bool {
	va.mu.Lock()
	defer va.mu.Unlock()
	return va.supportsSTTTurnFinalizationLocked()
}

func (va *PipelineAgent) supportsSTTTurnFinalizationLocked() bool {
	provider, ok := va.sttStreamProvider.(stt.TurnFinalizationProvider)
	_, canEnd := va.sttStream.(stt.InputEnding)
	return ok && canEnd && va.sttStreamCancel != nil && provider.SupportsTurnFinalization()
}

func (va *PipelineAgent) sttTurnDrainStream(finalBeforeLatestSpeech bool) stt.RecognizeStream {
	if va == nil {
		return nil
	}
	va.mu.Lock()
	defer va.mu.Unlock()
	if _, ok := va.sttStream.(*stt.StreamAdapterWrapper); ok {
		return va.sttStream
	}
	// A streaming provider can have finalized an earlier segment while the
	// most recent speech is still awaiting a result.
	if finalBeforeLatestSpeech && va.supportsSTTTurnFinalizationLocked() {
		return va.sttStream
	}
	return nil
}

func (va *PipelineAgent) isFinalizingSTTStream(stream stt.RecognizeStream) bool {
	va.mu.Lock()
	defer va.mu.Unlock()
	return va.finalizingSTT[stream] != nil
}

func (va *PipelineAgent) sttTurnDrainPending() bool {
	if va == nil {
		return false
	}
	va.mu.Lock()
	done := va.sttTurnDrainDone
	va.mu.Unlock()
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (va *PipelineAgent) drainSTTTurn(ctx context.Context, a *AgentActivity, epoch uint64, drainStream stt.RecognizeStream, attempt *eouTraceAttempt) {
	// The VAD callback can run before its last frame has reached the STT
	// adapter. Queue the stream swap behind the audio that triggered endpointing.
	done := make(chan struct{})
	queued := pipelineAudioInput{flush: func() {
		defer close(done)
		va.finalizeSTTTurn(ctx, a, epoch, drainStream, attempt)
	}}
	va.mu.Lock()
	root := va.rootCtx
	va.mu.Unlock()
	if root == nil {
		return
	}
	select {
	case va.audioInCh <- queued:
	case <-root.Done():
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-root.Done():
	case <-ctx.Done():
	}
}

func (va *PipelineAgent) finalizeSTTTurn(ctx context.Context, a *AgentActivity, epoch uint64, drainStream stt.RecognizeStream, attempt *eouTraceAttempt) {
	va.mu.Lock()
	old, provider, root := va.sttStream, va.sttStreamProvider, va.rootCtx
	va.mu.Unlock()
	ending, ok := old.(stt.InputEnding)
	mergeSegments := drainStream != nil
	if !ok || provider == nil || root == nil || ctx.Err() != nil || (mergeSegments && old != drainStream) {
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
		endInput := func() {
			if err := ending.EndInput(); err != nil {
				a.Session.Logger().Warnw("failed to half-close completed STT turn", err)
				va.mu.Lock()
				if turn.drainErr == nil {
					turn.drainErr = err
				}
				va.mu.Unlock()
				if turn.cancel != nil {
					turn.cancel()
				}
				_ = old.Close()
			}
		}
		// EndInput can block while sending the final buffered audio.
		if mergeSegments {
			go endInput()
		} else {
			endInput()
		}
	}()

	va.sttFinalMu.Lock()
	defer va.sttFinalMu.Unlock()
	a.speechBoundaryMu.Lock()
	defer a.speechBoundaryMu.Unlock()
	va.sttWriteMu.Lock()
	defer va.sttWriteMu.Unlock()

	if ctx.Err() != nil || a.speechEpoch() != epoch || a.isUserSpeaking() ||
		(!mergeSegments && a.pendingFinalTranscriptPresent()) || a.Session.isTearingDown() {
		return
	}
	if mergeSegments && (a.adaptiveOverlapPending.Load() || a.adaptiveBackchannelConfirmed.Load() && !a.pendingFinalTranscriptPresent()) {
		return
	}
	var finalAt time.Time
	var confidenceSum float64
	var confidenceCount int
	var backchannels []adaptiveBackchannelSegment
	a.userTurnMu.Lock()
	startedAt := a.userTurnStartedAt
	if a.pendingStartedSpeakingAt != nil {
		startedAt = unixSecondsToTime(*a.pendingStartedSpeakingAt)
	}
	if startedAt.IsZero() {
		startedAt = a.userSpeechStartedAt
	}
	started, stopped := timeToUnixSeconds(startedAt), timeToUnixSeconds(a.userSpeechStoppedAt)
	info := EndOfTurnInfo{
		StartedSpeakingAt: &started, StoppedSpeakingAt: &stopped,
		detectorCommitted: true, sttRequestIDs: a.pendingSTTRequestIDs,
	}
	if mergeSegments {
		info.NewTranscript = a.pendingUserTranscript
		info.Language = a.pendingUserLanguage
		info.TranscriptConfidence = a.pendingTranscriptConfidence
		finalAt = a.lastFinalTranscriptTime
		confidenceSum, confidenceCount = a.pendingTranscriptConfidenceSum, a.pendingTranscriptConfidenceCount
		backchannels = append(backchannels, a.adaptiveBackchannelSegments...)
		if a.pendingBatchSpeechStart != nil {
			info.StartedSpeakingAt = a.pendingBatchSpeechStart
		}
		if a.pendingBatchSpeechEnd != nil {
			info.StoppedSpeakingAt = a.pendingBatchSpeechEnd
		}
	}
	info.sttRequestIDs = append([]string(nil), info.sttRequestIDs...)
	info.sttEvents = append([]sttTraceEvent(nil), a.pendingSTTEvents...)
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
		provider: provider, mergeSegments: mergeSegments, finalAt: finalAt,
		confidenceSum: confidenceSum, confidenceCount: confidenceCount,
		backchannels: backchannels,
	}
	if !mergeSegments {
		turn.audio = va.sttTurnAudioSince(startedAt)
	} else {
		turn.previousDrain, turn.drainDone = va.sttTurnDrainDone, make(chan struct{})
		va.sttTurnDrainDone = turn.drainDone
	}
	if va.finalizingSTT == nil {
		va.finalizingSTT = make(map[stt.RecognizeStream]*finalizingSTTTurn)
	}
	va.finalizingSTT[old] = turn
	va.sttStream, va.sttStreamProvider, va.sttStreamCancel, va.lastSTTFrame = next, provider, cancelNext, nil
	turn.timer = time.AfterFunc(sttTurnDrainTimeout, func() {
		va.mu.Lock()
		if va.finalizingSTT[old] != turn || turn.timer == nil || turn.drainErr != nil {
			va.mu.Unlock()
			return
		}
		turn.drainErr = context.DeadlineExceeded
		va.mu.Unlock()
		if turn.cancel != nil {
			turn.cancel()
		}
		_ = old.Close()
	})
	va.mu.Unlock()
	a.Session.mu.Unlock()
	a.clearPendingUserTurn()
	if mergeSegments {
		a.turnTelemetry.finish(attempt, "stt_draining", time.Time{})
	}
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
		var transcript *UserInputTranscribedEvent
		if event.Type == stt.SpeechEventFinalTranscript {
			turn.info.sttEvents = append(turn.info.sttEvents, traceSpeechEvent(event))
		}
		if event.Type == stt.SpeechEventFinalTranscript && len(event.Alternatives) > 0 {
			if turn.mergeSegments {
				input := userInputFromSTT(event)
				transcript = &input
				event, _ = filterBackchannelSegments(event, turn.backchannels, false)
				if event != nil {
					turn.appendSegmentTranscript(event)
				}
			} else if alt := event.Alternatives[0]; strings.TrimSpace(alt.Text) != "" {
				text := strings.TrimSpace(alt.Text)
				turn.info.NewTranscript = strings.TrimSpace(turn.info.NewTranscript + " " + text)
				turn.info.TranscriptConfidence = alt.Confidence
				turn.info.Language = alt.Language
			}
		}
		va.mu.Unlock()
		if transcript != nil {
			turn.activity.Session.EmitUserInputTranscribed(*transcript)
		}
		if event != nil && event.Type == stt.SpeechEventRecognitionUsage {
			va.emitSTTMetrics(event)
		}
		return true
	}
	if turn.timer != nil {
		turn.timer.Stop()
		turn.timer = nil
	}
	if !turn.mergeSegments {
		if turn.drainErr != nil {
			err = turn.drainErr
		}
		delete(va.finalizingSTT, stream)
	}
	va.mu.Unlock()
	if turn.cancel != nil {
		turn.cancel()
	}
	_ = stream.Close()

	if turn.mergeSegments {
		defer func() {
			va.mu.Lock()
			delete(va.finalizingSTT, stream)
			va.mu.Unlock()
			close(turn.drainDone)
			turn.activity.notifyUserTurnUpdated()
		}()
		if turn.previousDrain != nil {
			select {
			case <-turn.previousDrain:
			case <-turn.activity.ctx.Done():
			}
		}
		va.mu.Lock()
		if turn.drainErr != nil {
			err = turn.drainErr
		}
		va.mu.Unlock()
	}
	if turn.mergeSegments && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !turn.activity.Session.isTearingDown() {
		va.emitError(stt.NewSTTError(turn.provider.Label(), fmt.Errorf("incomplete STT turn: %w", err), true), turn.provider)
	}
	if !errors.Is(err, io.EOF) || turn.activity.ctx.Err() != nil ||
		(turn.info.NewTranscript == "" && (turn.mergeSegments || !va.recognizeFinalizedSTTTurn(turn))) {
		if turn.info.detachedSpan != nil {
			stampSTTEvents(turn.info.detachedSpan, turn.info.sttEvents)
			turn.info.detachedSpan.End()
		}
		return true
	}
	if turn.info.StoppedSpeakingAt != nil {
		finalAt := turn.finalAt
		if finalAt.IsZero() {
			finalAt = time.Now()
		}
		turn.info.TranscriptionDelay = max(0, finalAt.Sub(unixSecondsToTime(*turn.info.StoppedSpeakingAt)).Seconds())
		turn.info.TranscriptionDelaySet = true
	}
	if !turn.mergeSegments {
		turn.activity.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Language: turn.info.Language, Transcript: turn.info.NewTranscript, IsFinal: true,
		})
	}
	if _, err := turn.activity.completeUserTurn(turn.activity.ctx, turn.info); err != nil {
		turn.activity.Session.Logger().Warnw("failed to complete finalized STT turn", err)
	}
	return true
}

func (turn *finalizingSTTTurn) appendSegmentTranscript(event *stt.SpeechEvent) {
	alt := event.Alternatives[0]
	text := strings.TrimSpace(alt.Text)
	if text == "" || rejectsZeroConfidenceTranscript(text, alt.Confidence) {
		return
	}
	if validSpeechTiming(event.SpeechStartTime, event.SpeechEndTime) {
		if turn.info.NewTranscript == "" {
			turn.info.StartedSpeakingAt = event.SpeechStartTime
		}
		turn.info.StoppedSpeakingAt = event.SpeechEndTime
	}
	turn.info.NewTranscript = strings.TrimSpace(turn.info.NewTranscript + " " + text)
	turn.info.Language = referenceTranscriptLanguage(turn.info.Language, alt.Language, text)
	turn.confidenceSum += alt.Confidence
	turn.confidenceCount++
	turn.info.TranscriptConfidence = turn.confidenceSum / float64(turn.confidenceCount)
	turn.finalAt = event.ReceivedAt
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
