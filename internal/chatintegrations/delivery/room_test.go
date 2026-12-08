package delivery

import (
	"testing"
)

func TestRoomOutputDoesNotInstallReaderWhenLaunchIsRefused(t *testing.T) {
	var output RoomOutput[struct{}]
	cursor := &checkpointMemory{state: Checkpoint{Generation: "link", Seq: 7, Seeded: true}}
	request := RoomResume[struct{}]{
		Parent: t.Context(), Replay: Reader{Checkpoints: cursor},
		Launch: func(func()) bool { return false },
	}
	if err := output.Resume(t.Context(), request); err != ErrReaderStopped {
		t.Fatalf("Resume = %v, want launch refusal", err)
	}
	if output.Reader != nil {
		t.Fatal("launch refusal installed a reader")
	}
}
