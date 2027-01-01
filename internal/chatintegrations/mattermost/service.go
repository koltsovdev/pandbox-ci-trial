// Package mattermost connects stock Mattermost to V1's in-process services.
package mattermost

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Link is scoped to the configured server. Replacing a bot's account on
// that server requires a new owner binding, and keeps the channel's room.
type Link struct {
	Instance       string `bson:"instance"`
	ChannelID      string `bson:"channel_id"`
	ConversationID string `bson:"conversation_id"`
}

type Links interface {
	MattermostLinks(context.Context, string) ([]Link, error)
	MattermostConversationLinks(context.Context, string, string) ([]Link, error)
	MattermostLink(context.Context, string, string) (Link, error)
	MattermostLinkGeneration(context.Context, Link) (string, error)
	InsertMattermostLinkAt(context.Context, Link, uint64) error
	InsertMattermostConnectedLink(context.Context, Link, uint64, InputPosition) (string, error)
	MattermostCheckpoint(context.Context, Link) (OutputCheckpoint, error)
	AdvanceMattermostCheckpoint(context.Context, Link, delivery.Checkpoint, uint64, *OutputThreads) (bool, error)
	DeleteMattermostLink(context.Context, Link, string) error
}

var ErrNoLink = errors.New("channel has no Mattermost conversation")

// LinkedConversations identifies rooms for the current verified owner
// binding. Only the IDs of conversations may leave the adapter.
func (s *Service) LinkedConversations(ctx context.Context, ownerID string) (map[string]bool, error) {
	w, user := s.boundChatWorker(ownerID)
	if w == nil {
		if s.deps.Credentials == nil {
			return nil, nil
		}
		config, err := s.config(ctx, ownerID)
		if err != nil {
			return nil, err
		}
		if config.BotID != "" {
			return nil, chatintegrations.ErrConversationLinksUnavailable
		}
		return nil, nil
	}
	links, err := s.deps.Links.MattermostLinks(ctx, w.server)
	if err != nil {
		return nil, err
	}
	if !w.authorized(user) {
		return nil, chatintegrations.ErrConversationLinksUnavailable
	}
	result := make(map[string]bool, len(links))
	for _, link := range links {
		if link.Instance == w.server && link.ChannelID != "" && link.ConversationID != "" {
			result[link.ConversationID] = true
		}
	}
	return result, nil
}

type Conversations interface {
	Create(context.Context, conversation.CreateRequest) (conversation.Conversation, error)
	RetireMattermostOrigin(context.Context, string, string, conversation.MattermostOrigin) error
	ChatFileDeliveryOpen(ctx context.Context, ownerID, id string) (bool, error)
	Get(context.Context, string, string) (conversation.Conversation, error)
	RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error)
	ChangeParticipantSelection(context.Context, conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error)
	ChangeMessenger(context.Context, string, string, session.MessengerMode, session.MessengerMode) (conversation.MessengerChangeResult, error)
	SendMessage(context.Context, conversation.SendRequest) (conversation.Message, error)
	Message(context.Context, string, string, string) (conversation.Message, error)
	RequestOperation(context.Context, conversation.OperationRequestInput) (conversation.Operation, error)
	Events(context.Context, string, string, uint64, int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error)
	ReleaseWaiter(string, <-chan struct{})
}

type Closer = chatintegrations.AuthorizedHeadlessCloser

type CloseOperations = chatintegrations.CloseOperations

type Profiles interface {
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
}

type Repositories interface {
	List(context.Context, string, string, int, int) (repositories.Page, error)
	Get(context.Context, string, string) (repositories.Repository, error)
}

type Sandboxes interface {
	Get(context.Context, string, string) (session.Record, error)
}

type AttachmentUploader interface {
	UploadFile(context.Context, string, string, string, []byte) (string, error)
}

type ExportReader interface {
	ReadChatFileExport(context.Context, string, conversation.FileExportRef, int64) ([]byte, error)
}

type Dependencies struct {
	Connections       *chatintegrations.RoomConnections
	Credentials       *credentials.Service
	Presentation      installation.ChatPresentationStore
	Links             Links
	Conversations     Conversations
	Attachments       AttachmentUploader
	Exports           ExportReader
	Sandboxes         Sandboxes
	Closer            Closer
	CloseOps          CloseOperations
	Profiles          Profiles
	Repositories      Repositories
	RepositoryHistory session.RecentRepositoryStore
	Integrations      func(context.Context, string) (integrations.Status, error)
	IconVersion       func(string, string) string
	Logger            *slog.Logger
	PublicOrigin      string
	Changed           func(string)

	ConversationChanged func(ownerID, sessionID string)

	// SettingsChanged hears that the settings page shows something else: the
	// presentation, or a state the bot observed. It may come often. A saved
	// credential is told of by its service.
	SettingsChanged func()
}

type Service struct {
	deps             Dependencies
	detectedURL      string
	codes            chatintegrations.Codes
	changed          chan struct{}
	fileDeliveries   chan struct{}
	outputRecoveries sync.Map // Link -> *outputRecovery, shared by successive workers
	partnerPosts     sync.Map // Link -> *partnerPostBindings, shared by successive workers
	commandPosts     chatintegrations.CommandPostReceipts

	// Configuration reads for activation, writes and code issuance serialize
	// independently of the checks on live posts and buttons.
	configMu         sync.Mutex
	mu               sync.Mutex
	worker           *worker
	verifiedIdentity verifiedIdentity
}

func New(deps Dependencies) *Service {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	detected, _ := baseURL(deps.PublicOrigin)
	return &Service{deps: deps, detectedURL: detected, changed: make(chan struct{}, 1), fileDeliveries: make(chan struct{}, maxConcurrentFileDeliveries)}
}

type worker struct {
	service        *Service
	ctx            context.Context
	cancel         context.CancelFunc
	client         client
	lastUsed       atomic.Int64
	outputPacer    *delivery.Pacer
	owner          string
	config         credentials.MattermostConfig // immutable for the worker
	channelHeader  channelHeaderSetting
	presentation   atomic.Pointer[installation.ChatPresentation]
	bound          chatintegrations.Binding // under service.mu
	identityFlags  *identityFlags           // under service.mu
	identityResult IdentitySupport          // under service.mu
	scope          chatintegrations.Instance
	server         string
	signKey        [32]byte
	chans          sync.Map // channel ID to *room
	discovery      sync.Mutex
	bindingInbox   chan post

	wizardMessengerRevision uint64 // under service.configMu

	tasksMu sync.Mutex
	stopped bool
	tasks   sync.WaitGroup
}

type room struct {
	mu                sync.Mutex
	id                string
	postID            string
	commandRoot       string
	commandGeneration string
	closeOperation    string
	interaction       *interaction
	wizard            *wizardCard
	output            delivery.RoomOutput[threadRoutes]
	outputRecovery    atomic.Pointer[outputRecovery]
	presence          *linkedRoomPresence
	writtenHeader     atomic.Pointer[writtenChannelHeader]
	ccWarnings        *ccSessionWarnings
	inboxOnce         sync.Once
	inbox             chan post
	inboxFull         atomic.Bool
	inputFailure      inputCatchupFailure // only the inbox reader uses this field
	priorityTasks     sync.Map            // source post ID to completion channel
}

func (s *Service) Run(ctx context.Context, owner string) {
	for ctx.Err() == nil {
		s.configMu.Lock()
		// Read after draining so a configuration saved during shutdown is
		// picked up immediately and cannot restart the worker twice.
		select {
		case <-s.changed:
		default:
		}
		readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
		config, err := s.config(readCtx, owner)
		var prefs installation.ChatPresentation
		if err == nil && config.BotID != "" {
			prefs, err = s.loadPresentation(readCtx, owner)
		}
		cancelRead()
		var current *worker
		if err == nil && config.BotID != "" {
			workerCtx, cancel := context.WithCancel(ctx)
			scope := instance(config)
			current = &worker{service: s, ctx: workerCtx, cancel: cancel, owner: owner, config: config,
				client: newClient(config.ServerURL, config.BotToken), scope: scope,
				outputPacer: delivery.NewPacer(mattermostPostInterval, s.deps.Logger),
				server:      linkScope(config.ServerURL), bound: chatintegrations.Binding{Instance: scope, UserID: config.BoundUserID}}
			current.presentation.Store(&prefs)
			if _, err = rand.Read(current.signKey[:]); err != nil {
				cancel()
				current = nil
			}
		}
		s.mu.Lock()
		s.worker = current
		s.mu.Unlock()
		s.configMu.Unlock()
		if current != nil {
			current.run()
			continue
		}
		if err != nil {
			s.deps.Logger.Warn("could not load Mattermost integration")
			select {
			case <-time.After(5 * time.Second):
			case <-s.changed:
			case <-ctx.Done():
			}
			continue
		}
		select {
		case <-s.changed:
		case <-ctx.Done():
		}
	}
}

func (w *worker) launch(task func()) bool {
	w.tasksMu.Lock()
	defer w.tasksMu.Unlock()
	if w.stopped || w.ctx.Err() != nil {
		return false
	}
	w.tasks.Add(1)
	go func() {
		defer w.tasks.Done()
		task()
	}()
	return true
}

func (w *worker) run() {
	defer func() {
		w.tasksMu.Lock()
		w.stopped = true
		w.tasksMu.Unlock()
		w.tasks.Wait()
	}()
	w.bindingInbox = make(chan post, roomInboxSize)
	w.launch(w.readBindingInbox)
	w.launch(func() {
		for w.ctx.Err() == nil {
			w.discover()
			if !wait(w.ctx, time.Minute) {
				return
			}
		}
	})
	for w.ctx.Err() == nil {
		if connectedFor, err := w.runSocket(); err != nil && w.ctx.Err() == nil {
			w.service.deps.Logger.Warn("Mattermost WebSocket disconnected",
				"reason", socketDisconnectReason(err), "connection_seconds", connectedFor.Seconds())
		}
		select {
		case <-w.ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
}

func (w *worker) boundUser() string {
	w.service.mu.Lock()
	defer w.service.mu.Unlock()
	if w.ctx.Err() != nil || w.service.worker != w {
		return ""
	}
	return w.bound.UserID
}

func (w *worker) authorized(userID string) bool {
	return w.authorizedDelivery(w.ctx, userID)
}

func (w *worker) authorizedDelivery(ctx context.Context, userID string) bool {
	w.service.mu.Lock()
	defer w.service.mu.Unlock()
	return (w.ctx.Err() == nil || delivery.FinishingAcceptedOutput(ctx, w.ctx)) &&
		w.service.worker == w && w.bound.Matches(w.scope, userID)
}

func (w *worker) room(channelID string) *room {
	if value, ok := w.chans.Load(channelID); ok {
		return value.(*room)
	}
	value, _ := w.chans.LoadOrStore(channelID, &room{id: channelID})
	return value.(*room)
}

func (w *worker) redeem(p post) {
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	ch, err := w.client.channel(ctx, p.ChannelID)
	direct := ordinaryPost(p) && len(p.FileIDs) == 0 && err == nil && ch.Type == "D" &&
		w.client.directBetween(ctx, p.ChannelID, w.config.BotID, p.UserID)
	s := w.service
	s.configMu.Lock()
	s.mu.Lock()
	validWorker := s.worker == w && w.bound.UserID == "" && w.ctx.Err() == nil
	s.mu.Unlock()
	if !validWorker {
		s.configMu.Unlock()
		return
	}
	binding, result := s.codes.Check(w.scope, p.Message, chatintegrations.BindingMessage{
		ID: p.ID, UserID: p.UserID, SentAt: time.UnixMilli(p.CreateAt), Precision: time.Millisecond, Direct: direct,
	})
	if result != chatintegrations.BindingAccepted {
		s.configMu.Unlock()
		return
	}
	config, err := s.config(ctx, w.owner)
	if err == nil {
		if !sameBotConfiguration(w.config, config) || config.BoundUserID != "" {
			err = ErrInvalidSavedSettings
		} else {
			config.BoundUserID = binding.UserID
			err = s.save(ctx, w.owner, config)
		}
	}
	if err == nil {
		s.mu.Lock()
		w.bound = binding
		s.mu.Unlock()
	}
	s.configMu.Unlock()
	if err != nil {
		w.say(w.ctx, p.ChannelID, "Pandbox could not confirm the binding. Check the Mattermost settings in Pandbox.")
		// The write may have reached storage. Reload the current binding
		// without reusing the code or sending any Mattermost posts again.
		w.cancel()
		return
	}
	w.say(ctx, p.ChannelID, "Your Mattermost account is now connected to Pandbox.")
	w.launch(w.discover)
}

func (w *worker) link(ctx context.Context, r *room) (Link, error) {
	return w.service.deps.Links.MattermostLink(ctx, w.server, r.id)
}

func (w *worker) key(action, id string) string {
	return "mattermost:" + w.scope.ID + ":" + action + ":" + id
}

func (w *worker) say(ctx context.Context, channelID, message string) {
	if _, err := w.client.createPost(ctx, post{ChannelID: channelID, Message: message}); err != nil && ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not post Mattermost message")
	}
}

func roomChannel(ch channel) bool { return ch.Type == "O" || ch.Type == "P" }

var (
	errRoomAccessDenied      = errors.New("room access denied")
	errRoomAccessUnconfirmed = errors.New("room access could not be confirmed")
)

type roomMembershipError struct{ error }

func (e roomMembershipError) Unwrap() error { return e.error }

func (w *worker) roomMembership(ctx context.Context, channelID, owner string) (bool, error) {
	if owner == "" || channelID == "" {
		return false, nil
	}
	ch, err := w.client.channel(ctx, channelID)
	if err != nil || !roomChannel(ch) {
		return false, err
	}
	for _, userID := range []string{w.config.BotID, owner} {
		if err := w.client.member(ctx, channelID, userID); err != nil {
			return false, roomMembershipError{err}
		}
	}
	return w.authorizedDelivery(ctx, owner), nil
}

// Caller holds the room lock. Reject new input when access cannot be proved.
// The output reader keeps its cursor and retries independently.
func (w *worker) checkRoomAccess(ctx context.Context, r *room) error {
	allowed, err := w.roomMembership(ctx, r.id, w.boundUser())
	if allowed {
		return nil
	}
	if !accessUnconfirmed(err) {
		r.stopPresence()
		r.clearControls()
		return errRoomAccessDenied
	}
	return errRoomAccessUnconfirmed
}

func accessUnconfirmed(err error) bool {
	return err != nil && !errors.Is(err, statusError(http.StatusNotFound)) &&
		!errors.Is(err, statusError(http.StatusForbidden)) && !errors.Is(err, statusError(http.StatusUnauthorized))
}

func (w *worker) discover() {
	if !w.discovery.TryLock() {
		return
	}
	defer w.discovery.Unlock()
	owner := w.boundUser()
	if owner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
	links, err := w.service.deps.Links.MattermostLinks(ctx, w.server)
	cancel()
	if err == nil {
		// Check linked channels even if the bot can no longer list them.
		for _, link := range links {
			w.resumeLinkedRoom(link.ChannelID)
		}
	} else if w.ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not list Mattermost room links")
	}
	ctx, cancel = context.WithTimeout(w.ctx, 20*time.Second)
	defer cancel()
	w.recoverCreatedRooms(ctx)
}

func (w *worker) resumeLinkedRoom(channelID string) {
	if channelID == "" || w.boundUser() == "" {
		return
	}
	r := w.room(channelID)
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
	defer cancel()
	link, err := w.link(ctx, r)
	if err != nil {
		if errors.Is(err, ErrNoLink) {
			r.stopPresence()
			r.output.Stop()
			w.clearOutputRecovery(r)
		}
		return
	}
	w.wakeInput(r, link)
	if w.resumeReader(ctx, r, link) == nil {
		w.retireFinishedRoom(ctx, r, link)
	}
}
