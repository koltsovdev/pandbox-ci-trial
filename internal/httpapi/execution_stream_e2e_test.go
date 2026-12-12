//go:build e2e

package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/session"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// This shares the lifecycle workspace and cleanup. The producer is deterministic
// and bounded; only counts and hashes enter CI evidence, never the raw payload.
type executionStreamNeighbor struct {
	SessionID  string
	TerminalID string
}

func executionStreamRecoveryE2E(t *testing.T, ctx context.Context, baseURL, token, ownerCookie, sessionID, profileID string, profileRevision int64, budget *installation.OutputBudget, stalledDone <-chan struct{}) executionStreamNeighbor {
	original := outputPolicyRequestE2E(t, ctx, baseURL, ownerCookie, nil)
	updateOutputQuotaE2E(t, ctx, baseURL, ownerCookie, budget, 8<<20)
	defer updateOutputQuotaE2E(t, ctx, baseURL, ownerCookie, budget, original.Requested)
	secondResponse := apiRequestOneOf(t, baseURL, token, http.MethodPost, "/v1/sessions", "stream-quota-second", map[string]any{"profile_id": profileID, "profile_revision": profileRevision, "capabilities": []string{}}, http.StatusAccepted, http.StatusCreated)
	var second struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, secondResponse, &second)
	deadline := time.Now().Add(90 * time.Second)
	for !second.Session.ReadyForWork {
		if time.Now().After(deadline) || (second.Session.Status != session.StateProvisioning && second.Session.Status != session.StateReady) {
			t.Fatalf("quota workspace not ready: %+v", second.Session)
		}
		time.Sleep(100 * time.Millisecond)
		decodeResponse(t, apiRequest(t, baseURL, token, http.MethodGet, "/v1/sessions/"+second.Session.ID, "", nil, http.StatusOK), &second)
	}
	keepNeighbor := false
	cleanupSecond := func() {
		response := apiRequestOneOf(t, baseURL, token, http.MethodDelete, "/v1/sessions/"+second.Session.ID+"?force=true", "stream-quota-cleanup", nil, http.StatusAccepted, http.StatusNoContent)
		response.Body.Close()
		deadline := time.Now().Add(30 * time.Second)
		for {
			decodeResponse(t, apiRequest(t, baseURL, token, http.MethodGet, "/v1/sessions/"+second.Session.ID, "", nil, http.StatusOK), &second)
			if second.Session.Status == session.StateDeleted && !second.Session.CleanupPending {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("quota Sandbox cleanup was not confirmed")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	t.Cleanup(func() {
		if !keepNeighbor {
			cleanupSecond()
		}
	})
	seed := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+second.Session.ID+"/executions", "stream-quota-seed", map[string]any{"argv": []string{"node", "-e", "process.stdout.write('q'.repeat(3*1024*1024)); setInterval(()=>{},1000)"}, "working_dir": "/workspace/repo"}, http.StatusAccepted)
	var seeded struct {
		Execution execution.Record `json:"execution"`
	}
	decodeResponse(t, seed, &seeded)
	waitExecutionStatus(t, ctx, baseURL, token, seeded.Execution.ID, execution.StateRunning)
	readQuotaSeedE2E(t, ctx, baseURL, token, seeded.Execution.ID, true)
	stalledTransport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil {
			if tcp, ok := connection.(*net.TCPConn); ok {
				err = tcp.SetReadBuffer(1024)
			}
			if err != nil {
				connection.Close()
			}
		}
		return connection, err
	}}
	defer stalledTransport.CloseIdleConnections()
	stalledRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/executions/"+seeded.Execution.ID+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	stalledRequest.Header.Set("Authorization", "Bearer "+token)
	stalledRequest.Header.Set("X-Pandbox-Test-Stalled", "1")
	stalled, err := (&http.Client{Transport: stalledTransport}).Do(stalledRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Body.Close()
	if stalled.StatusCode != http.StatusOK {
		t.Fatalf("stalled attachment HTTP %d", stalled.StatusCode)
	}
	// Read the same retained history while the first client is stalled. Keep
	// eviction behind this barrier so it cannot remove the backpressure fixture.
	// The second reader must complete on its first attachment.
	readQuotaSeedE2E(t, ctx, baseURL, token, seeded.Execution.ID, false)
	select {
	case <-stalledDone:
	case <-time.After(8 * time.Second):
		t.Fatal("stalled attachment did not reach its finite write deadline")
	}
	const records = 1280
	const width = 8192
	producer := `const fs=require('fs'); const {once}=require('events'); (async()=>{fs.appendFileSync('/workspace/attachments/stream-starts','started\n'); await new Promise(r=>setTimeout(r,500)); for(let i=0;i<1280;i++){let line=String(i).padStart(8,'0')+':'+ 'x'.repeat(8182)+'\n';if(!process.stdout.write(line))await once(process.stdout,'drain');await new Promise(r=>setTimeout(r,2));}})().catch(()=>process.exit(1));`
	response := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+sessionID+"/executions", "stream-recovery", map[string]any{"argv": []string{"node", "-e", producer}, "working_dir": "/workspace/repo"}, http.StatusAccepted)
	var accepted struct {
		Execution execution.Record `json:"execution"`
	}
	decodeResponse(t, response, &accepted)
	expected := sha256.New()
	for i := 0; i < records; i++ {
		fmt.Fprintf(expected, "%08d:%s\n", i, strings.Repeat("x", width-10))
	}
	actual := sha256.New()
	var cursor uint64
	total := 0
	read := func(after uint64, stopAt int, allowGap bool) (bool, bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/executions/"+accepted.Execution.ID+"/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Last-Event-ID", strconv.FormatUint(after, 10))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("stream HTTP %d", resp.StatusCode)
		}
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64<<10), 256<<10)
		kind := ""
		gap := false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				kind = strings.TrimPrefix(line, "event: ")
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := []byte(strings.TrimPrefix(line, "data: "))
			switch kind {
			case "gap":
				var lost execution.StreamGap
				if err := json.Unmarshal(payload, &lost); err != nil {
					t.Fatal(err)
				}
				if !allowGap || lost.RequestedCursor != after || lost.MissingFrom != after+1 || lost.MissingThrough < lost.MissingFrom {
					t.Fatalf("unexpected gap: %+v", lost)
				}
				after = lost.MissingThrough
				gap = true
			case "output":
				var event execution.Event
				if err := json.Unmarshal(payload, &event); err != nil {
					t.Fatal(err)
				}
				if event.Sequence != after+1 {
					t.Fatalf("noncontiguous cursor: %d after %d", event.Sequence, after)
				}
				data, err := base64.StdEncoding.DecodeString(event.Data)
				if err != nil {
					t.Fatal(err)
				}
				after = event.Sequence
				if !allowGap {
					actual.Write(data)
					total += len(data)
					cursor = after
					if stopAt > 0 && total >= stopAt {
						return false, gap
					}
				}
			case "terminal":
				var state execution.StreamState
				if err := json.Unmarshal(payload, &state); err != nil {
					t.Fatal(err)
				}
				if state.ID != accepted.Execution.ID || state.Status != execution.StateSucceeded {
					t.Fatalf("terminal %+v", state)
				}
				return true, gap
			case "error":
				t.Fatalf("stream error: %s", payload)
			}
		}
		t.Fatalf("missing terminal: %v", scanner.Err())
		return false, gap
	}
	read(0, 4<<20, false)
	terminal, gap := read(cursor, 0, false)
	if !terminal || gap || total != records*width || !bytes.Equal(actual.Sum(nil), expected.Sum(nil)) {
		t.Fatalf("continuous/reconnected output bytes=%d hash=%x expected=%x", total, actual.Sum(nil), expected.Sum(nil))
	}
	terminal, gap = read(0, 0, true)
	if !terminal || !gap {
		t.Fatal("stale reader did not receive explicit loss and terminal")
	}
	if err := budget.Reconcile(ctx, auth.OwnerID); err != nil {
		t.Fatal(err)
	}
	policy, err := budget.View(ctx, auth.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	var grants int64
	for _, grant := range policy.Grants {
		if grant.Pending != nil {
			t.Fatal("unconfirmed quota grant after output")
		}
		grants += grant.Bytes
	}
	if policy.Requested != 8<<20 || grants > policy.Requested || policy.Retained > grants || len(policy.Grants) < 2 {
		t.Fatalf("shared quota violated: limit=%d grants=%d retained=%d stores=%d", policy.Requested, grants, policy.Retained, len(policy.Grants))
	}
	cancelStarted := time.Now()
	cancelResponse := apiRequest(t, baseURL, token, http.MethodPost, "/v1/executions/"+seeded.Execution.ID+"/cancel", "quota-cancel", nil, http.StatusAccepted)
	cancelResponse.Body.Close()
	waitExecutionStatus(t, ctx, baseURL, token, seeded.Execution.ID, execution.StateCanceled)
	if time.Since(cancelStarted) > 10*time.Second {
		t.Fatal("stalled reader delayed cancellation")
	}
	stalled.Body.Close()
	t.Log("PANDBOX_EXECUTION_STALLED_PASS second_reader=responsive cancellation=confirmed history=evicted detach=deadline")
	staleSeed := executionStreamResponseE2E(t, ctx, baseURL, token, seeded.Execution.ID, 0)
	seedHistory, err := io.ReadAll(staleSeed.Body)
	staleSeed.Body.Close()
	if err != nil || !bytes.Contains(seedHistory, []byte("event: gap")) {
		t.Fatal("older output in second Sandbox was not reclaimed before newer output")
	}
	updateOutputQuotaE2E(t, ctx, baseURL, ownerCookie, budget, 16<<20)
	updateOutputQuotaE2E(t, ctx, baseURL, ownerCookie, budget, 4<<20)
	t.Log("PANDBOX_EXECUTION_QUOTA_PASS scope=owner sandboxes=2 limit=8388608 order=oldest settings=increase,decrease")
	// Reusing the accepted mutation must return its original identity, never rerun.
	duplicate := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+sessionID+"/executions", "stream-recovery", map[string]any{"argv": []string{"node", "-e", producer}, "working_dir": "/workspace/repo"}, http.StatusAccepted)
	var same struct {
		Execution execution.Record `json:"execution"`
	}
	decodeResponse(t, duplicate, &same)
	if same.Execution.ID != accepted.Execution.ID {
		t.Fatal("execution replayed")
	}
	countResponse := apiRequest(t, baseURL, token, http.MethodGet, "/v1/sessions/"+sessionID+"/files/stream-starts", "", nil, http.StatusOK)
	defer countResponse.Body.Close()
	var starts bytes.Buffer
	starts.ReadFrom(countResponse.Body)
	if starts.String() != "started\n" {
		t.Fatalf("producer side effect repeated: bytes=%d", starts.Len())
	}
	terminalResponse := apiRequestOneOf(t, baseURL, token, http.MethodPost, "/v1/sessions/"+second.Session.ID+"/terminals", "stream-quota-neighbor-terminal", map[string]any{
		"title": "Output quota neighbor", "columns": 80, "rows": 24,
	}, http.StatusAccepted, http.StatusCreated)
	var opened struct {
		Terminal struct {
			ID string
		} `json:"terminal"`
	}
	decodeResponse(t, terminalResponse, &opened)
	terminalDeadline := time.Now().Add(20 * time.Second)
	for {
		var status struct {
			Terminal struct {
				State string `json:"state"`
			} `json:"terminal"`
		}
		decodeResponse(t, apiRequest(t, baseURL, token, http.MethodGet, "/v1/terminals/"+opened.Terminal.ID, "", nil, http.StatusOK), &status)
		if status.Terminal.State == "running" {
			break
		}
		if time.Now().After(terminalDeadline) {
			t.Fatalf("unrelated Sandbox terminal did not become ready: %+v", status.Terminal)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("PANDBOX_EXECUTION_STREAM_PASS bytes=%d sha256=%x reconnect=contiguous stale=explicit_gap terminal=succeeded starts=1", total, actual.Sum(nil))
	keepNeighbor = true
	return executionStreamNeighbor{SessionID: second.Session.ID, TerminalID: opened.Terminal.ID}
}

func executionRootCompletionBackgroundServerE2E(t *testing.T, ctx context.Context, baseURL, token, sessionID string) string {
	t.Helper()
	serverScript := "set -eu; node -e 'require(\"node:http\").createServer((_req,res)=>res.end(\"pandbox-background-ok:\"+process.pid)).listen(43125,\"127.0.0.1\")' >/tmp/pandbox-background-server.log 2>&1 & server_pid=$!; printf '%s' \"$server_pid\" >/tmp/pandbox-background-server.pid; attempt=0; until node -e 'fetch(\"http://127.0.0.1:43125/health\").then(async r=>process.exit((r.status===200&&await r.text()===\"pandbox-background-ok:\"+require(\"node:fs\").readFileSync(\"/tmp/pandbox-background-server.pid\",\"utf8\"))?0:1)).catch(()=>process.exit(1))'; do attempt=$((attempt+1)); [ \"$attempt\" -lt 100 ] || exit 1; sleep 0.05; done; printf 'root-final-marker\\n'"
	response := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+sessionID+"/executions", "root-completion-live-server", map[string]any{
		"argv": []string{"/bin/sh", "-c", serverScript}, "working_dir": "/workspace/repo",
	}, http.StatusAccepted)
	var started struct {
		Execution execution.Record
	}
	decodeResponse(t, response, &started)
	acceptedAt := time.Now()
	deadline := acceptedAt.Add(10 * time.Second)
	var completed execution.Record
	for time.Now().Before(deadline) {
		statusResponse := apiRequest(t, baseURL, token, http.MethodGet, "/v1/executions/"+started.Execution.ID, "", nil, http.StatusOK)
		var current struct {
			Execution execution.Record
		}
		decodeResponse(t, statusResponse, &current)
		if current.Execution.Status == execution.StateSucceeded && current.Execution.ResourceState == "retained" && current.Execution.OutputComplete {
			completed = current.Execution
			break
		}
		if current.Execution.Status.Terminal() && current.Execution.Status != execution.StateSucceeded {
			t.Fatalf("background-server root completed as %s: %+v", current.Execution.Status, current.Execution)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if completed.ID == "" {
		t.Fatalf("root did not complete within 10 seconds while its HTTP child remained alive: execution=%+v", started.Execution)
	}
	if completed.SessionID != sessionID || completed.ExitCode == nil || *completed.ExitCode != 0 || completed.FinishedAt == nil || completed.ResourceState != "retained" {
		t.Fatalf("root result/resource ownership was not separated: %+v", completed)
	}
	if elapsed := time.Since(acceptedAt); elapsed >= 10*time.Second {
		t.Fatalf("root completion exceeded the 10 second bound: %s", elapsed)
	}
	checkScript := "fetch(\"http://127.0.0.1:43125/health\").then(async r=>{const body=await r.text();if(r.status!==200||body!==\"pandbox-background-ok:\"+require(\"node:fs\").readFileSync(\"/tmp/pandbox-background-server.pid\",\"utf8\"))process.exit(1);process.stdout.write(\"background-http-ok pid=\"+body.split(\":\")[1])}).catch(()=>process.exit(1))"
	check := func(key string) execution.Record {
		t.Helper()
		checkResponse := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+sessionID+"/executions", key, map[string]any{
			"argv": []string{"node", "-e", checkScript}, "working_dir": "/workspace/repo",
		}, http.StatusAccepted)
		var accepted struct {
			Execution execution.Record
		}
		decodeResponse(t, checkResponse, &accepted)
		result := waitExecutionStatus(t, ctx, baseURL, token, accepted.Execution.ID, execution.StateSucceeded)
		if result.SessionID != sessionID || result.ExitCode == nil || *result.ExitCode != 0 || result.LatestCursor == 0 {
			t.Fatalf("background HTTP check did not complete with output: %+v", result)
		}
		stream := executionStreamResponseE2E(t, ctx, baseURL, token, accepted.Execution.ID, 0)
		data, err := io.ReadAll(stream.Body)
		stream.Body.Close()
		output, decodeErr := decodeExecutionOutput(data)
		if err != nil || decodeErr != nil || !bytes.HasPrefix(output, []byte("background-http-ok pid=")) {
			t.Fatalf("background HTTP response was not delivered in execution output: read_error=%v", err)
		}
		return result
	}
	firstCheck := check("root-completion-server-check-one")
	rootStream := executionStreamResponseE2E(t, ctx, baseURL, token, completed.ID, 0)
	rootOutput, err := io.ReadAll(rootStream.Body)
	rootStream.Body.Close()
	decodedRootOutput, decodeErr := decodeExecutionOutput(rootOutput)
	if err != nil || decodeErr != nil || bytes.Count(decodedRootOutput, []byte("root-final-marker")) != 1 {
		t.Fatalf("root final output was not delivered exactly once: output=%q read_error=%v decode_error=%v", decodedRootOutput, err, decodeErr)
	}
	if !firstCheck.Status.Terminal() || !firstCheck.OutputComplete || firstCheck.OutputIncomplete {
		t.Fatalf("next execution did not receive a complete root output boundary: %+v", firstCheck)
	}
	t.Logf("PANDBOX_EXECUTION_ROOT_COMPLETION_PASS root=%s resource=retained checks=1 final_output=true next_check=%s", completed.ID, firstCheck.ID)
	t.Logf("PANDBOX_EXECUTION_BACKGROUND_SERVER_PASS root=%s resource=retained next_execution=%s identity=server_pid_matched", completed.ID, firstCheck.ID)
	return completed.ID
}

func executionRootCompletionAfterOutputEvictionE2E(t *testing.T, ctx context.Context, baseURL, token, sessionID, rootID string) {
	t.Helper()
	response := apiRequest(t, baseURL, token, http.MethodGet, "/v1/executions/"+rootID, "", nil, http.StatusOK)
	var root struct {
		Execution execution.Record
	}
	decodeResponse(t, response, &root)
	if root.Execution.Status != execution.StateSucceeded || root.Execution.ResourceState != "retained" || !root.Execution.OutputTruncated || !root.Execution.OutputComplete {
		t.Fatalf("output eviction lost the completed result or resource owner: %+v", root.Execution)
	}
	checkScript := "fetch(\"http://127.0.0.1:43125/health\").then(async r=>{const body=await r.text();if(r.status!==200||body!==\"pandbox-background-ok:\"+require(\"node:fs\").readFileSync(\"/tmp/pandbox-background-server.pid\",\"utf8\"))process.exit(1);process.stdout.write(\"background-http-ok pid=\"+body.split(\":\")[1])}).catch(()=>process.exit(1))"
	accepted := apiRequest(t, baseURL, token, http.MethodPost, "/v1/sessions/"+sessionID+"/executions", "root-completion-server-check-two", map[string]any{
		"argv": []string{"node", "-e", checkScript}, "working_dir": "/workspace/repo",
	}, http.StatusAccepted)
	var started struct {
		Execution execution.Record
	}
	decodeResponse(t, accepted, &started)
	checked := waitExecutionStatus(t, ctx, baseURL, token, started.Execution.ID, execution.StateSucceeded)
	if checked.ExitCode == nil || *checked.ExitCode != 0 || checked.LatestCursor == 0 {
		t.Fatalf("background server stopped responding after output eviction: %+v", checked)
	}
	stream := executionStreamResponseE2E(t, ctx, baseURL, token, rootID, 0)
	data, err := io.ReadAll(stream.Body)
	stream.Body.Close()
	if err != nil || !bytes.Contains(data, []byte("event: gap")) || !bytes.Contains(data, []byte("event: terminal")) {
		t.Fatalf("evicted root output was not represented by an explicit gap and terminal: read_error=%v", err)
	}
	t.Logf("PANDBOX_EXECUTION_ROOT_COMPLETION_PASS root=%s resource=retained output=explicit_gap checks=2 final_check=%s", rootID, checked.ID)
}

func executionStreamResponseE2E(t *testing.T, ctx context.Context, baseURL, token, id string, after uint64) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/executions/"+id+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Last-Event-ID", strconv.FormatUint(after, 10))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		t.Fatalf("stream HTTP %d", response.StatusCode)
	}
	return response
}
func readOneOutputCursorE2E(t *testing.T, ctx context.Context, baseURL, token, id string) uint64 {
	t.Helper()
	response := executionStreamResponseE2E(t, ctx, baseURL, token, id, 0)
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64<<10), 256<<10)
	output := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			output = line == "event: output"
		}
		if output && strings.HasPrefix(line, "data: ") {
			var event execution.Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
				t.Fatal(err)
			}
			if event.Sequence == 0 {
				t.Fatal("missing output cursor")
			}
			return event.Sequence
		}
	}
	t.Fatalf("missing live output before restart: %v", scanner.Err())
	return 0
}
func outputPolicyRequestE2E(t *testing.T, ctx context.Context, baseURL, cookie string, edit any) installation.OutputPolicy {
	t.Helper()
	method := http.MethodGet
	var body io.Reader
	if edit != nil {
		method = http.MethodPut
		encoded, err := json.Marshal(edit)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, baseURL+"/v1/settings/execution-output", body)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	request.Header.Set("Origin", baseURL)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(response.Body)
		t.Fatalf("quota %s HTTP %d: %s", method, response.StatusCode, data)
	}
	var result struct {
		Policy installation.OutputPolicy `json:"policy"`
	}
	if err = json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result.Policy
}
func updateOutputQuotaE2E(t *testing.T, ctx context.Context, baseURL, cookie string, budget *installation.OutputBudget, limit int64) {
	t.Helper()
	before := outputPolicyRequestE2E(t, ctx, baseURL, cookie, nil)
	saved := outputPolicyRequestE2E(t, ctx, baseURL, cookie, map[string]any{"expected_revision": before.Revision, "execution_output_storage_limit_bytes": limit})
	if saved.Requested != limit || saved.Revision <= before.Revision {
		t.Fatal("quota Save was not durable")
	}
	if err := budget.Reconcile(ctx, auth.OwnerID); err != nil {
		t.Fatal(err)
	}
	after := outputPolicyRequestE2E(t, ctx, baseURL, cookie, nil)
	if after.Requested != limit || after.Effective != limit || after.Status != "applied" {
		t.Fatalf("quota was not applied: %+v", after)
	}
}

func assertRecoveredExecutionCursorsE2E(t *testing.T, stream []byte, id string, after uint64) {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(stream))
	scanner.Buffer(make([]byte, 64<<10), 256<<10)
	kind := ""
	terminal := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			kind = strings.TrimPrefix(line, "event: ")
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := []byte(strings.TrimPrefix(line, "data: "))
		switch kind {
		case "output":
			var event execution.Event
			if err := json.Unmarshal(payload, &event); err != nil {
				t.Fatal(err)
			}
			if event.Sequence != after+1 {
				t.Fatalf("restart replay cursor %d after %d", event.Sequence, after)
			}
			after = event.Sequence
		case "gap":
			var gap execution.StreamGap
			if err := json.Unmarshal(payload, &gap); err != nil {
				t.Fatal(err)
			}
			if gap.ID != id || gap.RequestedCursor != after || gap.MissingFrom != after+1 || gap.MissingThrough < gap.MissingFrom {
				t.Fatalf("restart replay gap is imprecise: %+v", gap)
			}
			after = gap.MissingThrough
		case "terminal":
			var state execution.StreamState
			if err := json.Unmarshal(payload, &state); err != nil {
				t.Fatal(err)
			}
			if state.ID != id || state.Status != execution.StateSucceeded || state.LatestCursor != after || state.OutputUnavailable {
				t.Fatalf("restart terminal not reconciled with retained output: %+v after=%d", state, after)
			}
			terminal = true
		case "error":
			t.Fatalf("restart replay failed: %s", payload)
		}
	}
	if scanner.Err() != nil || !terminal {
		t.Fatalf("restart replay incomplete: %v", scanner.Err())
	}
}

// Verify a bounded seed without retaining its payload or printing it in CI.
func readQuotaSeedE2E(t *testing.T, parent context.Context, baseURL, token, id string, allowResume bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	var cursor uint64
	total := 0
	resumes := 0
	read := func() bool {
		response := executionStreamResponseE2E(t, ctx, baseURL, token, id, cursor)
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 64<<10), 256<<10)
		kind := ""
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				kind = strings.TrimPrefix(line, "event: ")
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := []byte(strings.TrimPrefix(line, "data: "))
			switch kind {
			case "gap", "terminal":
				t.Fatalf("quota seed was not fully retained and active: %s (resumes=%d)", kind, resumes)
			case "error":
				var failure execution.StreamError
				if err := json.Unmarshal(payload, &failure); err != nil {
					t.Fatalf("decode quota seed stream error (resumes=%d): %v", resumes, err)
				}
				if !allowResume || !failure.Retryable || failure.ID != id {
					t.Fatalf("quota seed stream failed: code=%s retryable=%t execution=%s resumes=%d", failure.Code, failure.Retryable, failure.ID, resumes)
				}
				// A detached reader can replay retained output from its last verified cursor.
				return false
			case "output":
				var event execution.Event
				if err := json.Unmarshal(payload, &event); err != nil {
					t.Fatalf("decode quota seed output (resumes=%d): %v", resumes, err)
				}
				data, err := base64.StdEncoding.DecodeString(event.Data)
				if err != nil || event.Sequence != cursor+1 || bytes.Count(data, []byte{'q'}) != len(data) {
					t.Fatalf("quota seed changed: cursor=%d expected=%d decode=%v resumes=%d", event.Sequence, cursor+1, err, resumes)
				}
				cursor = event.Sequence
				total += len(data)
				if total > 3<<20 {
					t.Fatalf("quota seed exceeded its deterministic bound: bytes=%d resumes=%d", total, resumes)
				}
				if total == 3<<20 {
					return true
				}
			}
		}
		t.Fatalf("quota seed incomplete: bytes=%d resumes=%d error=%v", total, resumes, scanner.Err())
		return false
	}
	for !read() {
		if err := ctx.Err(); err != nil {
			t.Fatalf("quota seed incomplete: bytes=%d resumes=%d error=%v", total, resumes, err)
		}
		resumes++
		t.Logf("quota seed stream resuming: cursor=%d resumes=%d", cursor, resumes)
	}
}
