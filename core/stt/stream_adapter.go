package stt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/vad"
	"github.com/cavos-io/rtp-agent/library/logger"
)

// StreamAdapter converts a non-streaming STT into a streaming STT by coupling it with a VAD.
// It buffers audio frames and sends them to the underlying STT Recognize method when the VAD detects speech.
type StreamAdapter struct {
	MetricsEmitter
	ErrorEmitter
	mu                  sync.Mutex
	stt                 STT
	vad                 vad.VAD
	metricsUnsubscribes []func()
	ownsVAD             bool
	streams             map[*streamAdapterWrapper]struct{}
	closeDone           chan struct{}
	closeErr            error
}

type StreamAdapterOption func(*StreamAdapter)

// WithOwnedVAD makes the adapter close the VAD when the adapter closes.
// Use it only when the VAD is not shared with another consumer.
func WithOwnedVAD() StreamAdapterOption {
	return func(a *StreamAdapter) { a.ownsVAD = true }
}

func NewStreamAdapter(stt STT, vad vad.VAD, opts ...StreamAdapterOption) *StreamAdapter {
	a := &StreamAdapter{
		stt: stt,
		vad: vad,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}

	if a.ownsVAD {
		a.streams = make(map[*streamAdapterWrapper]struct{})
	}

	return a
}

func (a *StreamAdapter) Label() string {
	return "stt.StreamAdapter"
}

func (a *StreamAdapter) Capabilities() STTCapabilities {
	return STTCapabilities{Streaming: true, OfflineRecognize: true}
}

func (a *StreamAdapter) WrappedSTT() STT {
	return a.stt
}

func (a *StreamAdapter) Model() string {
	return Model(a.stt)
}

func (a *StreamAdapter) Provider() string {
	return Provider(a.stt)
}

func (a *StreamAdapter) Prewarm() {
}

func (a *StreamAdapter) Close() error {
	a.mu.Lock()
	if a.ownsVAD && a.closeDone != nil {
		done := a.closeDone
		a.mu.Unlock()
		<-done

		return a.closeErr
	}

	if a.ownsVAD {
		a.closeDone = make(chan struct{})
	}
	unsubscribes := append([]func(){}, a.metricsUnsubscribes...)
	a.metricsUnsubscribes = nil

	streams := make([]*streamAdapterWrapper, 0, len(a.streams))
	for stream := range a.streams {
		streams = append(streams, stream)
	}
	a.mu.Unlock()

	for _, unsubscribe := range unsubscribes {
		unsubscribe()
	}

	if !a.ownsVAD {
		return nil
	}

	var errs []error

	for _, stream := range streams {
		if err := stream.Close(); err != nil {
			errs = append(errs, err)
		}

		<-stream.runDone

		if stream.inputDone != nil {
			<-stream.inputDone
		}
	}

	if closer, ok := a.vad.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	} else {
		errs = append(errs, fmt.Errorf("owned VAD %T does not implement Close() error", a.vad))
	}

	a.mu.Lock()
	a.closeErr = errors.Join(errs...)
	close(a.closeDone)
	a.mu.Unlock()

	return a.closeErr
}

func (a *StreamAdapter) OnMetricsCollected(handler STTMetricsHandler) func() {
	localUnsubscribe := a.MetricsEmitter.OnMetricsCollected(handler)
	providerUnsubscribes := make([]func(), 0, 1)
	if collector, ok := a.stt.(metricsCollectorSTT); ok {
		providerUnsubscribes = append(providerUnsubscribes, collector.OnMetricsCollected(handler))
	}
	a.mu.Lock()
	a.metricsUnsubscribes = append(a.metricsUnsubscribes, providerUnsubscribes...)
	a.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			localUnsubscribe()
			for _, unsubscribe := range providerUnsubscribes {
				unsubscribe()
			}
		})
	}
}

func (a *StreamAdapter) OnError(handler STTErrorHandler) func() {
	return a.ErrorEmitter.OnError(handler)
}

func (a *StreamAdapter) Recognize(ctx context.Context, frames []*model.AudioFrame, language string) (*SpeechEvent, error) {
	return a.stt.Recognize(ctx, frames, language)
}

type streamAdapterWrapper struct {
	adapter  *StreamAdapter
	ctx      context.Context
	cancel   context.CancelFunc
	language string

	eventCh   chan *SpeechEvent
	errCh     chan error
	inputCh   chan streamAdapterInput
	doneCh    chan struct{}
	runDone   chan struct{}
	inputDone chan struct{}

	mu          sync.Mutex
	closed      bool
	doneClosed  bool
	terminalErr error
	drained     bool
	inputEnded  bool
	frameBuffer []*model.AudioFrame
	vadStream   vad.VADStream
	rateGuard   SampleRateGuard
	startOffset float64
	startTime   float64
}

// StreamAdapterWrapper is kept public for LiveKit Agents API compatibility.
type StreamAdapterWrapper = streamAdapterWrapper

type streamAdapterInput struct {
	frame *model.AudioFrame
	flush bool
	end   bool
}

func (a *StreamAdapter) Stream(ctx context.Context, language string) (RecognizeStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	w := &streamAdapterWrapper{
		adapter:   a,
		ctx:       ctx,
		cancel:    cancel,
		language:  language,
		eventCh:   make(chan *SpeechEvent, 100),
		errCh:     make(chan error, 1),
		inputCh:   make(chan streamAdapterInput, 100),
		doneCh:    make(chan struct{}),
		runDone:   make(chan struct{}),
		startTime: streamStartTimeNow(),
	}

	if a.ownsVAD {
		a.mu.Lock()
		if a.closeDone != nil {
			a.mu.Unlock()
			cancel()

			return nil, errors.New("STT stream adapter closed")
		}

		a.streams[w] = struct{}{}
		a.mu.Unlock()
	}
	go w.run()
	return w, nil
}

func (w *streamAdapterWrapper) run() {
	defer func() {
		w.markClosedFromRun()
		close(w.eventCh)

		if w.adapter.ownsVAD {
			w.adapter.mu.Lock()
			delete(w.adapter.streams, w)
			w.adapter.mu.Unlock()
		}

		close(w.runDone)
	}()

	if w.ctx.Err() != nil {
		return
	}

	vadStream, err := w.adapter.vad.Stream(w.ctx)
	if err != nil {
		logger.Logger.Errorw("Failed to start VAD stream in StreamAdapter", err)
		w.sendErr(err)
		return
	}
	if isNilVADStream(vadStream) {
		err := fmt.Errorf("nil VAD stream")
		logger.Logger.Errorw("Failed to start VAD stream in StreamAdapter", err)
		w.sendErr(err)
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()

		_ = vadStream.Close()

		return
	}
	w.vadStream = vadStream
	w.mu.Unlock()
	defer w.closeVADStream()

	// Goroutine to push frames to VAD and buffer them
	w.inputDone = make(chan struct{})
	go func() {
		defer close(w.inputDone)
		for {
			select {
			case <-w.ctx.Done():
				return
			case <-w.doneCh:
				return
			case input, ok := <-w.inputCh:
				if !ok {
					return
				}
				if input.flush {
					if err := vadStream.Flush(); err != nil {
						w.sendErr(err)
						return
					}
					continue
				}
				if input.end {
					if err := vadStream.EndInput(); err != nil {
						w.sendErr(err)
					}
					return
				}
				w.mu.Lock()
				w.frameBuffer = append(w.frameBuffer, input.frame)
				w.mu.Unlock()
				if err := vadStream.PushFrame(input.frame); err != nil {
					w.mu.Lock()
					if n := len(w.frameBuffer); n > 0 && w.frameBuffer[n-1] == input.frame {
						w.frameBuffer = w.frameBuffer[:n-1]
					}
					w.mu.Unlock()
					w.sendErr(err)
					return
				}
			}
		}
	}()

	for {
		ev, err := vadStream.Next()
		if err != nil {
			if err == io.EOF {
				w.mu.Lock()
				w.drained = w.ctx.Err() == nil
				w.mu.Unlock()
			} else if err != context.Canceled {
				logger.Logger.Errorw("VAD stream error in StreamAdapter", err)
			}
			if err != io.EOF {
				w.sendErr(err)
			}
			return
		}

		switch ev.Type {
		case vad.VADEventStartOfSpeech:
			w.emitEvent(&SpeechEvent{Type: SpeechEventStartOfSpeech})

			w.mu.Lock()
			if len(ev.Frames) > 0 {
				w.frameBuffer = make([]*model.AudioFrame, 0, len(ev.Frames))
				w.frameBuffer = append(w.frameBuffer, ev.Frames...)
			}
			w.mu.Unlock()

		case vad.VADEventEndOfSpeech:
			start, end := w.segmentTiming(ev)
			w.emitEvent(&SpeechEvent{Type: SpeechEventEndOfSpeech, SpeechStartTime: start, SpeechEndTime: end})

			w.mu.Lock()
			var frames []*model.AudioFrame
			if len(ev.Frames) > 0 {
				frames = ev.Frames // Use frames provided by VAD EndOfSpeech if available
			} else {
				// Otherwise use our accumulated buffer
				frames = make([]*model.AudioFrame, len(w.frameBuffer))
				copy(frames, w.frameBuffer)
			}
			w.frameBuffer = make([]*model.AudioFrame, 0)
			w.mu.Unlock()

			submittedAt := time.Now()
			res, err := w.adapter.stt.Recognize(w.ctx, frames, w.language)
			if err == nil && res != nil && len(res.Alternatives) > 0 && res.Alternatives[0].Text != "" {
				w.mu.Lock()
				closed := w.closed
				w.mu.Unlock()
				if !closed {
					alt := res.Alternatives[0]
					if alt.SpeakerID == "" && len(frames) > 0 && frames[len(frames)-1] != nil {
						alt.SpeakerID = frames[len(frames)-1].ParticipantID
					}
					w.emitEvent(&SpeechEvent{
						Type:             SpeechEventFinalTranscript,
						RequestID:        res.RequestID,
						Alternatives:     []SpeechData{alt},
						SpeechStartTime:  start,
						SpeechEndTime:    end,
						AudioSubmittedAt: submittedAt,
					})
				}
			} else if err != nil {
				logger.Logger.Warnw("StreamAdapter STT Recognize failed", err)
				w.sendErr(err)
				return
			}
		}
	}
}

func (w *streamAdapterWrapper) segmentTiming(ev *vad.VADEvent) (*float64, *float64) {
	// VAD timestamps are relative to the input PCM, even if recognition of a
	// preceding segment delayed reading this event.
	end := ev.Timestamp - ev.SilenceDuration
	start := end - ev.SpeechDuration
	if !(end > 0 && ev.SpeechDuration > 0) || math.IsInf(end, 0) || math.IsInf(start, 0) {
		return nil, nil
	}
	origin := w.StartTime()
	start, end = origin+max(0, start), origin+end
	return &start, &end
}

func (w *streamAdapterWrapper) emitEvent(ev *SpeechEvent) {
	select {
	case w.eventCh <- ev:
	case <-w.ctx.Done():
	case <-w.doneCh:
	}
}

func (w *streamAdapterWrapper) sendErr(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	w.terminalErr = err
	w.mu.Unlock()
	select {
	case w.errCh <- err:
	default:
	}
}

func (w *streamAdapterWrapper) StartTimeOffset() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startOffset
}

func (w *streamAdapterWrapper) SetStartTimeOffset(offset float64) {
	if offset < 0 {
		panic("start_time_offset must be non-negative")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startOffset = offset
}

func (w *streamAdapterWrapper) StartTime() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startTime
}

func (w *streamAdapterWrapper) SetStartTime(startTime float64) {
	if startTime < 0 {
		panic("start_time must be non-negative")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startTime = startTime
}

func (w *streamAdapterWrapper) PushFrame(frame *model.AudioFrame) error {
	w.mu.Lock()
	if w.inputEnded {
		w.mu.Unlock()
		return fmt.Errorf("stream input ended")
	}
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("stream closed")
	}
	if err := w.rateGuard.Check(frame); err != nil {
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()

	return w.enqueueInput(streamAdapterInput{frame: frame})
}

func (w *streamAdapterWrapper) Flush() error {
	w.mu.Lock()
	if w.inputEnded {
		w.mu.Unlock()
		return fmt.Errorf("stream input ended")
	}
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("stream closed")
	}
	w.mu.Unlock()

	return w.enqueueInput(streamAdapterInput{flush: true})
}

func (w *streamAdapterWrapper) EndInput() error {
	w.mu.Lock()
	if w.inputEnded {
		w.mu.Unlock()
		return fmt.Errorf("stream input ended")
	}
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("stream closed")
	}
	w.inputEnded = true
	w.mu.Unlock()

	if err := w.enqueueInput(streamAdapterInput{flush: true}); err != nil {
		return err
	}
	return w.enqueueInput(streamAdapterInput{end: true})
}

func (w *streamAdapterWrapper) enqueueInput(input streamAdapterInput) error {
	select {
	case <-w.doneCh:
		return fmt.Errorf("stream closed")
	default:
	}

	select {
	case <-w.doneCh:
		return fmt.Errorf("stream closed")
	case <-w.ctx.Done():
		return fmt.Errorf("stream closed")
	case w.inputCh <- input:
		return nil
	}
}

func (w *streamAdapterWrapper) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.inputEnded = true
	w.closed = true
	w.closeInputLocked()
	w.mu.Unlock()

	w.cancel()
	return w.closeVADStream()
}

func (w *streamAdapterWrapper) markClosedFromRun() {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		w.closeInputLocked()
	}
	w.mu.Unlock()
	w.cancel()
}

func (w *streamAdapterWrapper) closeInputLocked() {
	if !w.doneClosed {
		close(w.doneCh)
		w.doneClosed = true
	}
}

func (w *streamAdapterWrapper) closeVADStream() error {
	w.mu.Lock()
	vadStream := w.vadStream
	w.vadStream = nil
	w.mu.Unlock()
	if !isNilVADStream(vadStream) {
		return vadStream.Close()
	}
	return nil
}

func isNilVADStream(stream vad.VADStream) bool {
	if stream == nil {
		return true
	}
	value := reflect.ValueOf(stream)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (w *streamAdapterWrapper) Next() (*SpeechEvent, error) {
	select {
	case err := <-w.errCh:
		if err != nil {
			return nil, w.nextClosedErr(err)
		}
	default:
	}

	select {
	case err := <-w.errCh:
		if err != nil {
			return nil, w.nextClosedErr(err)
		}
		return nil, w.nextClosedErr(nil)
	case ev, ok := <-w.eventCh:
		if ok {
			return ev, nil
		}
		w.mu.Lock()
		err := w.terminalErr
		w.mu.Unlock()
		if err != nil {
			return nil, w.nextClosedErr(err)
		}
		return nil, w.nextClosedErr(nil)
	case <-w.ctx.Done():
		w.mu.Lock()
		err := w.terminalErr
		drained := w.drained
		w.mu.Unlock()
		if err != nil {
			return nil, w.nextClosedErr(err)
		}
		// A graceful EndInput can finish run and cancel its context while
		// finals are still buffered. Deliver them before returning EOF.
		if drained {
			select {
			case ev, ok := <-w.eventCh:
				if ok {
					return ev, nil
				}
			default:
			}
		}
		return nil, w.nextClosedErr(w.ctx.Err())
	}
}

func (w *streamAdapterWrapper) nextClosedErr(err error) error {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed && (err == nil || errors.Is(err, context.Canceled)) {
		return io.EOF
	}
	if err != nil {
		return err
	}
	return context.Canceled
}
