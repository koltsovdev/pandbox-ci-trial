//go:build linux

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	outputRelayChunkBytes = 32 << 10
	outputBarrierMaxBytes = 1 << 20
	outputWriteTimeout    = 2 * time.Second
	outputBarrierTimeout  = 5 * time.Second
	outputPollInterval    = 20 * time.Millisecond
)

type outputBarrierResult struct {
	incomplete   bool
	reason       string
	pendingBytes int64
}

type outputRelay struct {
	streams   []*outputRelayStream
	originals []*os.File
	started   bool
	sealed    bool
}

type outputRelayStream struct {
	reader, payload, destination *os.File
	readerFD, destinationFD      int
	barrier                      chan struct{}
	barrierDone                  chan outputBarrierResult
	stop                         chan struct{}
	done                         chan struct{}
}

func newOutputRelay(stdout, stderr *os.File) (*outputRelay, error) {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	relay := &outputRelay{originals: []*os.File{stdout, stderr}}
	for _, original := range relay.originals {
		reader, payload, err := os.Pipe()
		if err != nil {
			relay.abort()
			return nil, fmt.Errorf("create capture pipe: %w", err)
		}
		readerFD := int(reader.Fd())
		fd, err := unix.FcntlInt(original.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			reader.Close()
			payload.Close()
			relay.abort()
			return nil, fmt.Errorf("duplicate relay destination: %w", err)
		}
		destination := os.NewFile(uintptr(fd), "pandbox-output-relay")
		stream := &outputRelayStream{reader: reader, payload: payload, destination: destination,
			readerFD: readerFD, destinationFD: fd, barrier: make(chan struct{}),
			barrierDone: make(chan outputBarrierResult, 1), stop: make(chan struct{}), done: make(chan struct{})}
		relay.streams = append(relay.streams, stream)
		if err := unix.SetNonblock(readerFD, true); err != nil {
			relay.abort()
			return nil, err
		}
		if err := unix.SetNonblock(fd, true); err != nil {
			relay.abort()
			return nil, err
		}
	}
	return relay, nil
}

func (r *outputRelay) stdout() *os.File { return r.streams[0].payload }
func (r *outputRelay) stderr() *os.File { return r.streams[1].payload }

func (r *outputRelay) start() {
	r.started = true
	for _, stream := range r.streams {
		go stream.run()
		stream.payload.Close()
	}
}

func (r *outputRelay) barrier() outputBarrierResult {
	if r.sealed {
		return outputBarrierResult{incomplete: true, reason: "output_barrier_repeated"}
	}
	r.sealed = true
	if !r.started {
		r.abort()
		return outputBarrierResult{incomplete: true, reason: "output_relay_not_started"}
	}
	for _, stream := range r.streams {
		close(stream.barrier)
	}
	timer := time.NewTimer(outputBarrierTimeout)
	defer timer.Stop()
	result := outputBarrierResult{}
	for _, stream := range r.streams {
		select {
		case next := <-stream.barrierDone:
			result = mergeBarrierResult(result, next)
		case <-timer.C:
			result = mergeBarrierResult(result, outputBarrierResult{incomplete: true, reason: "output_barrier_timeout"})
			// Each stream owns its descriptors, including closure. Never close a raw
			// FD concurrently with its poll/write: it could be recycled for other work.
			for _, remaining := range r.streams {
				requestRelayStop(remaining.stop)
			}
			r.closeOriginals(&result)
			return result
		}
	}
	r.closeOriginals(&result)
	return result
}

func (r *outputRelay) closeOriginals(result *outputBarrierResult) {
	seen := map[*os.File]bool{}
	for _, original := range r.originals {
		if seen[original] {
			continue
		}
		seen[original] = true
		if err := original.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			*result = mergeBarrierResult(*result, outputBarrierResult{incomplete: true, reason: "output_parent_close_failed"})
		}
	}
}

func (r *outputRelay) abort() {
	for _, stream := range r.streams {
		stream.payload.Close()
		if r.started {
			requestRelayStop(stream.stop)
		} else {
			stream.reader.Close()
			stream.destination.Close()
		}
	}
	if r.started {
		r.wait()
	}
}

func requestRelayStop(stop chan struct{}) {
	select {
	case <-stop:
	default:
		close(stop)
	}
}

func (r *outputRelay) wait() {
	for _, stream := range r.streams {
		<-stream.done
	}
}

func (s *outputRelayStream) run() {
	defer close(s.done)
	defer s.reader.Close()
	defer s.destination.Close()
	result := outputBarrierResult{}
	forwarding := true
	complete := func(next outputBarrierResult) {
		result = mergeBarrierResult(result, next)
		if !forwarding {
			return
		}
		forwarding = false
		s.destination.Close()
		s.barrierDone <- result
	}
	buffer := make([]byte, outputRelayChunkBytes)
	for {
		select {
		case <-s.stop:
			complete(outputBarrierResult{incomplete: true, reason: "output_relay_stopped"})
			return
		default:
		}
		if forwarding {
			select {
			case <-s.barrier:
				complete(s.captureBarrier(buffer))
			default:
			}
		}
		poll := []unix.PollFd{{Fd: int32(s.readerFD), Events: unix.POLLIN | unix.POLLHUP | unix.POLLERR}}
		_, err := unix.Poll(poll, int(outputPollInterval.Milliseconds()))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			complete(outputBarrierResult{incomplete: true, reason: "output_capture_poll_failed"})
			return
		}
		// Recheck before reading: the completion snapshot must precede any newly
		// accepted chunk. An in-flight chunk is already serialized by this owner.
		if forwarding {
			select {
			case <-s.barrier:
				complete(s.captureBarrier(buffer))
			default:
			}
		}
		if poll[0].Revents == 0 {
			continue
		}
		count, err := unix.Read(s.readerFD, buffer)
		if count > 0 && forwarding {
			// Preserve foreground backpressure. A busy storage reader is not a
			// completion event; the finite write deadline starts at the root barrier.
			if err := writeRelayBytesControlled(s.destinationFD, buffer[:count], time.Time{}, s.barrier, s.stop); err != nil {
				complete(outputBarrierResult{incomplete: true, reason: "output_relay_write_failed"})
			}
		}
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				continue
			}
			complete(outputBarrierResult{incomplete: true, reason: "output_capture_read_failed"})
			return
		}
		if count == 0 {
			complete(outputBarrierResult{})
			return
		}
		// After completion, continue draining into the fixed-size buffer and
		// discard. Background output neither grows a journal nor breaks its writer.
	}
}

func (s *outputRelayStream) captureBarrier(buffer []byte) outputBarrierResult {
	queued, err := unix.IoctlGetInt(s.readerFD, unix.TIOCINQ)
	if err != nil || queued < 0 {
		return outputBarrierResult{incomplete: true, reason: "output_barrier_snapshot_failed"}
	}
	result := outputBarrierResult{pendingBytes: int64(queued)}
	remaining := queued
	if remaining > outputBarrierMaxBytes {
		remaining = outputBarrierMaxBytes
		result.incomplete, result.reason = true, "output_barrier_byte_limit"
	}
	deadline := time.Now().Add(outputWriteTimeout)
	for remaining > 0 {
		want := min(remaining, len(buffer))
		count, err := unix.Read(s.readerFD, buffer[:want])
		if count > 0 {
			remaining -= count
			if err := writeRelayBytes(s.destinationFD, buffer[:count], deadline); err != nil {
				return mergeBarrierResult(result, outputBarrierResult{incomplete: true, reason: "output_barrier_write_failed"})
			}
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || count == 0 {
			return mergeBarrierResult(result, outputBarrierResult{incomplete: true, reason: "output_barrier_capture_short"})
		}
	}
	return result
}

func writeRelayBytes(fd int, value []byte, deadline time.Time) error {
	return writeRelayBytesControlled(fd, value, deadline, nil, nil)
}

func writeRelayBytesControlled(fd int, value []byte, deadline time.Time, barrier, stop <-chan struct{}) error {
	for len(value) > 0 {
		select {
		case <-stop:
			return unix.ECANCELED
		default:
		}
		if deadline.IsZero() {
			select {
			case <-barrier:
				deadline = time.Now().Add(outputWriteTimeout)
			default:
			}
		}
		pollTimeout := outputPollInterval
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return unix.ETIMEDOUT
			}
			pollTimeout = min(pollTimeout, remaining)
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT | unix.POLLERR | unix.POLLHUP}}
		ready, err := unix.Poll(poll, max(1, int(pollTimeout.Milliseconds())))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if ready == 0 {
			continue
		}
		written, err := unix.Write(fd, value)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return err
		}
		if written == 0 {
			return unix.EIO
		}
		value = value[written:]
	}
	return nil
}

func mergeBarrierResult(left, right outputBarrierResult) outputBarrierResult {
	left.pendingBytes += right.pendingBytes
	if !left.incomplete && right.incomplete {
		left.incomplete, left.reason = true, right.reason
	}
	return left
}
