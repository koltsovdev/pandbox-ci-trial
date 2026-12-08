package docker

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const replicaReadinessBudget = time.Minute

// replicaServer is a local mongod started with --replSet rs0, the way a
// sandbox service container starts it.
type replicaServer struct {
	mongod, mongosh, dbPath, port string
	process                       *exec.Cmd
}

// TestMongoReplicaReadinessInitiatesAndRestartsWithMongosh runs the production
// readiness script through a real mongosh against a real uninitialized
// mongod. Set PANDBOX_TEST_MONGOD and PANDBOX_TEST_MONGOSH to the binaries;
// the required CI environment scenario runs the same path in containers.
func TestMongoReplicaReadinessInitiatesAndRestartsWithMongosh(t *testing.T) {
	server := startReplicaServer(t)
	script := mongoReplicaReadyScript("127.0.0.1:" + server.port)
	if output, attempts := server.waitReady(t, script); attempts < 2 {
		t.Fatalf("an uninitialized set was ready on the first probe: %q", output)
	}
	server.restart(t)
	server.waitReady(t, script)
	transaction := `var s = db.getMongo().startSession(); s.startTransaction(); s.getDatabase("pandbox").replica.insertOne({_id: "sentinel"}); s.commitTransaction(); s.endSession(); print("transaction-committed state=" + rs.status().myState)`
	if output, err := server.shell("mongodb://127.0.0.1:"+server.port+"/pandbox?replicaSet=rs0", transaction); err != nil || !strings.Contains(output, "transaction-committed state=1") {
		t.Fatalf("replica-set transaction: %q %v", output, err)
	}
}

func startReplicaServer(t *testing.T) *replicaServer {
	t.Helper()
	server := &replicaServer{mongod: os.Getenv("PANDBOX_TEST_MONGOD"), mongosh: os.Getenv("PANDBOX_TEST_MONGOSH"), dbPath: t.TempDir()}
	if server.mongod == "" || server.mongosh == "" {
		t.Skip("PANDBOX_TEST_MONGOD and PANDBOX_TEST_MONGOSH name real mongod and mongosh binaries")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server.port = strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	server.start(t)
	t.Cleanup(server.stop)
	return server
}

func (s *replicaServer) start(t *testing.T) {
	t.Helper()
	s.process = exec.Command(s.mongod, "--replSet", "rs0", "--bind_ip", "127.0.0.1", "--port", s.port, "--dbpath", s.dbPath, "--quiet")
	if err := s.process.Start(); err != nil {
		t.Fatal(err)
	}
}

func (s *replicaServer) stop() {
	if s.process != nil && s.process.Process != nil {
		_ = s.process.Process.Signal(os.Interrupt)
		_ = s.process.Wait()
	}
}

func (s *replicaServer) restart(t *testing.T) {
	t.Helper()
	s.stop()
	s.start(t)
}

// shell runs one bounded mongosh evaluation the way the readiness exec does.
func (s *replicaServer) shell(uri, script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, s.mongosh, uri, "--quiet", "--eval", script).CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

// waitReady repeats the readiness script, as the controller's health poll
// does, until it exits 0. Each mongosh start paces the next attempt.
func (s *replicaServer) waitReady(t *testing.T, script string) (string, int) {
	t.Helper()
	deadline := time.Now().Add(replicaReadinessBudget)
	var outputs []string
	for attempt := 1; time.Now().Before(deadline); attempt++ {
		output, err := s.shell("mongodb://127.0.0.1:"+s.port, script)
		if err == nil {
			return strings.Join(outputs, " | "), attempt
		}
		outputs = append(outputs, output)
	}
	t.Fatalf("replica set never became ready; probe outputs: %q", outputs)
	return "", 0
}
