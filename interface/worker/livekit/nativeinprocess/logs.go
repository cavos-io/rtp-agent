package nativeinprocess

import (
	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"github.com/cavos-io/rtp-agent/library/logger"
	"google.golang.org/protobuf/proto"
)

var nativeLogsField = (&pb.FfiEvent{}).ProtoReflect().Descriptor().Fields().ByName("logs").Number()

func forwardNativeLogs(batches <-chan []byte) {
	for raw := range batches {
		var batch pb.LogBatch
		if proto.Unmarshal(raw, &batch) == nil {
			for _, record := range batch.GetRecords() {
				forwardNativeLog(record)
			}
		}
	}
}

func forwardNativeLog(record *pb.LogRecord) {
	level := record.GetLevel()
	fields := make([]any, 0, 3)
	if record.ModulePath != nil {
		fields = append(fields, "module_path", record.GetModulePath())
	}
	if record.File != nil {
		fields = append(fields, "file", record.GetFile())
	}
	if record.Line != nil {
		fields = append(fields, "line", record.GetLine())
	}

	nativeLogger := logger.Logger.WithName("livekit_ffi")
	if record.Target != nil {
		nativeLogger = nativeLogger.WithComponent(record.GetTarget())
	}

	msg := record.GetMessage()
	switch level {
	case pb.LogLevel_LOG_ERROR:
		nativeLogger.Errorw(msg, nil, fields...)
	case pb.LogLevel_LOG_WARN:
		nativeLogger.Warnw(msg, nil, fields...)
	case pb.LogLevel_LOG_INFO:
		nativeLogger.Infow(msg, fields...)
	default: // DEBUG and TRACE share the worker's most verbose level.
		nativeLogger.Debugw(msg, fields...)
	}
}
