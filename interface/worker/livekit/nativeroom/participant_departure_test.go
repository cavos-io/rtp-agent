//go:build nativeinprocess

package nativeroom

import (
	"testing"
	"testing/synctest"

	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	native "github.com/cavos-io/rtp-agent/interface/worker/livekit/nativeinprocess"
	"github.com/livekit/protocol/livekit"
)

func TestParticipantDisconnectedWithReason(t *testing.T) {
	for _, tt := range []struct {
		input pb.DisconnectReason
		want  livekit.DisconnectReason
	}{
		{pb.DisconnectReason_CLIENT_INITIATED, livekit.DisconnectReason_CLIENT_INITIATED},
		{pb.DisconnectReason_SERVER_SHUTDOWN, livekit.DisconnectReason_SERVER_SHUTDOWN},
		{pb.DisconnectReason_UNKNOWN_REASON, livekit.DisconnectReason_UNKNOWN_REASON},
	} {
		t.Run(tt.want.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := make(chan native.ParticipantDeparture, 1)
				events <- native.ParticipantDeparture{Identity: "caller", Reason: tt.input}
				close(events)
				release := make(chan struct{})
				var gotIdentity string
				var gotReason livekit.DisconnectReason
				legacyCalled := false
				done := startParticipantDepartures(events, Config{
					ParticipantDisconnected: func(string) { legacyCalled = true },
					ParticipantDisconnectedWithReason: func(identity string, reason livekit.DisconnectReason) {
						gotIdentity, gotReason = identity, reason
						<-release
					},
				})
				synctest.Wait()
				releasedEarly := false
				select {
				case <-done:
					releasedEarly = true
				default:
				}
				close(release)
				<-done
				if releasedEarly {
					t.Fatal("departure consumer finished before the callback returned")
				}
				if gotIdentity != "caller" || gotReason != tt.want || legacyCalled {
					t.Fatalf("callback got (%q, %v), want (caller, %v), legacy called: %t", gotIdentity, gotReason, tt.want, legacyCalled)
				}
			})
		})
	}
}

func TestParticipantDisconnectedIdentityOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan native.ParticipantDeparture, 1)
		events <- native.ParticipantDeparture{Identity: "caller", Reason: pb.DisconnectReason_CLIENT_INITIATED}
		close(events)
		var got string
		<-startParticipantDepartures(events, Config{ParticipantDisconnected: func(identity string) { got = identity }})
		if got != "caller" {
			t.Fatalf("participant = %q, want caller", got)
		}
	})
}
