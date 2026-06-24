package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/agent"
	workeripc "github.com/cavos-io/rtp-agent/interface/worker/ipc"
	"github.com/cavos-io/rtp-agent/library/logger"
	mathutil "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/utils"
	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultWorkerVersion  = "1.0.0"
	defaultMaxRetry       = 16
	defaultJobMemoryWarn  = 500
	defaultDrainTimeout   = 1800
	defaultSessionEnd     = 300
	defaultProcessTimeout = 10
	defaultLoadThreshold  = 0.7
	defaultProdLogLevel   = "INFO"
	defaultDevLogLevel    = "DEBUG"
	defaultProdHTTPPort   = 8081
	defaultDevHTTPPort    = 0

	rtcSessionRequiredMessage = "No RTC session entrypoint has been registered.\n" +
		"Define one using the @server.rtc_session() decorator, for example:\n" +
		"    @server.rtc_session(agent_name=\"my_agent\")\n" +
		"    async def my_agent(ctx: JobContext):\n" +
		"        ...\n"

	duplicateRTCSessionMessage = "The AgentServer currently only supports registering only one rtc_session"
)

type workerReferenceError string

func (e workerReferenceError) Error() string {
	return string(e)
}

var localEntrypointCloseWait = 15 * time.Second

func defaultJobExecutorType() JobExecutorType {
	if runtime.GOOS == "windows" {
		return JobExecutorTypeThread
	}
	return JobExecutorTypeProcess
}

var newLocalJobExecutor = func(id string, entrypoint func() error) workeripc.JobExecutor {
	return workeripc.NewThreadJobExecutor(id, entrypoint)
}

type localJobPool interface {
	Start(ctx context.Context) error
	LaunchRunningJob(ctx context.Context, info workeripc.RunningJobInfo) error
	GetByJobID(jobID string) workeripc.JobExecutor
	SetTargetIdleProcesses(numIdleProcesses int)
	SetCloseTimeout(timeout time.Duration)
	Close() error
}

var newLocalProcPool = func(maxProcesses int, executorType workeripc.ExecutorType, entrypoint func() error) localJobPool {
	return workeripc.NewProcPool(maxProcesses, executorType, entrypoint)
}

var assignmentTimeout = 7500 * time.Millisecond

const workerStatusUpdateInterval = 2500 * time.Millisecond
const WorkerProtocolVersion = 1

var errWorkerWebSocketNotConnected = errors.New("worker websocket is not connected")

var defaultWorkerLoadMu sync.Mutex

var defaultWorkerLoadCalc *workerLoadCalculator

var defaultSystemCPUSampler = newSystemCPUSampler()

var defaultWorkerLoadSample = defaultSystemCPUSampler.Sample

var workerDialContext = func(ctx context.Context, dialer *websocket.Dialer, url string, headers http.Header) (*websocket.Conn, *http.Response, error) {
	return dialer.DialContext(ctx, url, headers)
}

var workerRetrySleep = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var workerListen = net.Listen
var workerPrometheusListen = net.Listen
var workerReloadIPCDial = net.Dial

type WorkerStartedHandler func()

type WorkerRegisteredInfo struct {
	WorkerID string
}

type WorkerRegisteredInfoHandler func(WorkerRegisteredInfo)

type WorkerInfo struct {
	HTTPPort    int
	CloudAgents bool
}

type WorkerOptions struct {
	SessionTransportFactory func(WorkerOptions) (SessionTransportProvider, error)
	AgentName               string
	AgentNameIsEnv          bool
	WorkerType              WorkerType
	Transport               WorkerTransport
	JobExecutorType         JobExecutorType
	MaxRetry                int
	MaxRetrySet             bool
	Version                 string
	RuntimeVersion          string
	CompatibilityProfile    string
	Compatibility           CompatibilityInfo
	Host                    string
	Port                    int
	PortSet                 bool
	WSURL                   string
	LoadFunc                func(*AgentServer) float64
	HealthCheck             func(*AgentServer) error
	SetupFunc               func(*JobProcess) error
	// WSRL is kept for backward compatibility. Prefer WSURL for new code.
	WSRL                               string
	APIKey                             string
	APISecret                          string
	WorkerToken                        string
	HTTPProxy                          string
	HTTPProxySet                       bool
	UserArguments                      any
	DevMode                            bool
	Simulation                         bool
	LogLevel                           string
	PrometheusPort                     int
	PrometheusPortSet                  bool
	PrometheusMultiprocDir             string
	LoadThreshold                      float64
	LoadThresholdSet                   bool
	JobMemoryWarnMB                    float64
	JobMemoryWarnMBSet                 bool
	JobMemoryLimitMB                   float64
	JobMemoryLimitMBSet                bool
	NumIdleProcesses                   int
	NumIdleProcessesSet                bool
	DrainTimeoutSeconds                int
	DrainTimeoutSecondsSet             bool
	SessionEndTimeoutSeconds           float64
	SessionEndTimeoutSecondsSet        bool
	ShutdownProcessTimeoutSeconds      float64
	ShutdownProcessTimeoutSecondsSet   bool
	InitializeProcessTimeoutSeconds    float64
	InitializeProcessTimeoutSecondsSet bool
	Permissions                        *WorkerPermissions
}

type AgentServer struct {
	sessionTransport    SessionTransportProvider
	sessionTransportErr error
	entrypoints         int
	tracerProvider      *sdktrace.TracerProvider
	closed              bool
	executionStarted    bool
	closeOnce           sync.Once
	closeErr            error
	Options             WorkerOptions

	entrypointFnc func(*JobContext) error
	requestFnc    func(*JobRequest) error
	sessionEndFnc func(*JobContext) error

	activeJobs             map[string]*JobContext
	finishingJobs          map[string]*JobContext
	pendingAccepts         map[string]JobAcceptArguments
	pendingTimers          map[string]*time.Timer
	dispatchTimelines      map[string]jobDispatchTimeline
	reservedSlots          int
	draining               bool
	running                bool
	mu                     sync.Mutex
	conn                   *websocket.Conn
	httpServer             *http.Server
	httpPort               int
	prometheusServer       *telemetry.HttpServer
	workerMessageSink      func(*WorkerMessage) error
	workerID               string
	connectionFailed       bool
	startedHandlers        []WorkerStartedHandler
	registeredInfoHandlers []WorkerRegisteredInfoHandler
	registeredHandlers     []WorkerRegisteredHandler

	consoleSession any // Store local session for CLI console
	transportRun   func(context.Context) error
}

func NewAgentServer(opts WorkerOptions) *AgentServer {
	opts = resolveWorkerOptions(opts)
	var provider SessionTransportProvider
	var providerErr error
	if opts.SessionTransportFactory != nil {
		provider, providerErr = opts.SessionTransportFactory(opts)
		if provider == nil && providerErr == nil {
			providerErr = fmt.Errorf("session transport factory returned nil provider")
		}
	}
	return &AgentServer{
		sessionTransport: provider, sessionTransportErr: providerErr,
		Options:        opts,
		activeJobs:     make(map[string]*JobContext),
		finishingJobs:  make(map[string]*JobContext),
		pendingAccepts: make(map[string]JobAcceptArguments),
		pendingTimers:  make(map[string]*time.Timer),
		workerID:       "unregistered",
	}
}

func (s *AgentServer) OnWorkerStarted(handler WorkerStartedHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.startedHandlers = append(s.startedHandlers, handler)
}

func (s *AgentServer) OnWorkerRegistered(handler WorkerRegisteredHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.registeredHandlers = append(s.registeredHandlers, handler)
}

func (s *AgentServer) OnWorkerRegisteredInfo(handler WorkerRegisteredInfoHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.registeredInfoHandlers = append(s.registeredInfoHandlers, handler)
}

func (s *AgentServer) SetTransportRunFunc(fn func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transportRun = fn
}

func (s *AgentServer) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workerID
}

func (s *AgentServer) Registered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil && s.workerID != "" && s.workerID != "unregistered"
}

func (s *AgentServer) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running && s.conn != nil && s.workerID != "" && s.workerID != "unregistered" &&
		!s.draining && !s.connectionFailed
}

func (s *AgentServer) WorkerInfo() WorkerInfo {
	s.mu.Lock()
	httpPort := s.httpPort
	s.mu.Unlock()

	return WorkerInfo{
		HTTPPort:    httpPort,
		CloudAgents: s.Options.WorkerToken != "",
	}
}

func (s *AgentServer) setConnectionFailed(failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connectionFailed = failed
}

func (s *AgentServer) hasConnectionFailed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connectionFailed
}

func (s *AgentServer) ActiveJobs() []*JobContext {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := make([]*JobContext, 0, len(s.activeJobs)+len(s.finishingJobs))
	for _, jobCtx := range s.activeJobs {
		jobs = append(jobs, jobCtx)
	}
	for _, jobCtx := range s.finishingJobs {
		jobs = append(jobs, jobCtx)
	}
	return jobs
}

func (s *AgentServer) ActiveRunningJobs() []workeripc.RunningJobInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := make([]workeripc.RunningJobInfo, 0, len(s.activeJobs))
	for _, jobCtx := range s.activeJobs {
		info := runningJobInfoFromContext(jobCtx)
		if info.WorkerID == "" {
			info.WorkerID = s.workerID
		}
		jobs = append(jobs, info)
	}
	return jobs
}

func runningJobInfoFromContext(jobCtx *JobContext) workeripc.RunningJobInfo {
	jobCtx.traceMu.Lock()
	timeline := jobCtx.dispatchTimeline
	jobCtx.traceMu.Unlock()
	return livekitRunningJobInfoToIPC(livekitServerRunningJobInfoSnapshot(RunningJobInfoOptions{
		ReceivedAt: dispatchTimestamp(timeline.ReceivedAt),
		AcceptedAt: dispatchTimestamp(timeline.AcceptedAt),
		AssignedAt: dispatchTimestamp(timeline.AssignedAt),
		LaunchedAt: dispatchTimestamp(timeline.LaunchedAt),

		AcceptArguments: JobAcceptArguments{
			Name:       jobCtx.AcceptArguments.Name,
			Identity:   jobCtx.AcceptArguments.Identity,
			Metadata:   jobCtx.AcceptArguments.Metadata,
			Attributes: jobCtx.AcceptArguments.Attributes,
		},
		Job:      jobCtx.Job,
		URL:      jobCtx.url,
		Token:    jobCtx.token,
		WorkerID: jobCtx.WorkerID(),
		FakeJob:  jobCtx.fakeJob,
	}))
}

func jobLogValues(jobCtx *JobContext, values ...any) []any {
	if jobCtx == nil {
		if current, ok := GetCurrentJobContext(); ok {
			jobCtx = current
		} else {
			return values
		}
	}
	fields := jobCtx.LogContextFields()
	logValues := make([]any, 0, len(values)+len(fields)*2)
	logValues = append(logValues, values...)
	for key, value := range fields {
		if key == "" || value == nil {
			continue
		}
		logValues = append(logValues, key, value)
	}
	return logValues
}

func (s *AgentServer) ReloadRunningJobs(ctx context.Context, jobs []workeripc.RunningJobInfo, now time.Time) error {
	livekitJobs, err := livekitRunningJobInfosFromIPC(jobs)
	if err != nil {
		return err
	}
	refreshed, err := livekitRefreshServerRunningJobsForReload(livekitJobs, s.Options.APISecret, now)
	if err != nil {
		return err
	}

	for _, info := range refreshed {
		if info.Job == nil {
			continue
		}

		reloadedJob := livekitServerReloadedJobContextValues(ReloadedJobContextValueOptions{
			Info:            info,
			OverrideURL:     s.Options.WSRL,
			DefaultWorkerID: s.workerID,
		})
		jobCtx := NewJobContext(reloadedJob.Job, reloadedJob.URL, s.Options.APIKey, s.Options.APISecret)
		jobCtx.shutdownTimeout = time.Duration(s.Options.ShutdownProcessTimeoutSeconds * float64(time.Second))
		jobCtx.process = s.newJobProcess()
		if reloadedJob.EnableRecording {
			jobCtx.InitRecording(livekitServerRecordingOptions())
		}
		jobCtx.token = reloadedJob.Token
		jobCtx.workerID = reloadedJob.WorkerID
		jobCtx.AcceptArguments = reloadedJob.AcceptArguments
		jobCtx.fakeJob = reloadedJob.FakeJob
		jobCtx.dispatchTimeline = timelineFromSeconds(info.ReceivedAt, info.AcceptedAt, info.AssignedAt, info.LaunchedAt)

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return fmt.Errorf("worker is closed")
		}
		s.activeJobs[reloadedJob.JobID] = jobCtx
		s.mu.Unlock()

		s.launchReloadedJob(ctx, jobCtx)
	}

	return nil
}

func (s *AgentServer) ExecuteRunningJob(ctx context.Context, info workeripc.RunningJobInfo) error {
	if info.Job == nil {
		return fmt.Errorf("running job info must include a job")
	}
	if s.entrypointFnc == nil {
		return workerReferenceError(rtcSessionRequiredMessage)
	}

	livekitInfo, err := livekitRunningJobInfoFromIPC(info)
	if err != nil {
		return err
	}
	runningJob := livekitServerRunningJobContextValues(RunningJobContextValueOptions{
		Info:            livekitInfo,
		OverrideURL:     s.Options.WSRL,
		DefaultWorkerID: s.workerID,
	})
	jobCtx := NewJobContext(runningJob.Job, runningJob.URL, s.Options.APIKey, s.Options.APISecret)
	jobCtx.shutdownTimeout = time.Duration(s.Options.ShutdownProcessTimeoutSeconds * float64(time.Second))
	jobCtx.process = s.newJobProcess()
	if runningJob.EnableRecording {
		jobCtx.InitRecording(livekitServerRecordingOptions())
	}
	jobCtx.token = runningJob.Token
	jobCtx.workerID = runningJob.WorkerID
	jobCtx.AcceptArguments = runningJob.AcceptArguments
	jobCtx.fakeJob = runningJob.FakeJob
	jobCtx.dispatchTimeline = timelineFromSeconds(info.ReceivedAt, info.AcceptedAt, info.AssignedAt, info.LaunchedAt)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("worker is closed")
	}
	s.activeJobs[runningJob.JobID] = jobCtx
	s.mu.Unlock()

	return livekitRunServerRunningJobEntrypointLifecycle(RunningJobEntrypointLifecycleOptions{
		Context:     ctx,
		MarkStarted: jobCtx.markEntrypointStarted,
		Entrypoint: func() error {
			return s.runJobEntrypoint(jobCtx)
		},
		MarkDone:     jobCtx.markEntrypointDone,
		ShutdownDone: jobCtx.ShutdownDone(),
		Shutdown: func(reason string) {
			jobCtx.Shutdown(reason)
		},
		WaitEntrypointDone: jobCtx.waitForEntrypointDone,
		CloseWait:          localEntrypointCloseWait,
		Finish: func() bool {
			return s.finishJob(jobCtx)
		},
		OnPanic: func(recovered any) {
			logger.Logger.Errorw("Running job entrypoint panicked", fmt.Errorf("%v", recovered), "jobId", runningJob.JobID)
		},
		OnError: func(err error) {
			logger.Logger.Errorw("Running job entrypoint failed", err, "jobId", runningJob.JobID)
		},
		OnCancelTimeout: func() {
			logger.Logger.Warnw("running job entrypoint did not exit before context cancellation finalized", nil, "jobId", runningJob.JobID)
		},
	})
}

func (s *AgentServer) launchReloadedJob(ctx context.Context, jobCtx *JobContext) {
	if s.entrypointFnc == nil {
		return
	}
	jobCtx.traceMu.Lock()
	if jobCtx.dispatchTimeline.LaunchedAt.IsZero() {
		jobCtx.dispatchTimeline.LaunchedAt = time.Now()
	}
	jobCtx.traceMu.Unlock()
	if jobCtx.process == nil {
		jobCtx.process = s.newJobProcess()
	}

	jobCtx.markEntrypointStarted()
	go func() {
		livekitRunServerReloadedJobEntrypointLifecycle(ReloadedJobEntrypointLifecycleOptions{
			Context: ctx,
			Entrypoint: func() error {
				return s.runJobEntrypoint(jobCtx)
			},
			MarkDone: jobCtx.markEntrypointDone,
			OnResult: func(result EntrypointResult) {
				if result.Recovered != nil {
					logger.Logger.Errorw("Reloaded job entrypoint panicked", fmt.Errorf("%v", result.Recovered), "jobId", jobCtx.JobID())
				}
				if result.Err != nil {
					logger.Logger.Errorw("Reloaded job entrypoint failed", result.Err, "jobId", jobCtx.JobID())
				}
			},
			ShutdownDone: jobCtx.ShutdownDone(),
			Shutdown: func(reason string) {
				jobCtx.Shutdown(reason)
			},
			Finish: func() bool {
				return s.finishJob(jobCtx)
			},
			SendStatus: func(status JobStatus) error {
				if err := s.sendWorkerMessage(livekitServerJobStatusMessage(jobCtx.JobID(), status)); err != nil {
					if isWorkerWebSocketDisconnected(err) {
						logger.Logger.Debugw("skipping reloaded job status after worker websocket disconnect", "jobId", jobCtx.JobID())
						return nil
					}
					logger.Logger.Errorw("failed to update reloaded job status", err, "jobId", jobCtx.JobID())
					return err
				}
				return nil
			},
			OnStatusSkipped: func() {
				logger.Logger.Debugw("reload job status skipped after context cancellation", "jobId", jobCtx.JobID())
			},
		})
	}()
}

func (s *AgentServer) handleReloadMessage(ctx context.Context, payload any, reloadCount int, now time.Time) (any, bool, error) {
	switch msg := payload.(type) {
	case *workeripc.ActiveJobsRequest, workeripc.ActiveJobsRequest:
		return &workeripc.ActiveJobsResponse{
			Jobs:        s.ActiveRunningJobs(),
			ReloadCount: reloadCount,
		}, true, nil
	case *workeripc.ReloadJobsResponse:
		if err := s.ReloadRunningJobs(ctx, msg.Jobs, now); err != nil {
			return nil, true, err
		}
		return &workeripc.Reloaded{}, true, nil
	case workeripc.ReloadJobsResponse:
		if err := s.ReloadRunningJobs(ctx, msg.Jobs, now); err != nil {
			return nil, true, err
		}
		return &workeripc.Reloaded{}, true, nil
	default:
		return nil, false, nil
	}
}

func (s *AgentServer) handleReloadIPCMessage(ctx context.Context, r io.Reader, out io.Writer, reloadCount int, now time.Time) (bool, error) {
	msg, err := workeripc.ReadMessage(r)
	if err != nil {
		return false, err
	}
	payload, err := workeripc.DecodePayload(msg)
	if err != nil {
		return false, err
	}

	resp, handled, err := s.handleReloadMessage(ctx, payload, reloadCount, now)
	if err != nil {
		return handled, err
	}
	if !handled || resp == nil {
		return handled, nil
	}

	responseMsg, err := workeripc.NewMessage(resp)
	if err != nil {
		return true, err
	}
	if err := workeripc.WriteMessage(out, responseMsg); err != nil {
		return true, err
	}
	return true, nil
}

func (s *AgentServer) processReloadIPCMessages(ctx context.Context, r io.Reader, out io.Writer, reloadCount int, now time.Time) error {
	for {
		_, err := s.handleReloadIPCMessage(ctx, r, out, reloadCount, now)
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
}

func (s *AgentServer) runReloadIPCSession(ctx context.Context, rw io.ReadWriter, reloadCount int, now time.Time) error {
	msg, err := workeripc.NewMessage(&workeripc.ReloadJobsRequest{})
	if err != nil {
		return err
	}
	if err := workeripc.WriteMessage(rw, msg); err != nil {
		return err
	}
	return s.processReloadIPCMessages(ctx, rw, rw, reloadCount, now)
}

func (s *AgentServer) startReloadIPCSessionFromEnv(ctx context.Context) {
	path := os.Getenv("RTP_AGENT_RELOAD_IPC")
	if path == "" {
		return
	}
	go func() {
		conn, err := workerReloadIPCDial("unix", path)
		if err != nil {
			logger.Logger.Errorw("failed to connect reload IPC", err, "path", path)
			return
		}
		defer conn.Close()
		if err := s.runReloadIPCSession(ctx, conn, 0, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
			logger.Logger.Errorw("reload IPC session failed", err, "path", path)
		}
	}()
}

func (s *AgentServer) UpdateOptions(opts WorkerOptions) error {
	s.mu.Lock()
	if s.started() {
		s.mu.Unlock()
		return fmt.Errorf("cannot update options after starting the server")
	}
	current := s.Options
	s.mu.Unlock()

	updated := mergeWorkerOptions(current, opts)
	if _, err := ResolveCompatibility(CompatibilityResolveOptions{
		Transport:                 updated.Transport,
		RuntimeVersion:            updated.RuntimeVersion,
		Profile:                   updated.CompatibilityProfile,
		AdvertisedVersionOverride: updated.Version,
	}); err != nil {
		return err
	}
	updated = resolveWorkerOptions(updated)
	if !validWorkerLogLevel(updated.LogLevel) {
		return invalidWorkerLogLevelError(updated.LogLevel)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started() {
		return fmt.Errorf("cannot update options after starting the server")
	}
	s.Options = updated
	return nil
}

func (s *AgentServer) started() bool {
	return s.running || s.conn != nil || s.httpServer != nil
}

func (s *AgentServer) beginRun() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("worker is closed")
	}
	if s.started() {
		return fmt.Errorf("worker is already running")
	}
	s.running = true
	s.executionStarted = true
	return nil
}

func (s *AgentServer) finishRun() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
}

func mergeWorkerOptions(current WorkerOptions, next WorkerOptions) WorkerOptions {
	if next.AgentName != "" {
		current.AgentName = next.AgentName
		current.AgentNameIsEnv = false
	}
	if next.WorkerType != "" {
		current.WorkerType = next.WorkerType
	}
	if next.JobExecutorType != "" {
		current.JobExecutorType = next.JobExecutorType
	}
	if next.MaxRetrySet || next.MaxRetry != 0 {
		current.MaxRetry = next.MaxRetry
		current.MaxRetrySet = true
	}
	if next.Version != "" {
		current.Version = next.Version
	}
	if next.RuntimeVersion != "" {
		current.RuntimeVersion = next.RuntimeVersion
	}
	if next.CompatibilityProfile != "" {
		current.CompatibilityProfile = next.CompatibilityProfile
	}
	if next.Host != "" {
		current.Host = next.Host
	}
	if next.PortSet || next.Port != 0 {
		current.Port = next.Port
		current.PortSet = true
	}
	if next.WSURL != "" {
		current.WSURL = next.WSURL
		current.WSRL = next.WSURL
	} else if next.WSRL != "" {
		current.WSURL = next.WSRL
		current.WSRL = next.WSRL
	}
	if next.LoadFunc != nil {
		current.LoadFunc = next.LoadFunc
	}
	if next.HealthCheck != nil {
		current.HealthCheck = next.HealthCheck
	}
	if next.SetupFunc != nil {
		current.SetupFunc = next.SetupFunc
	}
	if next.APIKey != "" {
		current.APIKey = next.APIKey
	}
	if next.APISecret != "" {
		current.APISecret = next.APISecret
	}
	if next.WorkerToken != "" {
		current.WorkerToken = next.WorkerToken
	}
	if next.HTTPProxySet || next.HTTPProxy != "" {
		current.HTTPProxy = next.HTTPProxy
		current.HTTPProxySet = true
	}
	if next.UserArguments != nil {
		current.UserArguments = next.UserArguments
	}
	if next.PrometheusPortSet || next.PrometheusPort != 0 {
		current.PrometheusPort = next.PrometheusPort
		current.PrometheusPortSet = true
	}
	if next.PrometheusMultiprocDir != "" {
		current.PrometheusMultiprocDir = next.PrometheusMultiprocDir
	}
	if next.DevMode {
		current.DevMode = true
	}
	if next.Simulation {
		current.Simulation = true
	}
	if next.LogLevel != "" {
		current.LogLevel = next.LogLevel
	}
	if next.LoadThresholdSet || next.LoadThreshold != 0 {
		current.LoadThreshold = next.LoadThreshold
		current.LoadThresholdSet = true
	}
	if next.JobMemoryWarnMBSet || next.JobMemoryWarnMB != 0 {
		current.JobMemoryWarnMB = next.JobMemoryWarnMB
		current.JobMemoryWarnMBSet = true
	}
	if next.JobMemoryLimitMBSet || next.JobMemoryLimitMB != 0 {
		current.JobMemoryLimitMB = next.JobMemoryLimitMB
		current.JobMemoryLimitMBSet = true
	}
	if next.NumIdleProcessesSet || next.NumIdleProcesses != 0 {
		current.NumIdleProcesses = next.NumIdleProcesses
		current.NumIdleProcessesSet = true
	}
	if next.DrainTimeoutSecondsSet || next.DrainTimeoutSeconds != 0 {
		current.DrainTimeoutSeconds = next.DrainTimeoutSeconds
		current.DrainTimeoutSecondsSet = true
	}
	if next.SessionEndTimeoutSecondsSet || next.SessionEndTimeoutSeconds != 0 {
		current.SessionEndTimeoutSeconds = next.SessionEndTimeoutSeconds
		current.SessionEndTimeoutSecondsSet = true
	} else {
		current.SessionEndTimeoutSeconds = defaultSessionEnd
		current.SessionEndTimeoutSecondsSet = true
	}
	if next.ShutdownProcessTimeoutSecondsSet || next.ShutdownProcessTimeoutSeconds != 0 {
		current.ShutdownProcessTimeoutSeconds = next.ShutdownProcessTimeoutSeconds
		current.ShutdownProcessTimeoutSecondsSet = true
	} else {
		current.ShutdownProcessTimeoutSeconds = defaultProcessTimeout
		current.ShutdownProcessTimeoutSecondsSet = true
	}
	if next.Permissions != nil {
		current.Permissions = next.Permissions
	}
	return current
}

func resolveWorkerOptions(opts WorkerOptions) WorkerOptions {
	opts.Transport = NormalizeWorkerTransport(string(opts.Transport))
	if !opts.DevMode && opts.Transport == WorkerTransportLiveKit {
		opts.DevMode = utils.IsDevMode()
	}
	if opts.RuntimeVersion == "" {
		opts.RuntimeVersion = strings.TrimSpace(os.Getenv("RTP_AGENT_VERSION"))
	}
	if opts.CompatibilityProfile == "" {
		opts.CompatibilityProfile = strings.TrimSpace(os.Getenv("RTP_AGENT_COMPATIBILITY_PROFILE"))
	}
	if opts.Version == "" && opts.Transport == WorkerTransportLiveKit {
		opts.Version = strings.TrimSpace(os.Getenv("RTP_AGENT_LIVEKIT_COMPAT_VERSION"))
	}
	if compatibility, err := ResolveCompatibility(CompatibilityResolveOptions{
		Transport:                 opts.Transport,
		RuntimeVersion:            opts.RuntimeVersion,
		Profile:                   opts.CompatibilityProfile,
		AdvertisedVersionOverride: opts.Version,
	}); err == nil {
		opts.Compatibility = compatibility
		opts.RuntimeVersion = compatibility.RuntimeVersion
		if opts.Version == "" {
			opts.Version = compatibility.AdvertisedVersion
		} else {
			opts.Compatibility.AdvertisedVersion = opts.Version
		}
	}
	if opts.Version == "" {
		opts.Version = defaultWorkerVersion
	}
	if opts.MaxRetry == 0 && !opts.MaxRetrySet {
		opts.MaxRetry = defaultMaxRetry
	}
	if opts.JobExecutorType == "" {
		opts.JobExecutorType = defaultJobExecutorType()
	}
	if opts.JobMemoryWarnMB == 0 && !opts.JobMemoryWarnMBSet {
		opts.JobMemoryWarnMB = defaultJobMemoryWarn
	}
	if opts.DrainTimeoutSeconds == 0 && !opts.DrainTimeoutSecondsSet {
		opts.DrainTimeoutSeconds = defaultDrainTimeout
	}
	if opts.SessionEndTimeoutSeconds == 0 && !opts.SessionEndTimeoutSecondsSet {
		opts.SessionEndTimeoutSeconds = defaultSessionEnd
	}
	if opts.ShutdownProcessTimeoutSeconds == 0 && !opts.ShutdownProcessTimeoutSecondsSet {
		opts.ShutdownProcessTimeoutSeconds = defaultProcessTimeout
	}
	if opts.InitializeProcessTimeoutSeconds == 0 && !opts.InitializeProcessTimeoutSecondsSet {
		opts.InitializeProcessTimeoutSeconds = defaultProcessTimeout
	}
	if opts.LogLevel == "" && opts.Transport == WorkerTransportLiveKit {
		opts.LogLevel = livekitServerLogLevelFromEnv(nil)
	}
	if opts.LogLevel == "" {
		if opts.DevMode {
			opts.LogLevel = defaultDevLogLevel
		} else {
			opts.LogLevel = defaultProdLogLevel
		}
	}
	if validWorkerLogLevel(opts.LogLevel) {
		opts.LogLevel = strings.ToUpper(opts.LogLevel)
	}
	if opts.Port == 0 && !opts.DevMode && !opts.PortSet {
		opts.Port = defaultProdHTTPPort
	}
	if opts.LoadThreshold == 0 && !opts.LoadThresholdSet {
		if opts.DevMode {
			opts.LoadThreshold = math.Inf(1)
		} else {
			opts.LoadThreshold = defaultLoadThreshold
		}
	}
	if opts.NumIdleProcesses == 0 && !opts.DevMode && !opts.NumIdleProcessesSet {
		opts.NumIdleProcesses = defaultNumIdleProcesses()
	}
	if opts.LoadFunc == nil && !opts.DevMode {
		opts.LoadFunc = defaultWorkerLoadFunc
	}
	if opts.Transport == WorkerTransportLiveKit {
		if opts.WorkerType == "" {
			opts.WorkerType = WorkerTypeRoom
		}
		if opts.Permissions == nil {
			opts.Permissions = livekitDefaultServerWorkerPermissions()
		}
		livekitOptions := livekitResolveServerConnectionOptions(ServerConnectionResolveOptions{
			WSURL:          opts.WSURL,
			LegacyWSURL:    opts.WSRL,
			APIKey:         opts.APIKey,
			APISecret:      opts.APISecret,
			WorkerToken:    opts.WorkerToken,
			AgentName:      opts.AgentName,
			AgentNameIsEnv: opts.AgentNameIsEnv,
		})
		opts.WSURL = livekitOptions.WSURL
		opts.WSRL = livekitOptions.WSURL
		opts.APIKey = livekitOptions.APIKey
		opts.APISecret = livekitOptions.APISecret
		opts.WorkerToken = livekitOptions.WorkerToken
		opts.AgentName = livekitOptions.AgentName
		opts.AgentNameIsEnv = livekitOptions.AgentNameIsEnv
	}
	if opts.HTTPProxy == "" && !opts.HTTPProxySet {
		opts.HTTPProxy = os.Getenv("HTTPS_PROXY")
		if opts.HTTPProxy == "" {
			opts.HTTPProxy = os.Getenv("HTTP_PROXY")
		}
	}

	return opts
}

func (s *AgentServer) workerHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if s.hasConnectionFailed() {
			http.Error(w, "failed to connect to worker transport", http.StatusServiceUnavailable)
			return
		}
		if s.Options.HealthCheck != nil {
			if err := s.Options.HealthCheck(s); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("/worker", func(w http.ResponseWriter, r *http.Request) {
		if NormalizeWorkerTransport(string(s.Options.Transport)) != WorkerTransportLiveKit {
			http.NotFound(w, r)
			return
		}
		if err := livekitWriteWorkerRuntimeMetadataHTTPResponse(w, WorkerRuntimeMetadataOptions{
			AgentName:                 s.Options.AgentName,
			AgentNameIsEnv:            s.Options.AgentNameIsEnv,
			WorkerType:                string(s.Options.WorkerType),
			WorkerLoad:                s.currentLoad(),
			ActiveJobs:                s.activeJobCount(),
			SDKVersion:                s.Options.Version,
			ProtocolVersion:           WorkerProtocolVersion,
			RuntimeName:               s.Options.Compatibility.RuntimeName,
			RuntimeVersion:            s.Options.Compatibility.RuntimeVersion,
			CompatibilityProfile:      s.Options.Compatibility.Profile,
			CompatibilityFamily:       s.Options.Compatibility.AdvertisedFamily,
			CompatibilityCapabilities: s.Options.Compatibility.Capabilities,
		}); err != nil {
			logger.Logger.Errorw("failed to encode worker metadata", err)
		}
	})
	return mux
}

func (s *AgentServer) startWorkerHTTPServer() (*http.Server, error) {
	host := s.Options.Host
	addr := fmt.Sprintf("%s:%d", host, s.Options.Port)
	ln, err := workerListen("tcp", addr)
	if err != nil {
		return nil, err
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("unexpected HTTP listener address %T", ln.Addr())
	}

	srv := &http.Server{Handler: s.workerHTTPHandler()}
	s.mu.Lock()
	s.httpServer = srv
	s.httpPort = tcpAddr.Port
	s.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Logger.Errorw("worker HTTP server error", err)
		}
	}()

	return srv, nil
}

func (s *AgentServer) startPrometheusServer() (*telemetry.HttpServer, error) {
	if s.Options.PrometheusPort == 0 && !s.Options.PrometheusPortSet {
		return nil, nil
	}
	server := telemetry.NewHttpServerWithListen(s.Options.Host, s.Options.PrometheusPort, workerPrometheusListen)
	if err := server.Start(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.prometheusServer = server
	s.mu.Unlock()
	return server, nil
}

func (s *AgentServer) configurePrometheusMultiprocDir() error {
	if s.Options.PrometheusMultiprocDir == "" {
		if dir := os.Getenv("PROMETHEUS_MULTIPROC_DIR"); dir != "" {
			s.Options.PrometheusMultiprocDir = dir
		}
	}
	if s.Options.PrometheusMultiprocDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.Options.PrometheusMultiprocDir, 0o755); err != nil {
		return err
	}
	if err := os.Setenv("PROMETHEUS_MULTIPROC_DIR", s.Options.PrometheusMultiprocDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.Options.PrometheusMultiprocDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(s.Options.PrometheusMultiprocDir, entry.Name())
		if err := os.Remove(path); err != nil {
			logger.Logger.Warnw("failed to remove Prometheus multiprocess file", err, "path", path)
		}
	}
	return nil
}

func validWorkerLogLevel(logLevel string) bool {
	switch strings.ToUpper(strings.TrimSpace(logLevel)) {
	case "TRACE", "DEBUG", "INFO", "WARN", "ERROR", "CRITICAL":
		return true
	default:
		return false
	}
}

func invalidWorkerLogLevelError(logLevel string) error {
	return fmt.Errorf("%s '%s'. Valid levels: CRITICAL, DEBUG, ERROR, INFO, TRACE, WARN", "Invalid log level", logLevel)
}

func defaultNumIdleProcesses() int {
	cpus := runtime.NumCPU()
	if cpus > 4 {
		return 4
	}
	return cpus
}

type workerLoadCalculator struct {
	mu      sync.Mutex
	average *mathutil.MovingAverage
	sample  func() float64
}

func newWorkerLoadCalculator(sample func() float64) *workerLoadCalculator {
	if sample == nil {
		sample = func() float64 { return 0 }
	}
	return &workerLoadCalculator{
		average: mathutil.NewMovingAverage(5),
		sample:  sample,
	}
}

func (c *workerLoadCalculator) Load() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	sample := c.sample()
	if sample < 0 || math.IsNaN(sample) || math.IsInf(sample, 0) {
		c.average.Reset()
		return 0
	}
	c.average.AddSample(sample)
	return c.average.GetAvg()
}

func defaultWorkerLoadFunc(*AgentServer) float64 {
	defaultWorkerLoadMu.Lock()
	if defaultWorkerLoadCalc == nil {
		defaultWorkerLoadCalc = newWorkerLoadCalculator(defaultWorkerLoadSample)
	}
	calc := defaultWorkerLoadCalc
	defaultWorkerLoadMu.Unlock()
	return calc.Load()
}

type systemCPUSampler struct {
	mu    sync.Mutex
	total uint64
	idle  uint64
}

func newSystemCPUSampler() *systemCPUSampler {
	return &systemCPUSampler{}
}

func (s *systemCPUSampler) Sample() float64 {
	idle, total, err := readSystemCPUTimes()
	if err != nil {
		return 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prevIdle, prevTotal := s.idle, s.total
	s.idle, s.total = idle, total
	if prevTotal == 0 || total <= prevTotal {
		return 0
	}
	totalDelta := total - prevTotal
	idleDelta := uint64(0)
	if idle > prevIdle {
		idleDelta = idle - prevIdle
	}
	if idleDelta >= totalDelta {
		return 0
	}
	return float64(totalDelta-idleDelta) / float64(totalDelta)
}

func readSystemCPUTimes() (idle uint64, total uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, fmt.Errorf("unexpected /proc/stat cpu line")
	}
	for i, field := range fields[1:] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		total += value
		if i == 3 || i == 4 {
			idle += value
		}
	}
	return idle, total, nil
}

func (s *AgentServer) registerWorkerRequest() *WorkerMessage {
	return livekitServerRegisterWorkerMessage(ServerRegisterWorkerMessageOptions{
		WorkerType:  s.Options.WorkerType,
		AgentName:   s.Options.AgentName,
		Version:     s.Options.Version,
		Permissions: s.Options.Permissions,
	})
}

func (s *AgentServer) availableWorkerStatusMessage() *WorkerMessage {
	jobCount := uint32(s.activeJobCount())
	load := s.currentLoad()
	return livekitServerAvailableWorkerStatusMessage(ServerAvailableWorkerStatusMessageOptions{
		Load:         load,
		JobCount:     jobCount,
		CanAcceptJob: s.availableForJobWithLoad(load),
	})
}

func (s *AgentServer) drainingWorkerStatusMessage() *WorkerMessage {
	return livekitServerDrainingWorkerStatusMessage(uint32(s.activeJobCount()))
}

func (s *AgentServer) RTCSession(
	entrypoint func(*JobContext) error,
	request func(*JobRequest) error,
	sessionEnd func(*JobContext) error,
) error {
	if s.sessionTransportErr != nil {
		return s.sessionTransportErr
	}
	if s.entrypointFnc != nil {
		return workerReferenceError(duplicateRTCSessionMessage)
	}
	s.entrypointFnc = entrypoint
	s.requestFnc = request
	s.sessionEndFnc = sessionEnd
	if NormalizeWorkerTransport(string(s.Options.Transport)) == WorkerTransportLiveKit {
		agentName := livekitResolveServerAgentNameFromEnv(AgentNameEnvOptions{
			AgentName:      s.Options.AgentName,
			AgentNameIsEnv: s.Options.AgentNameIsEnv,
		})
		s.Options.AgentName = agentName.AgentName
		s.Options.AgentNameIsEnv = agentName.AgentNameIsEnv
	}
	return nil
}

// SetConsoleSession allows entrypoints to register their session for console interaction
func (s *AgentServer) SetConsoleSession(session any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consoleSession = session
}

// GetConsoleSession retrieves the active local console session
func (s *AgentServer) GetConsoleSession() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.consoleSession
}

func (s *AgentServer) Draining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

func (s *AgentServer) Drain(ctx context.Context) error {
	if s.Options.DrainTimeoutSeconds > 0 {
		return s.DrainWithTimeout(ctx, time.Duration(s.Options.DrainTimeoutSeconds)*time.Second)
	}
	return s.drain(ctx)
}

func (s *AgentServer) DrainWithTimeout(ctx context.Context, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return s.drain(ctx)
}

func (s *AgentServer) drain(ctx context.Context) error {
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return nil
	}
	s.draining = true
	connected := s.conn != nil
	s.mu.Unlock()

	if connected {
		if err := s.sendWorkerMessage(s.drainingWorkerStatusMessage()); err != nil {
			return err
		}
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.inflightJobCount() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *AgentServer) inflightJobCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.activeJobs) + len(s.finishingJobs) + len(s.pendingAccepts) + s.reservedSlots
}

func (s *AgentServer) activeJobCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, jobCtx := range s.activeJobs {
		if jobCtx == nil || jobCtx.IsFakeJob() {
			continue
		}
		count++
	}
	return count
}

func (s *AgentServer) currentLoad() float64 {
	if s.Options.LoadFunc == nil {
		return 0
	}
	return s.Options.LoadFunc(s)
}

func (s *AgentServer) effectiveLoadWithLoad(load float64) float64 {
	threshold := s.Options.LoadThreshold
	if threshold <= 0 {
		return load
	}

	s.mu.Lock()
	activeCount := len(s.activeJobs)
	pendingCount := len(s.pendingAccepts)
	reservedSlots := s.reservedSlots
	s.mu.Unlock()

	var jobLoad float64
	if activeCount > 0 {
		jobLoad = load / float64(activeCount)
	} else {
		idleProcesses := s.Options.NumIdleProcesses
		if idleProcesses <= 0 {
			idleProcesses = 1
		}
		jobLoad = threshold / float64(idleProcesses)
	}

	return load + float64(pendingCount+reservedSlots)*jobLoad
}

func (s *AgentServer) availableForJob() bool {
	if s.Draining() {
		return false
	}
	if s.Options.Simulation {
		return true
	}
	threshold := s.Options.LoadThreshold
	if threshold <= 0 {
		return true
	}
	if math.IsInf(threshold, 1) {
		return true
	}
	return s.effectiveLoadWithLoad(s.currentLoad()) < threshold
}

func (s *AgentServer) availableForJobWithLoad(load float64) bool {
	if s.Draining() {
		return false
	}
	if s.Options.Simulation {
		return true
	}
	threshold := s.Options.LoadThreshold
	if threshold <= 0 {
		return true
	}
	if math.IsInf(threshold, 1) {
		return true
	}
	return s.effectiveLoadWithLoad(load) < threshold
}

func (s *AgentServer) validateRunPreconditions() error {
	if s.sessionTransportErr != nil {
		return s.sessionTransportErr
	}
	s.Options = resolveWorkerOptions(s.Options)
	transport := NormalizeWorkerTransport(string(s.Options.Transport))
	if err := ValidateWorkerTransport(transport); err != nil {
		return err
	}
	if _, err := ResolveCompatibility(CompatibilityResolveOptions{
		Transport:                 s.Options.Transport,
		RuntimeVersion:            s.Options.RuntimeVersion,
		Profile:                   s.Options.CompatibilityProfile,
		AdvertisedVersionOverride: s.Options.Version,
	}); err != nil {
		return err
	}
	if s.Options.WorkerToken != "" {
		s.Options.LoadFunc = defaultWorkerLoadFunc
		s.Options.LoadThreshold = defaultLoadThreshold
	}
	if s.Options.LoadThreshold > 1 && !math.IsInf(s.Options.LoadThreshold, 1) && !s.Options.DevMode {
		logger.Logger.Warnw("load_threshold in prod env should be less than 1", nil, "currentValue", s.Options.LoadThreshold)
	}
	if !validWorkerLogLevel(s.Options.LogLevel) {
		return invalidWorkerLogLevelError(s.Options.LogLevel)
	}
	if s.entrypointFnc == nil {
		return workerReferenceError(rtcSessionRequiredMessage)
	}
	if transport == WorkerTransportAgora {
		return nil
	}
	return livekitValidateServerConnectionOptions(ServerConnectionOptions{
		WSURL:     s.Options.WSRL,
		APIKey:    s.Options.APIKey,
		APISecret: s.Options.APISecret,
	})
}

func (s *AgentServer) validateUnregisteredRunPreconditions() error {
	if s.sessionTransportErr != nil {
		return s.sessionTransportErr
	}
	s.Options = resolveWorkerOptions(s.Options)
	transport := NormalizeWorkerTransport(string(s.Options.Transport))
	if err := ValidateWorkerTransport(transport); err != nil {
		return err
	}
	if _, err := ResolveCompatibility(CompatibilityResolveOptions{
		Transport:                 s.Options.Transport,
		RuntimeVersion:            s.Options.RuntimeVersion,
		Profile:                   s.Options.CompatibilityProfile,
		AdvertisedVersionOverride: s.Options.Version,
	}); err != nil {
		return err
	}
	if !validWorkerLogLevel(s.Options.LogLevel) {
		return invalidWorkerLogLevelError(s.Options.LogLevel)
	}
	if s.entrypointFnc == nil {
		return workerReferenceError(rtcSessionRequiredMessage)
	}
	return nil
}

func (s *AgentServer) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.beginRun(); err != nil {
		return err
	}
	defer s.finishRun()

	if NormalizeWorkerTransport(string(s.Options.Transport)) == WorkerTransportAgora {
		if err := s.validateRunPreconditions(); err != nil {
			return err
		}
		s.mu.Lock()
		transportRun := s.transportRun
		s.mu.Unlock()
		if transportRun != nil {
			return transportRun(ctx)
		}
		return fmt.Errorf("agora transport run function is required")
	}

	if err := s.validateRunPreconditions(); err != nil {
		return err
	}
	livekitApplyServerConnectionEnv(ServerConnectionEnvOptions{
		ServerConnectionOptions: ServerConnectionOptions{
			WSURL:     s.Options.WSRL,
			APIKey:    s.Options.APIKey,
			APISecret: s.Options.APISecret,
		},
	})

	httpServer, err := s.startWorkerHTTPServer()
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
		}
		s.mu.Lock()
		s.httpServer = nil
		s.httpPort = 0
		s.mu.Unlock()
	}()

	if err := s.configurePrometheusMultiprocDir(); err != nil {
		return err
	}
	prometheusServer, err := s.startPrometheusServer()
	if err != nil {
		return err
	}
	if prometheusServer != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := prometheusServer.Stop(shutdownCtx); err != nil {
				logger.Logger.Errorw("failed to stop Prometheus server", err)
			}
			s.mu.Lock()
			s.prometheusServer = nil
			s.mu.Unlock()
		}()
	}

	return s.runLiveKitConnectionWithRetry(ctx)
}

func (s *AgentServer) runLiveKitConnectionWithRetry(ctx context.Context) error {
	retryCount := 0
	for {
		connected, err := s.runLiveKitConnectionOnce(ctx)
		if err == nil {
			return nil
		}
		if connected {
			retryCount = 0
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if retryCount >= s.Options.MaxRetry {
			s.setConnectionFailed(true)
			return livekitConnectFailureError(s.Options.WSRL, retryCount, err)
		}
		delay := livekitRetryDelay(retryCount)
		retryCount++
		if err := workerRetrySleep(ctx, delay); err != nil {
			return err
		}
	}
}

func (s *AgentServer) runLiveKitConnectionOnce(ctx context.Context) (bool, error) {
	openResult, err := s.openWorkerWebSocket(ctx, WorkerWebSocketOpenOptions{
		WSURL:       s.Options.WSRL,
		WorkerToken: s.Options.WorkerToken,
		APIKey:      s.Options.APIKey,
		APISecret:   s.Options.APISecret,
		TTL:         time.Hour,
		HTTPProxy:   s.Options.HTTPProxy,
		MaxRetry:    s.Options.MaxRetry,
	})
	if err != nil {
		return false, err
	}
	conn := openResult.Conn
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	defer func() {
		_ = conn.Close()
		s.clearWorkerConnection(conn)
	}()

	logger.Logger.Infow("Connected to LiveKit Server", "url", s.Options.WSRL)

	msg, err := livekitExchangeInitialServerRegisterWebSocket(conn, s.registerWorkerRequest())
	if err != nil {
		return true, err
	}
	s.handleMessage(ctx, msg)

	statusCtx, stopStatusUpdates := context.WithCancel(ctx)
	defer stopStatusUpdates()
	go s.runWorkerStatusUpdates(statusCtx, workerStatusUpdateInterval)
	s.emitWorkerStarted()
	s.startReloadIPCSessionFromEnv(ctx)

	return true, s.runWorkerMessageLoop(ctx, conn.ReadMessage, conn.Close)
}

func (s *AgentServer) clearWorkerConnection(conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != conn {
		return
	}
	s.conn = nil
	s.workerID = "unregistered"
}

func (s *AgentServer) RunUnregistered(ctx context.Context) error {
	if err := s.beginRun(); err != nil {
		return err
	}
	defer s.finishRun()

	if err := s.validateUnregisteredRunPreconditions(); err != nil {
		return err
	}

	httpServer, err := s.startWorkerHTTPServer()
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
		}
		s.mu.Lock()
		s.httpServer = nil
		s.httpPort = 0
		s.mu.Unlock()
	}()

	if err := s.configurePrometheusMultiprocDir(); err != nil {
		return err
	}
	prometheusServer, err := s.startPrometheusServer()
	if err != nil {
		return err
	}
	if prometheusServer != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := prometheusServer.Stop(shutdownCtx); err != nil {
				logger.Logger.Errorw("failed to stop Prometheus server", err)
			}
			s.mu.Lock()
			s.prometheusServer = nil
			s.mu.Unlock()
		}()
	}

	s.emitWorkerStarted()
	<-ctx.Done()
	return ctx.Err()
}

func (s *AgentServer) runWorkerMessageLoop(ctx context.Context, readMessage func() (int, []byte, error), closeConn func() error) error {
	return livekitRunServerMessageLoop(ctx, ServerMessageLoopOptions{
		ReadMessage: readMessage,
		Close:       closeConn,
		Handle: func(msg *ServerMessage) {
			s.handleMessage(ctx, msg)
		},
		OnDecodeError: func(err error) {
			logger.Logger.Errorw("Failed to unmarshal server message", err)
		},
	})
}

func (s *AgentServer) emitWorkerStarted() {
	s.mu.Lock()
	handlers := append([]WorkerStartedHandler(nil), s.startedHandlers...)
	s.mu.Unlock()

	for _, handler := range handlers {
		callWorkerStartedHandler(handler)
	}
}

func callWorkerStartedHandler(handler WorkerStartedHandler) {
	defer func() {
		if r := recover(); r != nil {
			logger.Logger.Errorw("Worker started handler failed", fmt.Errorf("panic: %v", r))
		}
	}()
	handler()
}

func (s *AgentServer) runWorkerStatusUpdates(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.sendWorkerStatusUpdate(); err != nil {
				logger.Logger.Errorw("failed to update worker status", err)
				return
			}
		}
	}
}

func (s *AgentServer) sendWorkerStatusUpdate() error {
	if s.Draining() {
		return s.sendWorkerMessage(livekitServerDrainingWorkerStatusMessage(uint32(s.activeJobCount())))
	}
	jobCount := uint32(s.activeJobCount())
	load := s.currentLoad()
	return s.sendWorkerMessage(livekitServerAvailableWorkerStatusMessage(ServerAvailableWorkerStatusMessageOptions{
		Load:         load,
		JobCount:     jobCount,
		CanAcceptJob: s.availableForJobWithLoad(load),
	}))
}

func (s *AgentServer) openWorkerWebSocket(ctx context.Context, opts WorkerWebSocketOpenOptions) (WorkerWebSocketOpenResult, error) {
	opts.Dial = workerDialContext
	opts.Sleep = workerRetrySleep
	result, err := livekitOpenServerWorkerWebSocket(ctx, opts)
	if err != nil {
		if result.ConnectFailed {
			s.setConnectionFailed(true)
		}
		return result, err
	}
	s.setConnectionFailed(false)
	return result, nil
}

func (s *AgentServer) handleMessage(ctx context.Context, msg *ServerMessage) {
	livekitRouteServerWorkerMessage(ServerMessageRouteOptions{
		Message: msg,
		OnRegister: func(event WorkerRegisteredEvent) {
			logger.Logger.Infow("Worker Registered", "workerId", event.WorkerID, "serverInfo", event.ServerInfo)
			s.mu.Lock()
			s.workerID = event.WorkerID
			s.mu.Unlock()
			s.emitWorkerRegistered(event.WorkerID, event.ServerInfo)
			s.reportActiveJobs()
		},
		OnAvailability: func(req *AvailabilityRequest) {
			s.handleAvailability(ctx, req)
		},
		OnAssignment: func(req *JobAssignment) {
			s.handleAssignment(ctx, req)
		},
		OnTermination: func(req *JobTermination) {
			go s.handleTermination(req)
		},
		OnUnknown: func() {
			logger.Logger.Warnw("Unhandled message type received", nil)
		},
	})
}

func (s *AgentServer) emitWorkerRegistered(workerID string, serverInfo *ServerInfo) {
	s.mu.Lock()
	infoHandlers := append([]WorkerRegisteredInfoHandler(nil), s.registeredInfoHandlers...)
	handlers := append([]WorkerRegisteredHandler(nil), s.registeredHandlers...)
	s.mu.Unlock()

	info := WorkerRegisteredInfo{WorkerID: workerID}
	for _, handler := range infoHandlers {
		callWorkerRegisteredInfoHandler(handler, info)
	}
	for _, handler := range handlers {
		callWorkerRegisteredHandler(handler, workerID, serverInfo)
	}
}

func callWorkerRegisteredInfoHandler(handler WorkerRegisteredInfoHandler, info WorkerRegisteredInfo) {
	defer func() {
		if r := recover(); r != nil {
			logger.Logger.Errorw("Worker registered handler failed", fmt.Errorf("panic: %v", r), "workerId", info.WorkerID)
		}
	}()
	handler(info)
}

func callWorkerRegisteredHandler(handler WorkerRegisteredHandler, workerID string, serverInfo *ServerInfo) {
	defer func() {
		if r := recover(); r != nil {
			logger.Logger.Errorw("Worker registered handler failed", fmt.Errorf("panic: %v", r), "workerId", workerID)
		}
	}()
	handler(workerID, serverInfo)
}

func (s *AgentServer) reportActiveJobs() {
	runningJobs := s.ActiveRunningJobs()
	livekitJobs, err := livekitRunningJobInfosFromIPC(runningJobs)
	if err != nil {
		logger.Logger.Errorw("failed to report active jobs", err)
		return
	}
	jobIDs := livekitServerMigratableRunningJobIDs(livekitJobs)

	if len(jobIDs) == 0 {
		return
	}

	if err := s.sendWorkerMessage(livekitServerMigrateRunningJobsMessage(livekitJobs)); err != nil {
		logger.Logger.Errorw("failed to report active jobs", err, "jobIds", jobIDs)
	}
}

func (s *AgentServer) handleAvailability(ctx context.Context, req *AvailabilityRequest) {
	id := livekitAvailabilityInfo(req).JobID
	s.mu.Lock()
	if s.dispatchTimelines == nil {
		s.dispatchTimelines = make(map[string]jobDispatchTimeline)
	}
	s.dispatchTimelines[id] = jobDispatchTimeline{ReceivedAt: time.Now()}
	s.mu.Unlock()
	go s.answerAvailability(ctx, req)
}

func (s *AgentServer) answerAvailability(ctx context.Context, req *AvailabilityRequest) {
	availability := livekitAvailabilityInfo(req)
	jobID := availability.JobID
	s.mu.Lock()
	if s.dispatchTimelines == nil {
		s.dispatchTimelines = make(map[string]jobDispatchTimeline)
	}
	if _, ok := s.dispatchTimelines[jobID]; !ok {
		s.dispatchTimelines[jobID] = jobDispatchTimeline{ReceivedAt: time.Now()}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if _, pending := s.pendingAccepts[jobID]; !pending {
			delete(s.dispatchTimelines, jobID)
		}
		s.mu.Unlock()
	}()
	logger.Logger.Infow("Received availability request", "jobId", jobID)

	livekitAnswerServerAvailabilityRequest(AvailabilityAnswerOptions{
		Request:         req,
		AgentName:       s.Options.AgentName,
		AvailableForJob: s.availableForJob,
		ReserveSlot:     s.reserveAvailabilitySlot,
		ReleaseSlot:     s.releaseAvailabilitySlot,
		StoreAccept:     s.storePendingAccept,
		Send:            s.sendWorkerMessage,
		HandleRequest:   s.requestFnc,
		OnRequestError: func(err error, jobID string) {
			logger.Logger.Errorw("availability request callback failed", err, "jobId", jobID)
		},
		OnUnavailableRejectError: func(err error, jobID string) {
			logger.Logger.Errorw("failed to reject availability while unavailable", err, "jobId", jobID)
		},
	})
}

func (s *AgentServer) reserveAvailabilitySlot() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reservedSlots++
}

func (s *AgentServer) releaseAvailabilitySlot() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reservedSlots > 0 {
		s.reservedSlots--
	}
}

func (s *AgentServer) sendWorkerMessage(msg *WorkerMessage) error {
	if s.workerMessageSink != nil {
		return s.workerMessageSink(msg)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return errWorkerWebSocketNotConnected
	}
	return livekitWriteServerWorkerMessageWebSocket(s.conn, msg)
}

func isWorkerWebSocketDisconnected(err error) bool {
	return errors.Is(err, errWorkerWebSocketNotConnected)
}

func (s *AgentServer) storePendingAccept(jobID string, args JobAcceptArguments) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.dispatchTimelines == nil {
		s.dispatchTimelines = make(map[string]jobDispatchTimeline)
	}
	timeline := s.dispatchTimelines[jobID]
	timeline.AcceptedAt = time.Now()
	s.dispatchTimelines[jobID] = timeline
	// Retain the logger for this acceptance; its timer can outlive the caller.
	acceptLogger := logger.Logger
	livekitStoreServerPendingAccept(PendingAcceptStoreOptions{
		Pending: s.pendingAccepts,
		Timers:  s.pendingTimers,
		JobID:   jobID,
		Args:    args,
		Timeout: assignmentTimeout,
		OnTimeout: func(jobID string, timer *time.Timer) {
			s.mu.Lock()
			expired := livekitExpireServerPendingAccept(s.pendingAccepts, s.pendingTimers, jobID, timer)
			if expired {
				delete(s.dispatchTimelines, jobID)
			}
			s.mu.Unlock()
			if expired {
				acceptLogger.Warnw("assignment timed out after availability accept", nil, "jobId", jobID)
			}
		},
	})
	s.mu.Unlock()
}

func (s *AgentServer) handleAssignment(ctx context.Context, req *JobAssignment) {
	assignment := livekitJobAssignmentInfo(req, s.Options.WSRL)
	jobID := assignment.JobID
	logger.Logger.Infow("Received job assignment", "jobId", jobID)
	s.mu.Lock()
	args, accepted := livekitAcceptServerPendingAssignment(s.pendingAccepts, s.pendingTimers, jobID)
	if !accepted {
		s.mu.Unlock()
		logger.Logger.Warnw("received assignment for unknown job", nil, "jobId", jobID)
		return
	}

	assignedJob := livekitServerAssignmentContextValues(AssignmentContextValueOptions{
		Assignment:      assignment,
		AcceptArguments: args,
		WorkerID:        s.workerID,
	})
	jobCtx := NewJobContext(assignedJob.Job, assignedJob.URL, s.Options.APIKey, s.Options.APISecret)
	jobCtx.dispatchTimeline = s.dispatchTimelines[jobID]
	jobCtx.dispatchTimeline.AssignedAt = time.Now()
	delete(s.dispatchTimelines, jobID)
	jobCtx.shutdownTimeout = time.Duration(s.Options.ShutdownProcessTimeoutSeconds * float64(time.Second))
	jobCtx.process = s.newJobProcess()
	if assignedJob.EnableRecording {
		jobCtx.InitRecording(livekitServerRecordingOptions())
	}
	jobCtx.token = assignedJob.Token
	jobCtx.workerID = assignedJob.WorkerID
	jobCtx.AcceptArguments = assignedJob.AcceptArguments
	jobCtx.LogContextFields()["worker_id"] = jobCtx.WorkerID()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.activeJobs[assignedJob.JobID] = jobCtx
	s.mu.Unlock()

	if err := s.sendWorkerMessage(livekitServerJobRunningMessage(jobID)); err != nil {
		if isWorkerWebSocketDisconnected(err) {
			logger.Logger.Debugw("skipping running job status after worker websocket disconnect", jobLogValues(jobCtx, "jobId", jobID)...)
		} else {
			logger.Logger.Errorw("failed to update job status", err, "jobId", jobID)
		}
	}

	if s.entrypointFnc != nil {
		jobCtx.markEntrypointStarted()
		go func() {
			livekitRunServerJobEntrypointLifecycle(JobEntrypointLifecycleOptions{
				Context: ctx,
				Entrypoint: func() error {
					return s.runJobEntrypoint(jobCtx)
				},
				MarkDone: jobCtx.markEntrypointDone,
				OnResult: func(result EntrypointResult) {
					if result.Recovered != nil {
						logger.Logger.Errorw("Job entrypoint panicked", fmt.Errorf("%v", result.Recovered), jobLogValues(jobCtx, "jobId", jobID)...)
					}
					if result.Err != nil {
						logger.Logger.Errorw("Job entrypoint failed", result.Err, jobLogValues(jobCtx, "jobId", jobID)...)
					}
				},
				Terminated:   jobCtx.Terminated,
				ShutdownDone: jobCtx.ShutdownDone(),
				Shutdown: func(reason string) {
					jobCtx.Shutdown(reason)
				},
				Finish: func() bool {
					return s.finishJob(jobCtx)
				},
				SendStatus: func(status JobStatus) error {
					err := s.sendWorkerMessage(livekitServerJobStatusMessage(jobID, status))
					if err != nil {
						if isWorkerWebSocketDisconnected(err) {
							logger.Logger.Debugw("skipping job status update after worker websocket disconnect", jobLogValues(jobCtx, "jobId", jobID)...)
							return nil
						}
						logger.Logger.Errorw("failed to update job status", err, jobLogValues(jobCtx, "jobId", jobID)...)
					}
					return err
				},
			})
		}()
	}
}

func (s *AgentServer) handleTermination(req *JobTermination) {
	termination := livekitJobTerminationInfo(req)
	jobID := termination.JobID
	logger.Logger.Infow("Received job termination", "jobId", jobID)
	terminationStart := time.Now()
	defer func() {
		logger.Logger.Infow("job termination handled", "jobId", jobID, "duration", time.Since(terminationStart))
	}()

	s.mu.Lock()
	jobCtx, exists := s.activeJobs[jobID]
	if exists {
		delete(s.activeJobs, jobID)
		s.finishingJobs[jobID] = jobCtx
	}
	s.mu.Unlock()

	plan := livekitServerJobTerminationPlanForActiveJob(exists)
	if plan.MarkTerminated {
		jobCtx.markTerminated()
	}
	if plan.Shutdown {
		jobCtx.Shutdown("")
	}
	if plan.WaitEntrypoint {
		if !jobCtx.waitForEntrypointDone(localEntrypointCloseWait) {
			logger.Logger.Warnw("job entrypoint did not exit before termination finalized", nil, "jobId", jobID)
		}
	}
	if plan.Finish {
		s.finishJob(jobCtx)
	}
}

// ExecuteLocalJob runs a job locally without connecting to the worker service, useful for the CLI console
func (s *AgentServer) ExecuteLocalJob(ctx context.Context, roomName string, participantIdentity string) error {
	return s.ExecuteLocalJobWithOptions(ctx, roomName, participantIdentity, livekitDefaultServerFakeLocalJobOptions())
}

func (s *AgentServer) ExecuteLocalJobWithOptions(ctx context.Context, roomName string, participantIdentity string, options LocalJobOptions) error {
	participantIdentity, err := livekitPrepareServerLocalJobRunOptions(participantIdentity, options)
	if err != nil {
		return err
	}
	if s.entrypointFnc == nil {
		return workerReferenceError(rtcSessionRequiredMessage)
	}
	jobCtx := newLocalJobContextWithOptions(roomName, participantIdentity, s.Options, options)
	if options == livekitDefaultServerFakeLocalJobOptions() {
		jobCtx = newLocalJobContext(roomName, participantIdentity, s.Options)
	}
	localJob := livekitServerLocalJobExecutorPlan(jobCtx.Job)
	jobCtx.workerID = s.workerID
	jobCtx.LogContextFields()["worker_id"] = jobCtx.WorkerID()
	shutdownCh := make(chan struct{})
	_ = jobCtx.AddShutdownCallback(func() {
		close(shutdownCh)
	})
	entrypointDone := make(chan struct{})

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("worker is closed")
	}
	s.activeJobs[localJob.JobID] = jobCtx
	s.mu.Unlock()

	entrypoint := func() error {
		defer func() {
			if recovered := recover(); recovered != nil {
				logger.Logger.Errorw("Local job entrypoint panicked", fmt.Errorf("%v", recovered), jobLogValues(jobCtx, "jobId", localJob.JobID)...)
				jobCtx.Shutdown("job crashed")
				panic(recovered)
			}
		}()
		if err := s.runJobEntrypoint(jobCtx); err != nil {
			logger.Logger.Errorw("Local job entrypoint failed", err, jobLogValues(jobCtx, "jobId", localJob.JobID)...)
			jobCtx.Shutdown("job failed")
			return err
		}
		return nil
	}
	if err := s.launchLocalJobExecutor(ctx, jobCtx, entrypoint, entrypointDone); err != nil {
		s.finishJob(jobCtx)
		return err
	}

	// Block until the local job is canceled or the job context shuts down.
	select {
	case <-ctx.Done():
		jobCtx.Shutdown("")
		waitForLocalEntrypoint(entrypointDone)
	case <-shutdownCh:
	}
	s.finishJob(jobCtx)
	if reportPath := livekitServerLocalJobSessionReportPath(options, jobCtx.SessionDirectory()); reportPath != "" {
		// finishJob can release its foreground wait before teardown settles.
		// Never serialize a report still owned by background finalization.
		timer := time.NewTimer(localEntrypointCloseWait)
		defer timer.Stop()
		select {
		case <-jobCtx.finishDone:
			return saveSessionReport(reportPath, jobCtx.Report)
		case <-timer.C:
			return fmt.Errorf("local session report not saved: job finalization did not settle within %s", localEntrypointCloseWait)
		}
	}
	return nil
}

func (s *AgentServer) launchLocalJobExecutor(ctx context.Context, jobCtx *JobContext, entrypoint func() error, entrypointDone chan<- struct{}) error {
	info := runningJobInfoFromContext(jobCtx)
	localJob := livekitServerLocalJobExecutorPlan(jobCtx.Job)
	if s.Options.NumIdleProcessesSet && s.Options.NumIdleProcesses > 0 {
		pool := newLocalProcPool(s.Options.NumIdleProcesses, s.Options.JobExecutorType, entrypoint)
		pool.SetTargetIdleProcesses(s.Options.NumIdleProcesses)
		pool.SetCloseTimeout(time.Duration(s.Options.ShutdownProcessTimeoutSeconds * float64(time.Second)))
		if err := pool.Start(ctx); err != nil {
			_ = pool.Close()
			return err
		}
		if err := pool.LaunchRunningJob(ctx, info); err != nil {
			_ = pool.Close()
			return err
		}
		go func() {
			if executor := pool.GetByJobID(localJob.JobID); executor != nil {
				_ = executor.Close(context.Background())
			}
			_ = pool.Close()
			close(entrypointDone)
		}()
		return nil
	}

	executor := newLocalJobExecutor(localJob.ExecutorID, entrypoint)
	if err := executor.LaunchRunningJob(ctx, info); err != nil {
		return err
	}
	go func() {
		_ = executor.Close(context.Background())
		close(entrypointDone)
	}()
	return nil
}

func waitForLocalEntrypoint(done <-chan struct{}) {
	timer := time.NewTimer(localEntrypointCloseWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logger.Logger.Warnw("local job entrypoint did not exit in time", nil)
	}
}

func (s *AgentServer) newJobProcess() *JobProcess {
	return NewJobProcess(s.Options.JobExecutorType, s.Options.UserArguments, s.Options.HTTPProxy)
}

func (s *AgentServer) runJobEntrypoint(jobCtx *JobContext) (resultErr error) {
	if jobCtx == nil {
		return fmt.Errorf("job context is nil")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("worker is closed")
	}
	if s.sessionTransportErr != nil {
		s.mu.Unlock()
		return s.sessionTransportErr
	}
	s.entrypoints++
	defer func() { s.mu.Lock(); s.entrypoints--; s.mu.Unlock() }()
	jobCtx.sessionTransport = s.sessionTransport
	s.executionStarted = true
	jobCtx.serverTracerProvider = s.tracerProvider
	s.mu.Unlock()
	if jobCtx.process == nil {
		jobCtx.process = s.newJobProcess()
	}
	if s.Options.SetupFunc != nil {
		if err := s.Options.SetupFunc(jobCtx.process); err != nil {
			return fmt.Errorf("worker setup failed: %w", err)
		}
	}
	// Entrypoints get a non-nil JobContext.Room. The room is allocated only, not
	// joined: StartSession still owns the connect, so RoomIO is always registered
	// before the first room event can fire. Fake/local jobs have no real room.
	if !jobCtx.IsFakeJob() {
		jobCtx.PrepareRoom()
	}
	jobCtx.traceMu.Lock()
	jobCtx.dispatchTimeline.EntrypointAt = time.Now()
	jobCtx.traceMu.Unlock()
	defer func() {
		jobCtx.traceMu.Lock()
		jobCtx.entrypointReturnedAt = time.Now()
		if jobCtx.jobSpan != nil {
			jobCtx.jobSpan.AddEvent("entrypoint_returned", trace.WithTimestamp(jobCtx.entrypointReturnedAt))
			recordJobSpanError(jobCtx.jobSpan, resultErr)
		}
		jobCtx.traceMu.Unlock()
	}()
	return runWithJobContext(jobCtx, func() error {
		return s.entrypointFnc(jobCtx)
	})
}

func (s *AgentServer) finishJob(jobCtx *JobContext) bool {
	if jobCtx == nil {
		return false
	}
	plan := livekitServerJobFinishPlan(jobCtx.Job)
	if !plan.Finish {
		return false
	}
	finalized := false
	jobCtx.finishOnce.Do(func() {
		jobCtx.finishDone = make(chan struct{})
		finalized = true
	})
	if !finalized {
		return false
	}

	s.trackFinishingJob(jobCtx)

	foregroundDone := make(chan struct{})
	go func() {
		defer close(jobCtx.finishDone)
		s.finishJobLifecycle(jobCtx, plan.JobID, foregroundDone)
	}()

	<-foregroundDone

	return true
}

func (s *AgentServer) finishJobLifecycle(jobCtx *JobContext, jobID string, foregroundDone chan struct{}) {
	releaseForeground := sync.OnceFunc(func() { close(foregroundDone) })

	defer func() {
		if recovered := recover(); recovered != nil {
			logger.Logger.Errorw("job teardown panicked", fmt.Errorf("%v", recovered), jobLogValues(jobCtx, "jobId", jobID)...)
		}

		if err := jobCtx.FinalizeObservability(context.Background()); err != nil {
			logger.Logger.Errorw("failed to finalize job observability", err, jobLogValues(jobCtx, "jobId", jobID)...)
		}
		if err := jobCtx.onCleanUp(); err != nil {
			logger.Logger.Errorw("failed to run job cleanup", err, jobLogValues(jobCtx, "jobId", jobID)...)
		}

		s.untrackFinishingJob(jobCtx)
		releaseForeground()
	}()

	shutdownSettled := jobCtx.startShutdown("")
	select {
	case <-shutdownSettled:
	default:
		releaseForeground()
		<-shutdownSettled
	}

	sessionEndDone, sessionEndTimedOut := s.runSessionEnd(jobCtx)
	if sessionEndTimedOut {
		releaseForeground()
		<-sessionEndDone
	}

	s.uploadJobSessionReport(jobCtx)

}

func (s *AgentServer) trackFinishingJob(jobCtx *JobContext) {
	jobID := jobCtx.JobID()

	s.mu.Lock()
	if current := s.activeJobs[jobID]; current == jobCtx {
		delete(s.activeJobs, jobID)
	}

	if s.finishingJobs == nil {
		s.finishingJobs = make(map[string]*JobContext)
	}

	s.finishingJobs[jobID] = jobCtx
	s.mu.Unlock()
}

func (s *AgentServer) untrackFinishingJob(jobCtx *JobContext) {
	jobID := jobCtx.JobID()

	s.mu.Lock()
	if current := s.finishingJobs[jobID]; current == jobCtx {
		delete(s.finishingJobs, jobID)
	}
	s.mu.Unlock()
}

func (s *AgentServer) uploadJobSessionReport(jobCtx *JobContext) {
	if jobCtx == nil {
		return
	}
	_, span := telemetry.StartSpan(jobCtx.shutdownTraceContext(context.Background()), "session_end_upload")
	defer span.End()
	plan := jobSessionReportUploadPlan(jobCtx, s.Options)
	if !plan.Upload {
		return
	}
	if observability := jobCtx.Observability(); observability != nil {
		ctx := observability.Context(context.Background())
		err := errors.Join(
			agent.EmitSessionReportTelemetry(ctx, observability, plan.AgentName, plan.Report),
			uploadSessionRecordingOnly(plan.URL, plan.APIKey, plan.APISecret, plan.Report),
		)
		if err != nil {
			recordJobSpanError(span, err)
			logger.Logger.Errorw("failed to upload session report", err, jobLogValues(jobCtx, "jobId", plan.JobID)...)
		}
		return
	}
	err := uploadSessionReport(
		plan.URL,
		plan.APIKey,
		plan.APISecret,
		plan.AgentName,
		plan.Report,
	)
	if err != nil {
		recordJobSpanError(span, err)
		logger.Logger.Errorw("failed to upload session report", err, jobLogValues(jobCtx, "jobId", plan.JobID)...)
	}
}

func shouldUploadJobSessionReport(jobCtx *JobContext) bool {
	if jobCtx == nil {
		return false
	}
	return jobSessionReportUploadPlan(jobCtx, WorkerOptions{}).Upload
}

func jobSessionReportUploadPlan(jobCtx *JobContext, opts WorkerOptions) JobSessionReportUploadPlanResult {
	if jobCtx == nil {
		return JobSessionReportUploadPlanResult{}
	}
	report := jobCtx.Report
	generatedReport, err := jobCtx.MakeSessionReport()
	if err != nil {
		logger.Logger.Errorw("failed to make session report", err, jobLogValues(jobCtx))
	} else {
		report = generatedReport
	}
	return livekitServerJobSessionReportUploadPlan(JobSessionReportUploadPlanOptions{
		Job:       jobCtx.Job,
		FakeJob:   jobCtx.IsFakeJob(),
		Report:    report,
		URL:       jobCtx.url,
		APIKey:    opts.APIKey,
		APISecret: opts.APISecret,
		AgentName: opts.AgentName,
	})
}

func (s *AgentServer) runSessionEnd(jobCtx *JobContext) (<-chan struct{}, bool) {
	done := make(chan struct{})
	if s.sessionEndFnc == nil {
		close(done)

		return done, false
	}

	plan := livekitServerJobSessionEndPlan(JobSessionEndPlanOptions{
		Job:            jobCtx.Job,
		TimeoutSeconds: s.Options.SessionEndTimeoutSeconds,
	})
	_, span := telemetry.StartSpan(jobCtx.shutdownTraceContext(context.Background()), "on_session_end", trace.WithAttributes(attribute.String("lk.callback.name", callbackTraceName(s.sessionEndFnc))))
	go func() {
		defer close(done)
		defer span.End()
		defer func() {
			if recovered := recover(); recovered != nil {
				recordJobSpanError(span, fmt.Errorf("session end callback panicked: %v", recovered))
				logger.Logger.Errorw("Session end callback panicked", fmt.Errorf("%v", recovered), jobLogValues(jobCtx, "jobId", plan.JobID)...)
			}
		}()

		if err := s.sessionEndFnc(jobCtx); err != nil {
			recordJobSpanError(span, err)
			logger.Logger.Errorw("Session end callback failed", err, jobLogValues(jobCtx, "jobId", plan.JobID)...)
		}
	}()

	if plan.Timeout <= 0 {
		<-done

		return done, false
	}

	timer := time.NewTimer(plan.Timeout)
	defer timer.Stop()
	select {
	case <-done:
		return done, false
	case <-timer.C:
		recordJobSpanError(span, context.DeadlineExceeded)
		logger.Logger.Errorw("Session end callback timed out", nil, jobLogValues(jobCtx, "jobId", plan.JobID, "timeout", plan.Timeout)...)

		return done, true
	}
}

func saveSessionReport(path string, report *agent.SessionReport) error {
	if report == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create session report directory: %w", err)
	}
	reportBytes, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session report: %w", err)
	}
	if err := os.WriteFile(path, reportBytes, 0o644); err != nil {
		return fmt.Errorf("write session report: %w", err)
	}
	return nil
}

func newLocalJobContext(roomName string, participantIdentity string, opts WorkerOptions) *JobContext {
	return newLocalJobContextWithOptions(roomName, participantIdentity, opts, livekitDefaultServerFakeLocalJobOptions())
}

func newLocalJobContextWithOptions(roomName string, participantIdentity string, opts WorkerOptions, options LocalJobOptions) *JobContext {
	opts = resolveWorkerOptions(opts)
	localPlan := livekitServerLocalJobContextSetupPlan(LocalJobContextSetupPlanOptions{
		RoomName:            roomName,
		ParticipantIdentity: participantIdentity,
		APIKey:              opts.APIKey,
		APISecret:           opts.APISecret,
		TTL:                 time.Hour,
		Options:             options,
		NewIdentity:         mathutil.ShortUUID,
	})

	jobCtx := NewJobContext(localPlan.Job, opts.WSRL, opts.APIKey, opts.APISecret)
	jobCtx.shutdownTimeout = time.Duration(opts.ShutdownProcessTimeoutSeconds * float64(time.Second))
	jobCtx.AcceptArguments = JobAcceptArguments{Identity: localPlan.AcceptIdentity}
	jobCtx.fakeJob = localPlan.FakeJob
	if localPlan.InitRecording {
		jobCtx.InitRecording(localPlan.RecordingOptions)
	}
	jobCtx.SetSessionDirectory(localPlan.SessionDirectory)
	jobCtx.process = NewJobProcess(opts.JobExecutorType, opts.UserArguments, opts.HTTPProxy)
	jobCtx.token = localPlan.Token
	return jobCtx
}
