package pipecat

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/agent"
)

func TestPipecatPluginMetadataMatchesReferenceNamespace(t *testing.T) {
	if PluginTitle != "rtp-agent.plugins.pipecat" {
		t.Fatalf("PluginTitle = %q, want rtp-agent.plugins.pipecat", PluginTitle)
	}
	if PluginVersion == "" {
		t.Fatalf("PluginVersion = %q, want non-empty project release version", PluginVersion)
	}
	if PluginPackage != "rtp-agent.plugins.pipecat" {
		t.Fatalf("PluginPackage = %q, want rtp-agent.plugins.pipecat", PluginPackage)
	}
}

func TestSmartTurnWindowPadsShortAudioAtBeginning(t *testing.T) {
	audio := []float32{0.25, -0.5, 0.75}

	window := SmartTurnAudioWindow(audio, 8, 16000)

	if len(window) != 8*16000 {
		t.Fatalf("window length = %d, want %d", len(window), 8*16000)
	}
	tail := window[len(window)-len(audio):]
	for i, want := range audio {
		if tail[i] != want {
			t.Fatalf("tail[%d] = %v, want %v", i, tail[i], want)
		}
	}
	for i, got := range window[:len(window)-len(audio)] {
		if got != 0 {
			t.Fatalf("padding sample %d = %v, want 0", i, got)
		}
	}
}

func TestSmartTurnWindowKeepsLastEightSeconds(t *testing.T) {
	audio := make([]float32, 8*16000+4)
	for i := range audio {
		audio[i] = float32(i)
	}

	window := SmartTurnAudioWindow(audio, 8, 16000)

	if len(window) != 8*16000 {
		t.Fatalf("window length = %d, want %d", len(window), 8*16000)
	}
	if window[0] != 4 {
		t.Fatalf("first window sample = %v, want 4", window[0])
	}
	if window[len(window)-1] != float32(len(audio)-1) {
		t.Fatalf("last window sample = %v, want %v", window[len(window)-1], float32(len(audio)-1))
	}
}

func TestSmartTurnStreamUsesStrictCompletionThreshold(t *testing.T) {
	for _, probability := range []float64{0.5, 0.500001} {
		detector := NewSmartTurn(WithProbabilityEstimator(func(context.Context, []float32) (float64, error) {
			return probability, nil
		}))
		result, err := predictSmartTurnFrames(t, detector, []int16{32767})
		if err != nil {
			t.Fatal(err)
		}
		if result.Probability != probability || result.IsComplete != (probability > 0.5) {
			t.Fatalf("prediction = %+v at probability %v", result, probability)
		}
	}
}

func TestSmartTurnStreamNormalizesAndConcatenatesPCM(t *testing.T) {
	var got []float32
	detector := NewSmartTurn(WithProbabilityEstimator(func(_ context.Context, audio []float32) (float64, error) {
		got = append([]float32(nil), audio...)
		return 0.9, nil
	}))

	result, err := predictSmartTurnFrames(t, detector, []int16{16384}, []int16{-16384})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsComplete || result.Probability != 0.9 {
		t.Fatalf("prediction = %+v", result)
	}
	if len(got) != 8*16000 {
		t.Fatalf("estimator audio length = %d, want %d", len(got), 8*16000)
	}
	if got[len(got)-2] != 0.5 || got[len(got)-1] != -0.5 {
		t.Fatalf("estimator audio tail = %v, want [0.5 -0.5]", got[len(got)-2:])
	}
}

func TestSmartTurnStreamPropagatesEstimatorError(t *testing.T) {
	cause := errors.New("estimator failed")
	detector := NewSmartTurn(WithProbabilityEstimator(func(context.Context, []float32) (float64, error) {
		return 0, cause
	}))

	if _, err := predictSmartTurnFrames(t, detector, []int16{1}); !errors.Is(err, cause) {
		t.Fatalf("predict error = %v, want %v", err, cause)
	}
}

func predictSmartTurnFrames(t *testing.T, detector *SmartTurn, frames ...[]int16) (agent.AudioTurnResult, error) {
	t.Helper()
	ctx := t.Context()
	stream, err := detector.Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var start time.Duration
	for _, frame := range frames {
		if err := stream.PushAudio(turnFrame(frame...), start); err != nil {
			t.Fatal(err)
		}
		start += sampleDuration(len(frame))
	}
	return stream.Predict(ctx)
}
