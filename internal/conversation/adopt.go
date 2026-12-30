package conversation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Adopting a sandbox: a create with SessionID continues
// in an existing headless sandbox instead of creating one, each participant
// starting fresh or resuming the native conversation it names (see the Create section of
// docs/conversation-contract.md).

var (
	// ErrSandboxBusy: the sandbox to adopt is not free (another open
	// conversation, a running agent execution) or not ready for work.
	ErrSandboxBusy = errors.New("sandbox is busy")
	// ErrSandboxCheck: whether the sandbox is free could not be read. It is
	// never taken as free.
	ErrSandboxCheck = errors.New("sandbox state could not be read")
)

// nativeIDPattern is a native conversation ID V1 passes to a CLI: a Claude
// session ID or a Codex thread ID (UUID-like).
var nativeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// executionsPage bounds one page of the sandbox's executions read before
// an adoption.
const executionsPage = 100

// validAdoption checks the shape of an adopting create: the sandbox
// replaces the profile, repository and task fields, and a participant can
// name a native conversation to resume. A create without a sandbox names none.
func validAdoption(request CreateRequest) error {
	natives := []string{request.PrimaryNative}
	if request.Peer != nil {
		natives = append(natives, request.PeerNative)
	} else if request.PeerNative != "" {
		return ErrInvalidInput
	}
	if request.SessionID == "" {
		if slices.ContainsFunc(natives, func(id string) bool { return id != "" }) {
			return ErrInvalidInput
		}
		return nil
	}
	if len(request.SessionID) > idLimit || request.ProfileID != "" || request.ProfileRevision != 0 || request.ReleaseID != "" ||
		request.RepositoryID != "" || request.TaskDescription != "" || request.AgentFullAccess || request.Messenger || request.MessengerScope != "" || request.AskQuestions {
		return ErrInvalidInput
	}
	for _, id := range natives {
		if id != "" && (len(id) > idLimit || !nativeIDPattern.MatchString(id)) {
			return ErrInvalidInput
		}
	}
	// Two participants never resume the same native conversation: two
	// writers of one Claude session or Codex thread are not proven safe.
	if request.Peer != nil && request.PrimaryNative != "" && request.Peer.Kind == request.Primary.Kind && request.PeerNative == request.PrimaryNative {
		return ErrInvalidInput
	}
	return nil
}

// ownedSandbox is the owner's sandbox an adoption names: ErrNotFound for
// another owner's or none, ErrSandboxCheck when it could not be read.
func (s *Service) ownedSandbox(ctx context.Context, request CreateRequest) (session.Record, error) {
	sandbox, err := s.sandboxes.Get(ctx, request.OwnerID, request.SessionID)
	switch {
	case errors.Is(err, session.ErrNotFound):
		return session.Record{}, ErrNotFound
	case err != nil:
		return session.Record{}, fmt.Errorf("%w: %w", ErrSandboxCheck, err)
	}
	return sandbox, nil
}

// adoptable reads whether the owner's sandbox can be adopted: headless,
// ready for work, offering every participant's agent, with no other open
// conversation and no agent execution that still runs or left processes
// running (resource_state retained, stopping or unknown, as read again
// from its runtime). A failed read is ErrSandboxCheck, never taken as free.
// The insert of the conversation is the claim among conversations (one
// open conversation per sandbox, Conversation.OpenSession); the executions
// check is not atomic with POST /v1/executions: the client stops its own
// admission of agent executions first (docs/conversation-contract.md).
func (s *Service) adoptable(ctx context.Context, request CreateRequest, sandbox session.Record) error {
	if !sandbox.IsHeadless() || !sandbox.IsReadyForWork() {
		return ErrSandboxBusy
	}
	for _, spec := range request.specs() {
		agent, _ := agents.Lookup(spec.Kind)
		if !slices.Contains(sandbox.Capabilities, agent.Capability) {
			return ErrInvalidInput // the sandbox has no such agent
		}
	}
	open, err := s.repository.OpenConversationOn(ctx, request.SessionID)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrSandboxCheck, err)
	case open:
		return ErrSandboxBusy
	}
	// Old history rows predate the durable launch index. They still prevent
	// ordinary callers from adopting the same logical agent a second time.
	if !request.ServiceControlled {
		history, err := s.repository.ConversationsOn(ctx, request.OwnerID, request.SessionID)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSandboxCheck, err)
		}
		if len(history) != 0 {
			return ErrSandboxBusy
		}
	}
	cursor, seen := "", map[string]bool{}
	for {
		page, err := s.executions.List(ctx, request.OwnerID, request.SessionID, cursor, executionsPage)
		if err != nil {
			// Also ErrNotFound: the sandbox was found, so its executions
			// were not read.
			return fmt.Errorf("%w: %w", ErrSandboxCheck, err)
		}
		for _, record := range page.Executions {
			if err := s.agentDone(ctx, request.OwnerID, record); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		if seen[page.NextCursor] {
			return fmt.Errorf("%w: the executions list repeated a page", ErrSandboxCheck)
		}
		seen[page.NextCursor], cursor = true, page.NextCursor
	}
}

// agentDone checks one execution of a sandbox to adopt: an agent's that
// runs is ErrSandboxBusy; one that ended with its processes left running
// is read again (the list shows the stored resource_state) and busy while
// they still run. Other executions do not hold the sandbox.
func (s *Service) agentDone(ctx context.Context, ownerID string, record execution.Record) error {
	drained := func(r execution.Record) bool { return r.ResourceState == "" || r.ResourceState == "drained" }
	switch {
	case record.Agent == nil:
		return nil
	case !record.Status.Terminal():
		return ErrSandboxBusy
	case drained(record):
		return nil
	}
	current, err := s.executions.Get(ctx, ownerID, record.ID)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrSandboxCheck, err)
	case !drained(current):
		return ErrSandboxBusy
	}
	return nil
}

// claim is the sandbox an open conversation holds (stored as
// open_session, unique among open conversations); none once it ended.
func (c Conversation) claim() string {
	if c.Status.Terminal() {
		return ""
	}
	return c.SessionID
}
