package pipecat

import (
	"context"
	"fmt"
	"math"
	"os"
	"sync"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/cavos-io/rtp-agent/library/logger"
)

const (
	smartTurnONNXInputName    = "input_features"
	smartTurnONNXOutputName   = "logits"
	smartTurnONNXMelBins      = 80
	smartTurnONNXFrames       = 800
	smartTurnONNXFeatureCount = smartTurnONNXMelBins * smartTurnONNXFrames
)

type FeatureExtractor func(context.Context, []float32) ([]float32, error)

type smartTurnONNXRunner interface {
	RunSmartTurnONNX(context.Context, []float32) (float64, error)
}

type smartTurnONNXRunnerFunc func(context.Context, []float32) (float64, error)

func (f smartTurnONNXRunnerFunc) RunSmartTurnONNX(ctx context.Context, features []float32) (float64, error) {
	return f(ctx, features)
}

func newSmartTurnONNXEstimator(extractor FeatureExtractor, runner smartTurnONNXRunner) ProbabilityEstimator {
	return func(ctx context.Context, audio []float32) (float64, error) {
		if extractor == nil {
			return 0, fmt.Errorf("pipecat smart turn feature extractor is not configured")
		}
		if runner == nil {
			return 0, fmt.Errorf("pipecat smart turn ONNX runner is not configured")
		}
		features, err := extractor(ctx, audio)
		if err != nil {
			return 0, err
		}
		if len(features) != smartTurnONNXFeatureCount {
			return 0, fmt.Errorf("pipecat smart turn features length = %d, want %d", len(features), smartTurnONNXFeatureCount)
		}
		return runner.RunSmartTurnONNX(ctx, features)
	}
}

type SmartTurnONNXOptions struct {
	ModelPath          string
	ONNXRuntimeLibPath string
	FeatureExtractor   FeatureExtractor
}

var newSmartTurnWithONNXOptions = NewSmartTurnWithONNX

func NewLocalSmartTurn(opts ...SmartTurnOption) (*SmartTurn, error) {
	modelPath, err := smartTurnCPUModelPath()
	if err != nil {
		return nil, err
	}
	return newSmartTurnWithONNXOptions(SmartTurnONNXOptions{
		ModelPath:        modelPath,
		FeatureExtractor: NewWhisperFeatureExtractor().Extract,
	}, opts...)
}

func NewSmartTurnWithONNX(options SmartTurnONNXOptions, opts ...SmartTurnOption) (*SmartTurn, error) {
	runner, err := newSmartTurnONNXRunner(options.ModelPath, options.ONNXRuntimeLibPath)
	if err != nil {
		return nil, err
	}
	logger.Logger.Infow("smart_turn.backend", "backend", "local", "model_path", options.ModelPath)
	detector, err := newSmartTurnWithONNXRunner(options.FeatureExtractor, runner, opts...)
	if err != nil {
		_ = runner.session.Destroy()
		return nil, err
	}
	detector.closeRunner = runner.session.Destroy
	return detector, nil
}

func newSmartTurnWithONNXRunner(extractor FeatureExtractor, runner smartTurnONNXRunner, opts ...SmartTurnOption) (*SmartTurn, error) {
	if extractor == nil {
		extractor = NewWhisperFeatureExtractor().Extract
	}
	detector := NewSmartTurn(append([]SmartTurnOption{
		WithProbabilityEstimator(newSmartTurnONNXEstimator(extractor, runner)),
	}, opts...)...)
	return detector, nil
}

var smartTurnONNXRuntime = struct {
	sync.Mutex
	initialized bool
}{}

func initializeSmartTurnONNXRuntime(configuredPath string) error {
	smartTurnONNXRuntime.Lock()
	defer smartTurnONNXRuntime.Unlock()
	if smartTurnONNXRuntime.initialized || ort.IsInitialized() {
		return nil
	}

	libPath := configuredPath
	if libPath == "" {
		libPath = os.Getenv("ONNXRUNTIME_LIB_PATH")
	}
	if libPath == "" {
		for _, candidate := range []string{
			"/opt/homebrew/opt/onnxruntime/lib/libonnxruntime.dylib",
			"/usr/local/opt/onnxruntime/lib/libonnxruntime.dylib",
			"/opt/homebrew/lib/libonnxruntime.dylib",
			"/usr/local/lib/libonnxruntime.dylib",
			"/usr/local/lib/libonnxruntime.so",
			"/usr/lib/libonnxruntime.so",
		} {
			if _, err := os.Stat(candidate); err == nil {
				libPath = candidate
				break
			}
		}
	}
	if libPath == "" {
		libPath = "/usr/local/lib/libonnxruntime.so"
	}

	ort.SetSharedLibraryPath(libPath)
	if err := ort.InitializeEnvironment(); err != nil {
		return fmt.Errorf("initialize ONNX Runtime: %w; install ONNX Runtime or set ONNXRUNTIME_LIB_PATH", err)
	}
	smartTurnONNXRuntime.initialized = true
	return nil
}

type smartTurnONNXSessionRunner struct {
	session   *ort.DynamicAdvancedSession
	sessionMu sync.Mutex
}

func newSmartTurnONNXRunner(modelPath string, runtimeLibPath string) (*smartTurnONNXSessionRunner, error) {
	if modelPath == "" {
		return nil, fmt.Errorf("pipecat smart turn ONNX model path is required")
	}
	info, err := os.Stat(modelPath)
	if err != nil {
		return nil, fmt.Errorf("pipecat smart turn ONNX model file not available at %s: %w", modelPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("pipecat smart turn ONNX model path is a directory: %s", modelPath)
	}
	if err := initializeSmartTurnONNXRuntime(runtimeLibPath); err != nil {
		return nil, err
	}
	options, err := ort.NewSessionOptions()
	if err != nil {
		return nil, fmt.Errorf("create smart turn ONNX session options: %w", err)
	}
	defer options.Destroy()
	// Match build_session in Smart Turn's inference.py.
	if err := options.SetExecutionMode(ort.ExecutionModeSequential); err != nil {
		return nil, fmt.Errorf("set smart turn ONNX execution mode: %w", err)
	}
	if err := options.SetInterOpNumThreads(1); err != nil {
		return nil, fmt.Errorf("set smart turn ONNX inter-op threads: %w", err)
	}
	if err := options.SetGraphOptimizationLevel(ort.GraphOptimizationLevelEnableAll); err != nil {
		return nil, fmt.Errorf("set smart turn ONNX graph optimization level: %w", err)
	}
	session, err := ort.NewDynamicAdvancedSession(
		modelPath,
		[]string{smartTurnONNXInputName},
		[]string{smartTurnONNXOutputName},
		options,
	)
	if err != nil {
		return nil, fmt.Errorf("create pipecat smart turn ONNX session: %w", err)
	}
	return &smartTurnONNXSessionRunner{session: session}, nil
}

func (r *smartTurnONNXSessionRunner) RunSmartTurnONNX(ctx context.Context, features []float32) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(features) != smartTurnONNXFeatureCount {
		return 0, fmt.Errorf("pipecat smart turn features length = %d, want %d", len(features), smartTurnONNXFeatureCount)
	}

	inputTensor, err := ort.NewTensor(ort.NewShape(1, smartTurnONNXMelBins, smartTurnONNXFrames), features)
	if err != nil {
		return 0, fmt.Errorf("create pipecat smart turn input tensor: %w", err)
	}
	defer inputTensor.Destroy()

	outputs := []ort.Value{nil}
	r.sessionMu.Lock()
	runOptions, optionErr := ort.NewRunOptions()
	if optionErr != nil {
		r.sessionMu.Unlock()
		return 0, optionErr
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = runOptions.Terminate(); close(canceled) })
	err = r.session.RunWithOptions([]ort.Value{inputTensor}, outputs, runOptions)
	if !stop() {
		<-canceled
	}
	_ = runOptions.Destroy()
	r.sessionMu.Unlock()
	defer destroySmartTurnONNXValues(outputs)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("run pipecat smart turn ONNX inference: %w", err)
	}

	output, ok := outputs[0].(*ort.Tensor[float32])
	if !ok || len(output.GetData()) == 0 {
		return 0, fmt.Errorf("pipecat smart turn ONNX output tensor has unexpected type %T", outputs[0])
	}
	probability := float64(output.GetData()[0])
	if math.IsNaN(probability) || math.IsInf(probability, 0) {
		return 0, fmt.Errorf("pipecat smart turn ONNX probability is not finite: %v", probability)
	}
	return probability, nil
}

func destroySmartTurnONNXValues(values []ort.Value) {
	for _, value := range values {
		if value != nil {
			_ = value.Destroy()
		}
	}
}
