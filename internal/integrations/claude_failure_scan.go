package integrations

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// readClaudeFailure returns the newest rejection evidence recorded under any
// projection revision of the current token. Settings saves advance the
// revision, so a turn launched before the save records an older one.
func (s *Service) readClaudeFailure(ctx context.Context, record session.Record, c claudeConnection) (*ClaudeConnectionStatus, error) {
	if !record.IsReadyForWork() || !record.RuntimeReachable || !slices.ContainsFunc(record.Tools, func(tool session.Tool) bool { return tool.Name == "claude" }) {
		return nil, nil
	}
	runner, ok := s.agentRuntime.(appRuntime.ReadOnlyRunner)
	if !ok {
		return nil, nil
	}
	observed, err := runner.RunReadOnly(ctx, record.RuntimeIdentity(), appRuntime.RunRequest{Argv: []string{"/usr/bin/timeout", "--signal=KILL", "2s", "/usr/local/bin/node", "-e", claudeFailureRead, strconv.FormatInt(c.tokenRevision(), 10), strconv.FormatInt(c.Revision, 10)}, WorkingDir: "/tmp", Timeout: 3 * time.Second})
	if err != nil {
		return nil, err
	}
	return parseClaudeFailure(observed.Stdout, c, time.Now()), nil
}

func parseClaudeFailure(output []byte, c claudeConnection, now time.Time) *ClaudeConnectionStatus {
	var failure struct {
		Revision int64  `json:"revision"`
		Time     int64  `json:"time"`
		State    string `json:"state"`
	}
	if len(output) >= 4096 || json.Unmarshal(output, &failure) != nil || !c.sameToken(failure.Revision) || failure.State != "reconnect_required" {
		return nil
	}
	at := time.UnixMilli(failure.Time).UTC()
	if !at.Before(now.Add(time.Minute)) {
		return nil
	}
	return &ClaudeConnectionStatus{State: "reconnect_required", Reason: "provider_authentication_failed", Revision: failure.Revision, CheckedAt: &at}
}

// Bounded, no-follow read of the newest record in [argv[1], argv[2]]. This
// metadata is never a credential or an authorization boundary.
const claudeFailureRead = `const fs=require('fs'),d='/home/sandbox/.pandbox/',lo=Number(process.argv[1]),hi=Number(process.argv[2]);let n=0;try{for(const e of fs.readdirSync(d)){const m=/^claude-auth-failure-([1-9][0-9]{0,15})\.json$/.exec(e),r=m?Number(m[1]):0;if(r>=lo&&r<=hi&&r>n)n=r;}}catch{}if(n)try{const f=fs.openSync(d+'claude-auth-failure-'+n+'.json',fs.constants.O_RDONLY|fs.constants.O_NOFOLLOW|fs.constants.O_NONBLOCK);try{const s=fs.fstatSync(f);if(s.isFile()&&s.size<4096)process.stdout.write(fs.readFileSync(f));}finally{fs.closeSync(f);}}catch{}`
