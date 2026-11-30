package livekit

import (
	"testing"
	"time"
)

// An interrupt after a pause must judge played time without the pause. Counting it made the
// elapsed time exceed the written audio, which handed the commit RoomIO's asynchronous caption
// copy (fed through a droppable event channel) instead of the synchronizer's published caption.
func TestRoomIOFinishPlaybackLeavesPausedTimeOut(t *testing.T) {
	rio := &RoomIO{}
	rio.notifyPlaybackStarted()
	rio.setPlaybackTranscript("caption copy ", false)
	rio.mu.Lock()
	rio.playbackPosition = 300 * time.Millisecond // written audio
	rio.mu.Unlock()

	rio.PauseAudioOutput()
	time.Sleep(400 * time.Millisecond) // longer than the written audio
	rio.finishPlayback(true, "")

	ev := rio.lastPlaybackEvent
	if ev.HasSynchronizedTranscript {
		t.Fatalf("interrupt after a pause used RoomIO's caption copy %q", ev.SynchronizedTranscript)
	}
	if ev.PlaybackPosition >= 300*time.Millisecond {
		t.Fatalf("playback position = %v, want the played time without the 400 ms pause", ev.PlaybackPosition)
	}
}

// A pause that ended before the next reply started is not charged to that reply.
func TestRoomIOFinishPlaybackIgnoresPauseBeforeStart(t *testing.T) {
	rio := &RoomIO{}
	rio.PauseAudioOutput()
	time.Sleep(100 * time.Millisecond)
	rio.ResumeAudioOutput()

	rio.notifyPlaybackStarted()
	rio.mu.Lock()
	rio.playbackPosition = time.Second
	rio.mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	rio.finishPlayback(true, "")

	if got := rio.lastPlaybackEvent.PlaybackPosition; got < 150*time.Millisecond || got > 600*time.Millisecond {
		t.Fatalf("playback position = %v, want about the 150 ms played since start", got)
	}
}
