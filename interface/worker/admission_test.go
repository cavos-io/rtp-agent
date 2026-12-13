package worker

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	logutil "github.com/cavos-io/rtp-agent/library/logger"
	"github.com/livekit/protocol/livekit"
	protologger "github.com/livekit/protocol/logger"
)

type admissionRecordingLogger struct {
	protologger.Logger
	records []map[string]any
}

func (l *admissionRecordingLogger) Infow(message string, fields ...any) {
	if message != "worker admission decision" {
		return
	}
	record := map[string]any{}
	for i := 0; i+1 < len(fields); i += 2 {
		record[fields[i].(string)] = fields[i+1]
	}
	l.records = append(l.records, record)
}

// Catches resampling for logs, projection using a different occupancy snapshot,
// and reporting admission approval as an actual assignment.
func TestAdmissionDecisionUsesSingleSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		load     float64
		reason   string
		eligible bool
	}{
		{"eligible", 0.1, "eligible", true},
		{"projected rejection", 0.24, "projected_load", false},
		{"raw rejection", 1, "raw_load", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &admissionRecordingLogger{Logger: protologger.GetDiscardLogger()}
			previous := logutil.Logger
			logutil.SetLogger(recorder)
			t.Cleanup(func() { logutil.SetLogger(previous) })
			calls := 0
			server := NewAgentServer(WorkerOptions{
				LoadThreshold: 1, LoadThresholdSet: true,
				LoadSnapshotFunc: func(jobs int) WorkerLoadSnapshot {
					calls++
					if jobs != 3 {
						t.Fatalf("load count = %d, want active 1 + finishing 2", jobs)
					}
					return WorkerLoadSnapshot{
						Load: tc.load, JobLoad: 0.01, MaxJobs: 300,
						CPU:    ResourceLoadSample{Enabled: true, Valid: true, Value: 0.1, Limit: 0.9, Age: 20 * time.Millisecond, Source: "cgroup", Unit: "fraction"},
						Memory: ResourceLoadSample{Enabled: true, Valid: true, Value: 0.18, Limit: 0.75, Source: "cgroup", Unit: "fraction"},
					}
				},
			})
			server.activeJobs["active"] = &JobContext{}
			server.finishingJobs["finishing-1"] = &JobContext{}
			server.finishingJobs["finishing-2"] = &JobContext{}
			server.pendingAccepts["pending"] = JobAcceptArguments{}
			server.reservedSlots = 3
			var reply *livekit.AvailabilityResponse
			server.workerMessageSink = func(message *WorkerMessage) error {
				reply = message.GetAvailability()
				return nil
			}
			called := false
			server.requestFnc = func(req *JobRequest) error {
				called = true
				return req.Reject(JobRejectArguments{})
			}
			server.answerAvailability(context.Background(), &AvailabilityRequest{
				Job: &livekit.Job{Id: "job-diagnostic", Metadata: "private-payload", Room: &livekit.Room{Name: "private-room"}},
			})
			if calls != 1 || called != tc.eligible || reply == nil {
				t.Fatalf("samples=%d callback=%v reply=%v", calls, called, reply)
			}
			if len(recorder.records) != 1 {
				t.Fatalf("decision records = %d, want 1", len(recorder.records))
			}
			got := recorder.records[0]
			for key, want := range map[string]any{
				"jobId": "job-diagnostic", "raw_load": tc.load, "effective_load": tc.load * 5,
				"load_threshold": float64(1), "active_jobs": 1, "finishing_jobs": 2,
				"pending_accepts": 1, "reserved_slots": 3, "eligible": tc.eligible, "reason": tc.reason,
				"cpu_enabled": true, "cpu_valid": true, "cpu_value": 0.1, "cpu_limit": 0.9,
				"cpu_age_ms": int64(20), "memory_value": 0.18, "memory_limit": 0.75,
				"max_jobs": 300, "job_load": 0.01,
			} {
				if got[key] != want {
					t.Errorf("%s = %v, want %v", key, got[key], want)
				}
			}
			for _, value := range got {
				if value == "private-payload" || value == "private-room" {
					t.Fatal("decision record leaked job payload")
				}
			}
		})
	}
}

func TestLoadSnapshotOverrideAndLegacyFallback(t *testing.T) {
	s := NewAgentServer(WorkerOptions{
		LoadFunc:         func(*AgentServer) float64 { return 0.7 },
		LoadSnapshotFunc: func(int) WorkerLoadSnapshot { return WorkerLoadSnapshot{Load: 0.2} },
	})
	if got := s.currentLoad(); got != 0.2 {
		t.Fatalf("snapshot load = %v, want 0.2", got)
	}
	s.Options.LoadSnapshotFunc = nil
	if got := s.currentLoad(); got != 0.7 {
		t.Fatalf("legacy load = %v, want 0.7", got)
	}
}

func TestAdmissionBypassDoesNotSample(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		threshold                  float64
		simulation, draining, want bool
	}{
		{"infinite", math.Inf(1), false, false, true},
		{"disabled", 0, false, false, true},
		{"simulation", 1, true, false, true},
		{"draining", 1, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewAgentServer(WorkerOptions{
				LoadThreshold: tc.threshold, LoadThresholdSet: true, Simulation: tc.simulation,
				LoadSnapshotFunc: func(int) WorkerLoadSnapshot {
					t.Fatal("bypassed admission sampled resources")
					return WorkerLoadSnapshot{}
				},
			})
			s.draining = tc.draining
			if got := s.availableForJob(); got != tc.want {
				t.Fatalf("available = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAdmissionRecordSupportsNonFiniteLoads(t *testing.T) {
	for _, tc := range []struct {
		name            string
		load, threshold float64
		reason          string
	}{
		{"invalid load", math.NaN(), 1, "invalid_load"},
		{"infinite threshold", 0, math.Inf(1), "threshold_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &admissionRecordingLogger{Logger: protologger.GetDiscardLogger()}
			previous := logutil.Logger
			logutil.SetLogger(recorder)
			t.Cleanup(func() { logutil.SetLogger(previous) })
			s := NewAgentServer(WorkerOptions{
				LoadThreshold: tc.threshold, LoadThresholdSet: true,
				LoadFunc: func(*AgentServer) float64 { return tc.load },
			})
			s.logAdmissionDecision("job", s.admissionDecision())
			if len(recorder.records) != 1 || recorder.records[0]["reason"] != tc.reason {
				t.Fatalf("records = %+v", recorder.records)
			}
			if _, err := json.Marshal(recorder.records[0]); err != nil {
				t.Fatalf("decision cannot be encoded as JSON: %v", err)
			}
		})
	}
}

func TestLoadSnapshotOptionMerge(t *testing.T) {
	snapshot := WorkerOptions{LoadSnapshotFunc: func(int) WorkerLoadSnapshot {
		return WorkerLoadSnapshot{Load: 0.2}
	}}
	scalar := WorkerOptions{LoadFunc: func(*AgentServer) float64 { return 0.7 }}
	merged := mergeWorkerOptions(snapshot, scalar)
	s := NewAgentServer(merged)
	if got := s.currentLoad(); got != 0.7 {
		t.Fatalf("explicit scalar override load = %v", got)
	}
	merged = mergeWorkerOptions(scalar, snapshot)
	s = NewAgentServer(merged)
	if got := s.currentLoad(); got != 0.2 {
		t.Fatalf("explicit snapshot override load = %v", got)
	}
}

func TestAdmissionRecordsDistinguishResourceStates(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		cpuEnabled, cpuValid bool
		memoryEnabled        bool
		load                 float64
		wantEligible         bool
	}{
		{"CPU disabled", false, false, true, 0.2, true},
		{"memory disabled", true, true, false, 0.2, true},
		{"CPU unavailable", true, false, true, 0.2, true},
		{"count limit", true, true, true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &admissionRecordingLogger{Logger: protologger.GetDiscardLogger()}
			previous := logutil.Logger
			logutil.SetLogger(recorder)
			t.Cleanup(func() { logutil.SetLogger(previous) })
			s := NewAgentServer(WorkerOptions{
				LoadThreshold: 1, LoadThresholdSet: true,
				LoadSnapshotFunc: func(int) WorkerLoadSnapshot {
					return WorkerLoadSnapshot{
						Load: tc.load, JobLoad: tc.load, MaxJobs: 100,
						CPU:    ResourceLoadSample{Enabled: tc.cpuEnabled, Valid: tc.cpuValid},
						Memory: ResourceLoadSample{Enabled: tc.memoryEnabled, Valid: tc.memoryEnabled},
					}
				},
			})
			var response *livekit.AvailabilityResponse
			s.workerMessageSink = func(message *WorkerMessage) error {
				response = message.GetAvailability()
				return nil
			}
			s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "resource-state"}})
			if response == nil || response.Available != tc.wantEligible || len(recorder.records) != 1 {
				t.Fatalf("response=%v records=%v", response, recorder.records)
			}
			record := recorder.records[0]
			for key, want := range map[string]any{
				"cpu_enabled": tc.cpuEnabled, "cpu_valid": tc.cpuValid,
				"memory_enabled": tc.memoryEnabled, "memory_valid": tc.memoryEnabled,
				"eligible": tc.wantEligible, "job_load": tc.load,
			} {
				if record[key] != want {
					t.Errorf("%s=%v, want %v", key, record[key], want)
				}
			}
		})
	}
}
