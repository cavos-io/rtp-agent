package cavos

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/cavos-io/rtp-agent/adapter/cavos/spec"
	"github.com/cavos-io/rtp-agent/adapter/pipecat"
	"github.com/cavos-io/rtp-agent/core/agent"
	"github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/library/logger"
)

const defaultSmartTurnGRPCAddr = "localhost:9001"

const (
	defaultSmartTurnSampleRate   = 16000
	defaultSmartTurnMaxAudioSecs = 8
)

const (
	smartTurnMelBins   = 80
	smartTurnTimeSteps = 800
)

// SmartTurn is an audio end-of-turn detector backed by the grpc-llm
// SmartTurnServiceV1 service. The client extracts mel features locally and ships
// the mel spectrogram; the server runs ONNX inference only.
type SmartTurn struct {
	unlikelyThreshold  *float64
	minSilenceDuration time.Duration
	predictionTimeout  time.Duration
	conn               *grpc.ClientConn
	client             spec.SmartTurnServiceV1Client
	addr               string
	sampleRate         int
	maxAudioSecs       int
	extractor          *pipecat.WhisperFeatureExtractor
	mu                 sync.Mutex
	closed             bool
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
// By default the remote service supplies the completion verdict.
func WithUnlikelyThreshold(threshold float64) SmartTurnOption {
	return func(s *SmartTurn) {
		if threshold >= 0 && threshold <= 1 {
			s.unlikelyThreshold = &threshold
		}
	}
}

func WithSmartTurnAddr(addr string) SmartTurnOption {
	return func(s *SmartTurn) {
		if addr != "" {
			s.addr = addr
		}
	}
}

func WithSmartTurnSampleRate(rate int) SmartTurnOption {
	return func(s *SmartTurn) {
		if rate > 0 {
			s.sampleRate = rate
		}
	}
}

func WithSmartTurnMaxAudioSecs(secs int) SmartTurnOption {
	return func(s *SmartTurn) {
		if secs > 0 {
			s.maxAudioSecs = secs
		}
	}
}

func NewSmartTurn(opts ...SmartTurnOption) (*SmartTurn, error) {
	s := &SmartTurn{
		minSilenceDuration: 200 * time.Millisecond,
		predictionTimeout:  time.Second,
		addr:               defaultSmartTurnGRPCAddr,
		sampleRate:         defaultSmartTurnSampleRate,
		maxAudioSecs:       defaultSmartTurnMaxAudioSecs,
		extractor:          pipecat.NewWhisperFeatureExtractor(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.sampleRate != defaultSmartTurnSampleRate {
		return nil, fmt.Errorf("cavos smart turn v3.2 requires %d Hz audio", defaultSmartTurnSampleRate)
	}
	conn, err := grpc.NewClient(s.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("cavos smart turn: dial %s: %w", s.addr, err)
	}
	s.conn = conn
	s.client = spec.NewSmartTurnServiceV1Client(conn)
	logger.Logger.Infow("smart_turn.backend", "backend", "grpc", "grpc_addr", s.addr)
	logger.Logger.Infow("smart_turn.grpc_channel_open", "addr", s.addr)
	return s, nil
}

func (s *SmartTurn) predict(ctx context.Context, samples []float32) (agent.AudioTurnResult, error) {
	if len(samples) == 0 {
		return agent.AudioTurnResult{}, nil
	}

	samples = pipecat.SmartTurnAudioWindow(samples, s.maxAudioSecs, s.sampleRate)

	s.mu.Lock()
	features, err := s.extractor.Extract(ctx, samples)
	s.mu.Unlock()
	if err != nil {
		return agent.AudioTurnResult{}, fmt.Errorf("cavos smart turn extract: %w", err)
	}

	resp, err := s.client.Predict(ctx, &spec.SmartTurnRequest{
		Features:  encodeFloat32LE(features),
		MelBins:   smartTurnMelBins,
		TimeSteps: smartTurnTimeSteps,
	})
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) && status.Code(err) == codes.Canceled {
			logger.Logger.Debugw("smart_turn.grpc_canceled", "addr", s.addr, "error", err)
		} else {
			logger.Logger.Errorw("smart_turn.grpc_failed", err, "addr", s.addr)
		}
		return agent.AudioTurnResult{}, fmt.Errorf("cavos smart turn predict: %w", err)
	}
	result := agent.AudioTurnResult{
		Probability: float64(resp.GetProbability()),
		InferenceMs: float64(resp.GetInferenceMs()),
		IsComplete:  resp.GetIsComplete(),
	}
	if s.unlikelyThreshold != nil {
		result.IsComplete = result.Probability >= *s.unlikelyThreshold
	}
	logger.Logger.Infow("smart_turn.grpc_result",
		"probability", result.Probability,
		"inference_ms", result.InferenceMs,
		"is_complete", result.IsComplete)
	return result, nil
}

func (s *SmartTurn) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func (s *SmartTurn) Capabilities() agent.TurnDetectorCapabilities {
	return agent.TurnDetectorCapabilities{Input: agent.TurnDetectorInputAudio, MinSilenceDuration: s.minSilenceDuration}
}

// framesToMono resamples each PCM16 frame to sampleRate and downmixes to mono,
// returning normalized float32 samples [-1,1]. Invalid/empty frames are skipped.
func framesToMono(frames []*model.AudioFrame, sampleRate int) ([]float32, error) {
	var samples []float32
	for _, frame := range frames {
		if frame == nil || len(frame.Data) == 0 || frame.SampleRate == 0 || frame.NumChannels == 0 {
			continue
		}
		f, err := audio.ResampleAudioFrame(frame, uint32(sampleRate))
		if err != nil {
			return nil, err
		}
		if len(f.Data)%2 != 0 {
			return nil, fmt.Errorf("odd PCM16 byte length %d", len(f.Data))
		}
		ch := int(f.NumChannels)
		if ch < 1 {
			ch = 1
		}
		groups := (len(f.Data) / 2) / ch
		for i := 0; i < groups; i++ {
			acc := 0
			for c := 0; c < ch; c++ {
				off := (i*ch + c) * 2
				acc += int(int16(binary.LittleEndian.Uint16(f.Data[off:])))
			}
			samples = append(samples, float32(acc)/float32(ch)/32768.0)
		}
	}
	return samples, nil
}

func encodeFloat32LE(samples []float32) []byte {
	out := make([]byte, len(samples)*4)
	for i, v := range samples {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(v))
	}
	return out
}
