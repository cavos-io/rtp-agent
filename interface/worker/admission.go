package worker

import (
	"math"
	"strconv"
	"time"

	"github.com/cavos-io/rtp-agent/library/logger"
)

// ResourceLoadSample describes the measurement used to compute load.
// Invalid/disabled samples carry zero Value; Valid distinguishes them from idle.
type ResourceLoadSample struct {
	Enabled bool
	Valid   bool
	Value   float64
	Limit   float64
	Age     time.Duration
	Source  string
	Unit    string
}

// WorkerLoadSnapshot couples a load value with its diagnostic inputs.
// JobLoad is the caller's count pressure, not the SDK's pending-job projection.
type WorkerLoadSnapshot struct {
	Load              float64
	JobLoad           float64
	MaxJobs           int
	CPU               ResourceLoadSample
	Memory            ResourceLoadSample
	CPUSampleInterval time.Duration
}

type admissionOccupancy struct {
	active, finishing, pending, reserved int
	draining, closed                     bool
}

type admissionDecision struct {
	counts                      admissionOccupancy
	sample                      WorkerLoadSnapshot
	sampled, detailed, eligible bool
	effective                   float64
	reason                      string
}

func (s *AgentServer) admissionOccupancy() admissionOccupancy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admissionOccupancyLocked()
}

func (s *AgentServer) admissionOccupancyLocked() admissionOccupancy {
	return admissionOccupancy{
		active: len(s.activeJobs), finishing: len(s.finishingJobs),
		pending: len(s.pendingAccepts), reserved: s.reservedSlots + len(s.availabilityReservations),
		draining: s.draining, closed: s.closed,
	}
}

func (c admissionOccupancy) occupied() int {
	return c.active + c.finishing + c.pending + c.reserved
}

func (s *AgentServer) projectedLoad(load float64, counts admissionOccupancy) float64 {
	threshold := s.Options.LoadThreshold
	if s.Options.MaxConcurrentJobs > 0 {
		if threshold <= 0 || math.IsInf(threshold, 1) {
			threshold = 1
		}
		return math.Max(load, threshold*float64(counts.occupied())/float64(s.Options.MaxConcurrentJobs))
	}
	if threshold <= 0 {
		return load
	}
	var jobLoad float64
	if counts.active > 0 {
		jobLoad = load / float64(counts.active)
	} else {
		jobLoad = threshold / float64(max(s.Options.NumIdleProcesses, 1))
	}
	return load + float64(counts.pending+counts.reserved)*jobLoad
}

func (s *AgentServer) admissionDecision() admissionDecision {
	d := admissionDecision{counts: s.admissionOccupancy()}
	switch {
	case s.Options.MaxConcurrentJobs > 0 && d.counts.closed:
		d.reason = "closed"
		return d
	case d.counts.draining:
		d.reason = "draining"
		return d
	case s.Options.Simulation && s.Options.MaxConcurrentJobs <= 0:
		d.eligible, d.reason = true, "simulation"
		return d
	case s.Options.MaxConcurrentJobs <= 0 && (s.Options.LoadThreshold <= 0 || math.IsInf(s.Options.LoadThreshold, 1)):
		d.eligible, d.reason = true, "threshold_disabled"
		return d
	}
	d.sampled = true
	if s.Options.LoadSnapshotFunc != nil {
		d.detailed = true
		d.sample = s.Options.LoadSnapshotFunc(d.counts.active + d.counts.finishing)
	} else if s.Options.LoadFunc != nil {
		d.sample.Load = s.Options.LoadFunc(s)
	}
	return s.evaluateAdmission(d)
}

func (s *AgentServer) evaluateAdmission(d admissionDecision) admissionDecision {
	d.effective = s.projectedLoad(d.sample.Load, d.counts)
	if s.Options.MaxConcurrentJobs > 0 {
		d.eligible = false
		switch {
		case d.counts.closed:
			d.reason = "closed"
		case d.counts.draining:
			d.reason = "draining"
		case s.Options.Simulation:
			d.eligible, d.reason = true, "simulation"
		case d.counts.occupied() >= s.Options.MaxConcurrentJobs:
			d.reason = "capacity"
		case s.Options.LoadThreshold <= 0 || math.IsInf(s.Options.LoadThreshold, 1):
			d.eligible, d.reason = true, "threshold_disabled"
		case math.IsNaN(d.sample.Load):
			d.reason = "invalid_load"
		case d.sample.Load >= s.Options.LoadThreshold:
			d.reason = "raw_load"
		default:
			d.eligible, d.reason = true, "eligible"
		}
		return d
	}
	d.eligible = d.effective < s.Options.LoadThreshold
	switch {
	case d.eligible:
		d.reason = "eligible"
	case math.IsNaN(d.effective):
		d.reason = "invalid_load"
	case d.sample.Load >= s.Options.LoadThreshold:
		d.reason = "raw_load"
	default:
		d.reason = "projected_load"
	}
	return d
}

func (s *AgentServer) logAdmissionDecision(jobID string, d admissionDecision) {
	fields := []any{
		"jobId", jobID, "eligible", d.eligible, "reason", d.reason,
		"sampled", d.sampled, "resource_details", d.detailed,
		"raw_load", d.sample.Load, "effective_load", d.effective,
		"load_threshold", s.Options.LoadThreshold, "idle_processes", s.Options.NumIdleProcesses,
		"active_jobs", d.counts.active, "finishing_jobs", d.counts.finishing,
		"pending_accepts", d.counts.pending, "reserved_slots", d.counts.reserved,
		"draining", d.counts.draining, "closed", d.counts.closed,
		"job_load", d.sample.JobLoad, "max_jobs", d.sample.MaxJobs,
		"max_concurrent_jobs", s.Options.MaxConcurrentJobs,
		"cpu_enabled", d.sample.CPU.Enabled, "cpu_valid", d.sample.CPU.Valid,
		"cpu_value", d.sample.CPU.Value, "cpu_limit", d.sample.CPU.Limit,
		"cpu_age_ms", d.sample.CPU.Age.Milliseconds(), "cpu_source", d.sample.CPU.Source,
		"cpu_unit", d.sample.CPU.Unit, "cpu_sample_interval_ms", d.sample.CPUSampleInterval.Milliseconds(),
		"memory_enabled", d.sample.Memory.Enabled, "memory_valid", d.sample.Memory.Valid,
		"memory_value", d.sample.Memory.Value, "memory_limit", d.sample.Memory.Limit,
		"memory_age_ms", d.sample.Memory.Age.Milliseconds(), "memory_source", d.sample.Memory.Source,
		"memory_unit", d.sample.Memory.Unit,
	}
	// Keep invalid samples and disabled (+Inf) thresholds visible to JSON loggers.
	for i := 1; i < len(fields); i += 2 {
		if value, ok := fields[i].(float64); ok && (math.IsNaN(value) || math.IsInf(value, 0)) {
			fields[i] = strconv.FormatFloat(value, 'g', -1, 64)
		}
	}
	logger.Logger.Infow("worker admission decision", fields...)
}
