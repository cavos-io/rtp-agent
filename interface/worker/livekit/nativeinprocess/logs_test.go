package nativeinprocess

import (
	"encoding/json"
	"testing"

	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"github.com/cavos-io/rtp-agent/library/logger"
	protologger "github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/testutil"
	"github.com/livekit/protocol/logger/zaputil"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
)

func TestDispatchNativeLogs(t *testing.T) {
	var output testutil.BufferedWriteSyncer
	log, err := protologger.NewZapLogger(&protologger.Config{JSON: true}, protologger.WithTap(zaputil.NewWriteEnabler(&output, zapcore.DebugLevel)))
	if err != nil {
		t.Fatal(err)
	}
	previous := logger.Logger
	logger.SetLogger(log)
	t.Cleanup(func() { logger.SetLogger(previous) })

	const message = "failed to negotiate the publisher: Called in wrong state: closed"
	const target = "livekit::rtc_engine::rtc_session"
	batch := &pb.LogBatch{}
	for _, level := range []pb.LogLevel{pb.LogLevel_LOG_ERROR, pb.LogLevel_LOG_WARN, pb.LogLevel_LOG_INFO, pb.LogLevel_LOG_DEBUG, pb.LogLevel_LOG_TRACE} {
		batch.Records = append(batch.Records, &pb.LogRecord{
			Level: level.Enum(), Target: proto.String(target), Message: proto.String(message),
		})
	}
	batch.Records[0].ModulePath = proto.String(target)
	batch.Records[0].File = proto.String("rtc_session.rs")
	batch.Records[0].Line = proto.Uint32(2542)
	data, err := proto.Marshal(&pb.FfiEvent{Message: &pb.FfiEvent_Logs{Logs: batch}})
	if err != nil {
		t.Fatal(err)
	}
	if err := new(Runtime).dispatch(callbackEvent{data: data}); err != nil {
		t.Fatal(err)
	}

	decoder := json.NewDecoder(&output)
	for i, level := range []string{"error", "warn", "info", "debug", "debug"} {
		var entry map[string]any
		if err := decoder.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		if entry["level"] != level || entry["native_level"] != batch.Records[i].GetLevel().String() || entry["msg"] != message || entry["target"] != target {
			t.Fatalf("record %d: %+v", i, entry)
		}
		if i == 0 {
			if entry["module_path"] != target || entry["file"] != "rtc_session.rs" || entry["line"] != float64(2542) {
				t.Fatalf("missing native source: %+v", entry)
			}
		} else if entry["module_path"] != nil || entry["file"] != nil || entry["line"] != nil {
			t.Fatalf("unexpected native source: %+v", entry)
		}
	}
	if decoder.More() {
		t.Fatal("unexpected extra log record")
	}
}
