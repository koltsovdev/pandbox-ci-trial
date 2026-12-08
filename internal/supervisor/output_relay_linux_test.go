//go:build linux

package supervisor

import (
	"bytes"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOutputRelayPreservesBackpressureUntilRootCompletion(t *testing.T) {
	stdoutReader, stdoutSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutReader.Close()
	stderrReader, stderrSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrReader.Close()
	relay, err := newOutputRelay(stdoutSink, stderrSink)
	if err != nil {
		t.Fatal(err)
	}
	writer := duplicateFile(t, relay.stdout(), "foreground-writer")
	relay.start()
	defer relay.abort()
	defer writer.Close()
	value := bytes.Repeat([]byte("foreground-output\n"), 32<<10)
	written := make(chan error, 1)
	go func() {
		_, err := writer.Write(value)
		writer.Close()
		written <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		queued, err := unix.IoctlGetInt(int(stdoutReader.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		if queued > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("foreground output never reached the destination")
		}
		time.Sleep(time.Millisecond)
	}
	// Delay the reader beyond the completion write budget while the root is
	// still producing. The old unconditional deadline discarded this output.
	select {
	case err := <-written:
		t.Fatalf("foreground writer escaped backpressure before root completion: %v", err)
	case <-time.After(outputWriteTimeout + 100*time.Millisecond):
	}
	collected := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(stdoutReader)
		collected <- data
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(outputBarrierTimeout):
		t.Fatal("foreground writer did not resume with its reader")
	}
	if result := relay.barrier(); result.incomplete {
		t.Fatalf("healthy delayed reader lost output: %+v", result)
	}
	if data := <-collected; !bytes.Equal(data, value) {
		t.Fatalf("foreground output bytes=%d, want %d", len(data), len(value))
	}
	relay.wait()
}

func TestOutputRelayBarrierIncludesFinalBytesAndExcludesRetainedOutput(t *testing.T) {
	stdoutReader, stdoutSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutReader.Close()
	stderrReader, stderrSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrReader.Close()

	relay, err := newOutputRelay(stdoutSink, stderrSink)
	if err != nil {
		t.Fatal(err)
	}
	stdoutDescendant := duplicateFile(t, relay.stdout(), "stdout-descendant")
	stderrDescendant := duplicateFile(t, relay.stderr(), "stderr-descendant")
	relay.start()
	defer stdoutDescendant.Close()
	defer stderrDescendant.Close()

	if _, err := stdoutDescendant.Write([]byte("root-final-marker")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderrDescendant.Write([]byte("root-final-error")); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	result := relay.barrier()
	if time.Since(started) > time.Second {
		t.Fatal("output barrier waited for retained writers")
	}
	if result.incomplete {
		t.Fatalf("output barrier unexpectedly incomplete: %s", result.reason)
	}

	// These descriptors represent descendants that inherited the payload pipes.
	// Writes after the trusted barrier must be drained without extending the turn.
	if _, err := stdoutDescendant.Write([]byte("background-output")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderrDescendant.Write([]byte("background-error")); err != nil {
		t.Fatal(err)
	}
	if err := stdoutDescendant.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stderrDescendant.Close(); err != nil {
		t.Fatal(err)
	}

	stdout, err := io.ReadAll(stdoutReader)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := io.ReadAll(stderrReader)
	if err != nil {
		t.Fatal(err)
	}
	if string(stdout) != "root-final-marker" {
		t.Fatalf("stdout prefix = %q, want root final marker exactly once", stdout)
	}
	if string(stderr) != "root-final-error" {
		t.Fatalf("stderr prefix = %q, want root final marker exactly once", stderr)
	}
}

func TestOutputRelayBarrierCutsOffContinuouslyWritingDescendant(t *testing.T) {
	stdoutReader, stdoutSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutReader.Close()
	stderrReader, stderrSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrReader.Close()

	relay, err := newOutputRelay(stdoutSink, stderrSink)
	if err != nil {
		t.Fatal(err)
	}
	descendant := duplicateFile(t, relay.stdout(), "continuous-descendant")
	relay.start()
	defer descendant.Close()
	collected := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(stdoutReader)
		collected <- output
	}()
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	var written atomic.Int64
	go func() {
		defer close(writerDone)
		chunk := make([]byte, 4096)
		for {
			select {
			case <-stop:
				return
			default:
			}
			count, writeErr := descendant.Write(chunk)
			written.Add(int64(count))
			if writeErr != nil {
				return
			}
		}
	}()
	time.Sleep(20 * time.Millisecond)
	started := time.Now()
	result := relay.barrier()
	time.Sleep(5 * time.Millisecond)
	close(stop)
	_ = descendant.Close()
	<-writerDone
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("barrier waited for a continuous descendant writer: %s", elapsed)
	}
	if result.incomplete {
		t.Fatalf("continuous writer made bounded barrier incomplete: %s", result.reason)
	}
	stdout := <-collected
	if len(stdout) == 0 || written.Load() <= int64(len(stdout)) {
		t.Fatalf("barrier did not cut off writes after its finite prefix: forwarded=%d written=%d", len(stdout), written.Load())
	}
}

func duplicateFile(t *testing.T, source *os.File, name string) *os.File {
	t.Helper()
	fd, err := unix.FcntlInt(uintptr(source.Fd()), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return os.NewFile(uintptr(fd), name)
}

func TestOutputRelayUnreadDestinationReportsFiniteIncompleteBoundary(t *testing.T) {
	stdoutReader, stdoutSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutReader.Close()
	defer stdoutSink.Close()
	stderrReader, stderrSink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrReader.Close()
	defer stderrSink.Close()
	// Fill the destination, then queue capture data before the relay can
	// consume it. Whether the barrier sees queued or in-flight data, the
	// relay cannot forward it to the unread destination.
	capacity, err := unix.FcntlInt(stdoutSink.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := stdoutSink.Write(make([]byte, capacity)); err != nil || n != capacity {
		t.Fatalf("fill stdout destination: wrote %d of %d bytes: %v", n, capacity, err)
	}
	relay, err := newOutputRelay(stdoutSink, stderrSink)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.abort()
	writer := duplicateFile(t, relay.stdout(), "blocked-writer")
	defer writer.Close()
	captureCapacity, err := unix.FcntlInt(writer.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("captured output")); err != nil {
		t.Fatal(err)
	}
	relay.start()
	started := time.Now()
	result := relay.barrier()
	if !result.incomplete || (result.reason != "output_barrier_write_failed" && result.reason != "output_relay_write_failed") {
		t.Fatalf("unread destination did not report incomplete delivery: %+v", result)
	}
	if time.Since(started) > outputBarrierTimeout+time.Second {
		t.Fatal("unread destination starved the completion boundary")
	}
	// A write larger than the capture pipe can finish only if the relay
	// keeps draining after the incomplete barrier.
	written := make(chan error, 1)
	go func() {
		_, err := writer.Write(make([]byte, 2*captureCapacity))
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("retained writer received a broken capture pipe: %v", err)
		}
	case <-time.After(outputWriteTimeout):
		relay.abort()
		t.Fatal("retained writer remained blocked after the incomplete barrier")
	}
	writer.Close()
	relay.wait()
}
