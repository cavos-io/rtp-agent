package nativeinprocess

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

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
	q := newEventQueue(1)
	q.push(data, 1)
	close(q.logs)
	forwardNativeLogs(q.logs)

	decoder := json.NewDecoder(&output)
	for i, level := range []string{"error", "warn", "info", "debug", "debug"} {
		var entry map[string]any
		if err := decoder.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		if entry["level"] != level || entry["logger"] != "livekit_ffi."+target || entry["msg"] != message {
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

type blockingNativeLogger struct {
	protologger.Logger
	entered chan struct{}
	resume  chan struct{}
}

func (l *blockingNativeLogger) WithName(string) protologger.Logger { return l }

func (l *blockingNativeLogger) WithComponent(string) protologger.Logger { return l }

func (l *blockingNativeLogger) Infow(string, ...any) {
	select {
	case l.entered <- struct{}{}:
	default:
	}
	<-l.resume
}

func TestBlockedNativeLogSinkPreservesTransportCallbacks(t *testing.T) {
	q := newEventQueue(1)
	log := &blockingNativeLogger{Logger: logger.Logger, entered: make(chan struct{}, 1), resume: make(chan struct{})}
	logger.SetLogger(log)
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardNativeLogs(q.logs)
	}()
	var pushed chan struct{}
	defer func() {
		close(log.resume)
		if pushed != nil {
			<-pushed
		}
		close(q.logs)
		<-done
		logger.SetLogger(log.Logger)
	}()

	events := make(chan callbackEvent, 1)
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Logs{Logs: &pb.LogBatch{Records: []*pb.LogRecord{{Level: pb.LogLevel_LOG_INFO.Enum(), Target: proto.String("test"), Message: proto.String("blocked")}}}}})
	batch := (<-events).data
	q.push(batch, 1)
	select {
	case <-log.entered:
	case <-time.After(time.Second):
		t.Fatal("log sink never received the first batch")
	}
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_RoomEvent{RoomEvent: &pb.RoomEvent{}}})
	control := (<-events).data
	pushed = make(chan struct{})
	go func() {
		defer close(pushed)
		for range 4097 {
			q.push(batch, 2)
		}
		q.push(control, 123)
	}()
	select {
	case event := <-q.events:
		if event.at != 123 || !bytes.Equal(event.data, control) {
			t.Fatal("unexpected transport callback", event)
		}
	case <-time.After(time.Second):
		t.Fatal("control callback stalled behind the blocked log sink")
	}
	if q.overflow.Load() {
		t.Fatal("log traffic overflowed the transport queue")
	}
}
