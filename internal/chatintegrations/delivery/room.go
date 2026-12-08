package delivery

import (
	"context"
	"errors"
)

var ErrReaderStopped = errors.New("the chat worker stopped before starting the reader")

// ActiveReader carries provider-specific state for this run only. Data is
// discarded with the generation.
type ActiveReader[T any] struct {
	Generation string
	Context    context.Context
	Done       chan struct{}
	Cancel     context.CancelFunc
	Data       T
	drained    bool // read after Done closes
}

func (r *ActiveReader[T]) Drained() bool {
	select {
	case <-r.Done:
		return r.drained
	default:
		return false
	}
}

// RoomOutput is serialized by the caller's room lock. The reader and its
// provider callbacks must therefore never need that lock to exit.
type RoomOutput[T any] struct {
	Reader *ActiveReader[T]
}

type RoomResume[T any] struct {
	Parent        context.Context
	Replay        Reader
	Launch        func(func()) bool
	Run           func(*ActiveReader[T], Checkpoint) error
	OnCheckpoint  func(Checkpoint) // optional presence projection
	OnLinkChanged func()           // optional provider cleanup
}

func (r *RoomOutput[T]) Stop() {
	if r.Reader != nil {
		r.Reader.Cancel()
		<-r.Reader.Done
		r.Reader = nil
	}
}

// Resume follows the current checkpoint. The provider checks access in its
// caller or reader, and reader identity is scoped to the checkpoint's generation.
func (r *RoomOutput[T]) Resume(ctx context.Context, request RoomResume[T]) error {
	checkpoint, err := r.loadCheckpoint(ctx, request)
	if err != nil {
		return err
	}
	hadReader := r.Reader != nil
	if r.Reader != nil && r.Reader.Generation != checkpoint.Generation {
		r.Stop()
	}
	finished := r.Reader == nil
	if r.Reader != nil {
		select {
		case <-r.Reader.Done:
			finished = true
		default:
		}
	}
	if finished && hadReader {
		// The previous reader may have confirmed its last CAS during the join.
		checkpoint, err = r.loadCheckpoint(ctx, request)
		if err != nil {
			return err
		}
	}
	if request.OnCheckpoint != nil {
		request.OnCheckpoint(checkpoint)
	}
	if !finished || (r.Reader != nil && r.Reader.Generation == checkpoint.Generation && r.Reader.drained) {
		return nil
	}
	return r.start(ctx, request, checkpoint)
}

func (r *RoomOutput[T]) loadCheckpoint(ctx context.Context, request RoomResume[T]) (Checkpoint, error) {
	checkpoint, err := request.Replay.Checkpoints.LoadCheckpoint(ctx)
	if errors.Is(err, ErrLinkChanged) {
		if request.OnLinkChanged != nil {
			request.OnLinkChanged()
		}
		r.Stop()
	}
	return checkpoint, err
}

func (r *RoomOutput[T]) start(ctx context.Context, request RoomResume[T], checkpoint Checkpoint) error {
	r.Stop()
	checkpoint, err := request.Replay.Prepare(ctx, checkpoint)
	if err != nil {
		return err
	}
	readerCtx, cancel := context.WithCancel(request.Parent)
	reader := &ActiveReader[T]{Generation: checkpoint.Generation, Context: readerCtx, Done: make(chan struct{}), Cancel: cancel}
	if !request.Launch(func() {
		defer close(reader.Done)
		reader.drained = request.Run(reader, checkpoint) == nil
	}) {
		cancel()
		return ErrReaderStopped
	}
	r.Reader = reader
	return nil
}
