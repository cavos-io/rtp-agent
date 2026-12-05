package pipecat

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/agent"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/library/logger"
)

const (
	defaultSmartTurnSampleRate = 16000
	defaultSmartTurnWindowSec  = 8
)

type SmartTurnPrediction int

const (
	SmartTurnIncomplete SmartTurnPrediction = 0
	SmartTurnComplete   SmartTurnPrediction = 1
)

type SmartTurnResult struct {
	Prediction  SmartTurnPrediction
	Probability float64
}

type ProbabilityEstimator func(context.Context, []float32) (float64, error)

type SmartTurn struct {
	unlikelyThreshold  float64
	minSilenceDuration time.Duration
	predictionTimeout  time.Duration
	lifecycleMu        sync.Mutex
	closed             bool
	gate               chan struct{}
	closeRunner        func() error
	estimator          ProbabilityEstimator
	sampleRate         int
	windowSec          int
}

type SmartTurnOption func(*SmartTurn)

// WithMinSilenceDuration sets the silence required before requesting a prediction.
// The default is 200 ms. Non-positive durations are ignored.
func WithMinSilenceDuration(duration time.Duration) SmartTurnOption {
	return func(s *SmartTurn) {
		if duration > 0 {
			s.minSilenceDuration = duration
		}
	}
}

// WithPredictionTimeout sets the streaming prediction budget enforced by the agent.
// The default is one second. Non-positive timeouts are ignored.
func WithPredictionTimeout(timeout time.Duration) SmartTurnOption {
	return func(s *SmartTurn) {
		if timeout > 0 {
			s.predictionTimeout = timeout
		}
	}
}

// WithUnlikelyThreshold sets the completion cutoff for probabilities in [0, 1].
func WithUnlikelyThreshold(threshold float64) SmartTurnOption {
	return func(s *SmartTurn) {
		if threshold >= 0 && threshold <= 1 {
			s.unlikelyThreshold = threshold
		}
	}
}

func WithProbabilityEstimator(estimator ProbabilityEstimator) SmartTurnOption {
	return func(s *SmartTurn) {
		s.estimator = estimator
	}
}

func NewSmartTurn(opts ...SmartTurnOption) *SmartTurn {
	detector := &SmartTurn{
		unlikelyThreshold:  0.5,
		minSilenceDuration: 200 * time.Millisecond,
		predictionTimeout:  time.Second,
		gate:               make(chan struct{}, 1),
		sampleRate:         defaultSmartTurnSampleRate,
		windowSec:          defaultSmartTurnWindowSec,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(detector)
		}
	}
	return detector
}

func (s *SmartTurn) PredictEndpoint(ctx context.Context, audio []float32) (SmartTurnResult, error) {
	result, _, err := s.predictEndpoint(ctx, audio)
	return result, err
}

func (s *SmartTurn) predictEndpoint(ctx context.Context, audio []float32) (SmartTurnResult, time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SmartTurnResult{}, 0, err
	}
	if s == nil {
		return SmartTurnResult{}, 0, errors.New("pipecat smart turn detector is nil")
	}
	if s.estimator == nil {
		return SmartTurnResult{}, 0, errors.New("pipecat smart turn probability estimator is not configured")
	}
	select {
	case s.gate <- struct{}{}:
	case <-ctx.Done():
		return SmartTurnResult{}, 0, ctx.Err()
	}
	defer func() { <-s.gate }()
	s.lifecycleMu.Lock()
	closed := s.closed
	s.lifecycleMu.Unlock()
	if closed {
		return SmartTurnResult{}, 0, errors.New("smart turn detector closed")
	}
	window := SmartTurnAudioWindow(audio, s.windowSec, s.sampleRate)
	started := time.Now()
	probability, err := s.estimator(ctx, window)
	duration := time.Since(started)
	if err != nil {
		return SmartTurnResult{}, 0, err
	}
	if math.IsNaN(probability) || math.IsInf(probability, 0) || probability < 0 || probability > 1 {
		return SmartTurnResult{}, 0, fmt.Errorf("pipecat smart turn probability is not finite: %v", probability)
	}
	result := SmartTurnResult{Probability: probability, Prediction: SmartTurnIncomplete}
	if probability > s.unlikelyThreshold {
		result.Prediction = SmartTurnComplete
	}
	return result, duration, nil
}

func (s *SmartTurn) PredictFrame(ctx context.Context, frame *model.AudioFrame) (SmartTurnResult, error) {
	audio, err := PCM16MonoFloat32(frame)
	if err != nil {
		return SmartTurnResult{}, err
	}
	return s.PredictEndpoint(ctx, audio)
}

func (s *SmartTurn) PredictEndOfTurnAudio(ctx context.Context, frames []*model.AudioFrame) (agent.AudioTurnResult, error) {
	audio := make([]float32, 0)
	for _, frame := range frames {
		frameAudio, err := PCM16MonoFloat32(frame)
		if err != nil {
			return agent.AudioTurnResult{}, err
		}
		audio = append(audio, frameAudio...)
	}
	start := time.Now()
	result, err := s.PredictEndpoint(ctx, audio)
	if err != nil {
		logger.Logger.Errorw("smart_turn.inference_failed", err)
		return agent.AudioTurnResult{}, err
	}
	out := agent.AudioTurnResult{
		Probability: result.Probability,
		InferenceMs: float64(time.Since(start).Microseconds()) / 1000.0,
		IsComplete:  result.Prediction == SmartTurnComplete,
	}
	logger.Logger.Infow("smart_turn.result",
		"probability", out.Probability,
		"inference_ms", out.InferenceMs,
		"is_complete", out.IsComplete)
	return out, nil
}

func SmartTurnAudioWindow(audio []float32, nSeconds int, sampleRate int) []float32 {
	maxSamples := nSeconds * sampleRate
	if maxSamples <= 0 {
		return nil
	}
	if len(audio) > maxSamples {
		return append([]float32(nil), audio[len(audio)-maxSamples:]...)
	}
	window := make([]float32, maxSamples)
	copy(window[maxSamples-len(audio):], audio)
	return window
}

func PCM16MonoFloat32(frame *model.AudioFrame) ([]float32, error) {
	if frame == nil {
		return nil, errors.New("pipecat smart turn audio frame nil")
	}
	if frame.SampleRate != defaultSmartTurnSampleRate {
		return nil, fmt.Errorf("pipecat smart turn requires %dHz audio, got %dHz", defaultSmartTurnSampleRate, frame.SampleRate)
	}
	if frame.NumChannels != 1 {
		return nil, fmt.Errorf("pipecat smart turn requires mono audio, got %d channels", frame.NumChannels)
	}
	if frame.SamplesPerChannel == 0 {
		return nil, errors.New("pipecat smart turn audio frame samples per channel zero")
	}
	expectedDataLength := int(frame.SamplesPerChannel) * 2
	if len(frame.Data) != expectedDataLength {
		return nil, fmt.Errorf("pipecat smart turn audio frame data length = %d, want %d", len(frame.Data), expectedDataLength)
	}
	audio := make([]float32, frame.SamplesPerChannel)
	for i := range audio {
		offset := i * 2
		sample := int16(binary.LittleEndian.Uint16(frame.Data[offset : offset+2]))
		audio[i] = float32(sample) / 32768.0
	}
	return audio, nil
}

// Close releases the shared model. Applications call this after closing sessions.
func (s *SmartTurn) Close() error {
	if s == nil || s.gate == nil {
		return nil
	}
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.closeRunner != nil {
		return s.closeRunner()
	}
	return nil
}
