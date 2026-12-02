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
	fields := []any{"native_level", level.String(), "target", record.GetTarget()}
	if record.ModulePath != nil {
		fields = append(fields, "module_path", record.GetModulePath())
	}
	if record.File != nil {
		fields = append(fields, "file", record.GetFile())
	}
	if record.Line != nil {
		fields = append(fields, "line", record.GetLine())
	}

	msg := record.GetMessage()
	switch level {
	case pb.LogLevel_LOG_ERROR:
		logger.Logger.Errorw(msg, nil, fields...)
	case pb.LogLevel_LOG_WARN:
		logger.Logger.Warnw(msg, nil, fields...)
	case pb.LogLevel_LOG_INFO:
		logger.Logger.Infow(msg, fields...)
	default: // DEBUG and TRACE share the worker's most verbose level.
		logger.Logger.Debugw(msg, fields...)
	}
}
