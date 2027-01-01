package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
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

const (
	configRetryDelay    = 5 * time.Second
	botWriteInterval    = time.Second / 30
	rediscoveryInterval = time.Minute
)

var (
	ErrInvalidSettings = errors.New("invalid Telegram settings")
	ErrVerification    = errors.New("could not verify the Telegram bot")
	ErrWebhook         = errors.New("the Telegram bot is configured for a webhook")
	ErrNotConfigured   = errors.New("configure the Telegram bot first")
	ErrAlreadyBound    = errors.New("a Telegram owner is already bound to this bot")
	ErrNotPolling      = errors.New("the bot is not yet receiving Telegram updates")
	ErrNoLink          = errors.New("chat has no Telegram conversation")
)

type Link struct {
	OwnerID        string `bson:"owner_id"`
	BotID          int64  `bson:"bot_id"`
	ChatID         int64  `bson:"chat_id"`
	ConversationID string `bson:"conversation_id"`
}

type Links interface {
	TelegramLinks(context.Context, string, int64) ([]Link, error)
	TelegramLink(context.Context, string, int64, int64) (Link, error)
	InsertTelegramConnectedLink(context.Context, Link, uint64) (string, error)
	MoveTelegramLink(context.Context, Link, string, int64) error
	TelegramMigrationSource(context.Context, Link, string) (int64, error)
	TelegramCheckpoint(context.Context, Link) (delivery.Checkpoint, error)
	AdvanceTelegramCheckpoint(context.Context, Link, delivery.Checkpoint, uint64) (bool, error)
	TelegramStatusMessage(context.Context, Link, string) (int64, error)
	SaveTelegramStatusMessage(context.Context, Link, string, int64) error
	ClearTelegramStatusMessage(context.Context, Link, string, int64) error
	DeleteTelegramLink(context.Context, Link, string) error
}

// LinkedConversations identifies rooms for the current verified owner
// binding. Only the IDs of conversations may leave the adapter.
func (s *Service) LinkedConversations(ctx context.Context, ownerID string) (map[string]bool, error) {
	s.mu.Lock()
	w := s.worker
	if w == nil || w.owner != ownerID || w.ctx.Err() != nil || w.bound.Load() <= 0 {
		s.mu.Unlock()
		if s.deps.Credentials == nil {
			return nil, nil
		}
		config, _, err := s.config(ctx, ownerID)
		if err != nil {
			return nil, err
		}
		if config.BotID != 0 {
			return nil, chatintegrations.ErrConversationLinksUnavailable
		}
		return nil, nil
	}
	bot, user := w.config.BotID, w.bound.Load()
	s.mu.Unlock()
	links, err := s.deps.Links.TelegramLinks(ctx, ownerID, bot)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker != w || w.ctx.Err() != nil || w.bound.Load() != user {
		return nil, chatintegrations.ErrConversationLinksUnavailable
	}
	result := make(map[string]bool, len(links))
	for _, link := range links {
		if link.OwnerID == ownerID && link.BotID == bot && link.ChatID != 0 && link.ConversationID != "" {
			result[link.ConversationID] = true
		}
	}
	return result, nil
}

type Conversations interface {
	delivery.Source
	Create(context.Context, conversation.CreateRequest) (conversation.Conversation, error)
	RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error)
	ChangeParticipantSelection(context.Context, conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error)
	ChangeMessenger(context.Context, string, string, session.MessengerMode, session.MessengerMode) (conversation.MessengerChangeResult, error)
	SendMessage(context.Context, conversation.SendRequest) (conversation.Message, error)
	Message(context.Context, string, string, string) (conversation.Message, error)
	RequestOperation(context.Context, conversation.OperationRequestInput) (conversation.Operation, error)
}

type Closer = chatintegrations.HeadlessCloser

type Profiles interface {
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
}

type Repositories interface {
	session.RecentRepositoryCatalog
	List(context.Context, string, string, int, int) (repositories.Page, error)
}

type Sandboxes interface {
	Get(context.Context, string, string) (session.Record, error)
}

type CloseOperations = chatintegrations.CloseOperations

type Dependencies struct {
	Connections       *chatintegrations.RoomConnections
	Credentials       *credentials.Service
	Presentation      installation.ChatPresentationStore
	Links             Links
	Conversations     Conversations
	Attachments       Attachments
	Exports           Exports
	Closer            Closer
	CloseOps          CloseOperations
	Profiles          Profiles
	Sandboxes         Sandboxes
	Repositories      Repositories
	RepositoryHistory session.RecentRepositoryStore
	Integrations      func(context.Context, string) (integrations.Status, error)
	Changed           func(string)
	Logger            *slog.Logger
	HTTPTransport     http.RoundTripper
	// Voice transcribes voice messages with the owner's OpenAI connection.
	// Nil keeps them as file attachments.
	Voice VoiceTranscription

	ConversationChanged func(ownerID, sessionID string)

	// SettingsChanged hears that the settings page shows something else: the
	// presentation, or a state the bot observed. It may come often. A saved
	// credential is told of by its service.
	SettingsChanged func()
}

type Service struct {
	deps           Dependencies
	codes          chatintegrations.Codes
	bindingReplies bindingReplies
	newClient      func(string) client
	changed        chan struct{}
	fileSlots      chan struct{}
	accessEpisodes sync.Map // exact link-generation access episodes across worker replacements
	commandPosts   chatintegrations.CommandPostReceipts

	mu          sync.Mutex // protects the saved binding and the active worker
	worker      *worker
	pollProblem PollReason
}

func New(deps Dependencies) *Service {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	transport := transportWithProxyTrace(deps.HTTPTransport)
	return &Service{
		deps: deps,
		newClient: func(token string) client {
			api := newClient(token)
			api.http.Transport = transport
			return api
		},
		changed:   make(chan struct{}, 1),
		fileSlots: make(chan struct{}, maxFileDeliveries),
	}
}

type Settings struct {
	BotID                    string                         `json:"bot_id"`
	BotUsername              string                         `json:"bot_username"`
	BoundUserID              string                         `json:"bound_user_id"`
	PrivacyOff               bool                           `json:"privacy_off"`
	StatusCardMode           credentials.ChannelHeaderMode  `json:"status_card_mode"`
	StatusCardPinUnavailable bool                           `json:"status_card_pin_unavailable,omitempty"`
	Polling                  bool                           `json:"polling"`
	TokenLastUsedAt          *time.Time                     `json:"token_last_used_at,omitempty"`
	PollProblem              string                         `json:"poll_problem,omitempty"`
	PollReason               PollReason                     `json:"-"`
	BindingCodeExpiresAt     *time.Time                     `json:"binding_code_expires_at,omitempty"`
	Presentation             *installation.ChatPresentation `json:"presentation,omitempty"`
}

func idString(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func instance(botID int64) chatintegrations.Instance {
	return chatintegrations.Instance{Provider: credentials.TelegramKind, ID: idString(botID)}
}

// activeWorker and settings are called with s.mu held.
func (s *Service) activeWorker(owner string, config credentials.TelegramConfig) *worker {
	w := s.worker
	if w == nil || w.owner != owner || w.config.BotID != config.BotID ||
		w.config.BotToken != config.BotToken || w.ctx.Err() != nil {
		return nil
	}
	return w
}

func (s *Service) settings(owner string, c credentials.TelegramConfig) Settings {
	result := Settings{BotID: idString(c.BotID), BotUsername: c.Username, BoundUserID: idString(c.BoundUserID),
		PrivacyOff: c.PrivacyOff, StatusCardMode: c.StatusCardMode.Effective(),
		PollProblem: s.pollProblem.text(), PollReason: s.pollProblem, BindingCodeExpiresAt: s.codes.PendingUntil(instance(c.BotID))}
	if w := s.activeWorker(owner, c); w != nil {
		prefs := w.outputPresentation()
		result.Presentation = &prefs
		result.Polling = w.ready.Load()
		if result.StatusCardMode != credentials.ChannelHeaderOff {
			w.pinUnavailable.Range(func(_, _ any) bool {
				result.StatusCardPinUnavailable = true
				return false
			})
		}
		if lastUsed := w.lastUsed.Load(); lastUsed != 0 {
			stamp := time.UnixMilli(lastUsed).UTC()
			result.TokenLastUsedAt = &stamp
		}
	}
	return result
}

func (s *Service) config(ctx context.Context, owner string) (credentials.TelegramConfig, credentials.Record, error) {
	raw, record, err := s.deps.Credentials.GetRecord(ctx, owner, credentials.TelegramKind, credentials.TelegramName)
	if errors.Is(err, credentials.ErrNotFound) {
		return credentials.TelegramConfig{}, credentials.Record{}, nil
	}
	if err != nil {
		return credentials.TelegramConfig{}, record, err
	}
	config, err := credentials.ParseTelegramConfig(raw)
	if err == nil && config.BoundUserID != 0 && config.BoundAt == 0 && !record.UpdatedAt.IsZero() {
		// Pre-release bound credentials have no exact binding date. The
		// last saved version supplies a conservative replay boundary.
		config.BoundAt = record.UpdatedAt.Unix()
	}
	return config, record, err
}

func (s *Service) save(ctx context.Context, owner string, config credentials.TelegramConfig) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	_, err = s.deps.Credentials.Put(ctx, owner, credentials.TelegramKind, credentials.TelegramName, raw)
	return err
}

func (s *Service) Settings(ctx context.Context, owner string) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, _, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	prefs, err := s.loadPresentation(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	s.applyPresentation(owner, prefs)
	result := s.settings(owner, config)
	result.Presentation = &prefs
	return result, nil
}

func (s *Service) Configure(ctx context.Context, owner, token string) (Settings, error) {
	return s.ConfigureSettings(ctx, owner, token, "")
}

func (s *Service) ConfigureSettings(ctx context.Context, owner, token string, mode credentials.ChannelHeaderMode) (Settings, error) {
	token = strings.TrimSpace(token)
	if mode != "" && !mode.Valid() {
		return Settings{}, ErrInvalidSettings
	}
	if token == "" && mode.Valid() {
		return s.SetStatusCardMode(ctx, owner, mode, func(context.Context) error { return nil })
	}
	if !credentials.IsTelegramBotToken(token) {
		return Settings{}, ErrInvalidSettings
	}
	bot, err := verifyBot(ctx, s.newClient(token))
	if err != nil {
		return Settings{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, record, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, configureCredentialFailure(ConfigureCredentialsRead, record, err)
	}
	next := credentials.TelegramConfig{BotID: bot.ID, Username: bot.Username, BotToken: token, PrivacyOff: bot.CanReadAllGroupMessages}
	if next.BotID == old.BotID {
		next.BoundUserID = old.BoundUserID
		next.BoundAt = old.BoundAt
		next.WizardMessenger = old.WizardMessenger
		next.StatusCardMode = old.StatusCardMode
	}
	if mode != "" {
		next.StatusCardMode = mode
	}
	if old != next {
		if err := s.save(ctx, owner, next); err != nil {
			s.reload()
			return Settings{}, configureCredentialFailure(ConfigureCredentialsSave, credentials.Record{}, err)
		}
		s.codes.Invalidate(credentials.TelegramKind)
	}
	if old != next || s.worker == nil {
		s.reload()
	}
	if old.BotID != next.BotID && old.BoundUserID > 0 {
		s.newClient(old.BotToken).configureUnlinkedGroups(ctx, nil)
	}
	return s.settings(owner, next), nil
}

// reload must run under mu. Run owns joining the prior worker before it
// starts a new poll, including when only the token for the same bot changed.
func (s *Service) reload() {
	s.setPollProblem("")
	if s.worker != nil {
		s.worker.cancel()
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// Disconnect asks mayWrite right before it removes the configuration.
func (s *Service) Disconnect(ctx context.Context, owner string, mayWrite func(context.Context) error) error {
	s.mu.Lock()
	config, record, err := s.config(ctx, owner)
	if record.ID == "" && err != nil {
		s.mu.Unlock()
		return err
	}
	if refusal := mayWrite(ctx); refusal != nil {
		s.mu.Unlock()
		return refusal
	}
	if record.ID != "" {
		var deleted bool
		deleted, err = s.deps.Credentials.DeleteIfCurrent(ctx, owner, record)
		if err != nil || !deleted {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
			_, current, readErr := s.config(readCtx, owner)
			cancel()
			if readErr != nil || current.ID != "" {
				err = errors.New("could not confirm Telegram disconnection")
			} else {
				err = nil
			}
		}
	}
	prior := s.worker
	s.codes.Invalidate(credentials.TelegramKind)
	s.reload()
	s.mu.Unlock()
	if prior != nil {
		select {
		case <-prior.done:
		case <-ctx.Done():
			if err == nil {
				err = ctx.Err()
			}
		}
	}
	if err == nil && config.BoundUserID > 0 {
		s.mu.Lock()
		current, _, readErr := s.config(ctx, owner)
		if readErr == nil && current.BotID == 0 {
			s.accessEpisodes.Range(func(key, _ any) bool {
				target := key.(linkedRoom)
				if target.link.OwnerID == owner && target.link.BotID == config.BotID {
					s.accessEpisodes.Delete(target)
				}
				return true
			})
			s.clearBoundCommands(ctx, owner, config)
		}
		s.mu.Unlock()
	}
	return err
}

// RetryPolling wakes a stopped poller without changing the saved credential. It
// asks mayWrite right before.
func (s *Service) RetryPolling(ctx context.Context, owner string, mayWrite func(context.Context) error) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, _, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	if config.BotID == 0 {
		return Settings{}, ErrNotConfigured
	}
	if err := mayWrite(ctx); err != nil {
		return Settings{}, err
	}
	if s.pollProblem != "" {
		s.reload()
	}
	return s.settings(owner, config), nil
}

func (s *Service) IssueCode(ctx context.Context, owner string) (chatintegrations.Code, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, _, err := s.config(ctx, owner)
	if err != nil {
		return chatintegrations.Code{}, err
	}
	if config.BotID == 0 {
		return chatintegrations.Code{}, ErrNotConfigured
	}
	if config.BoundUserID != 0 {
		return chatintegrations.Code{}, ErrAlreadyBound
	}
	if w := s.activeWorker(owner, config); w == nil || !w.ready.Load() {
		return chatintegrations.Code{}, ErrNotPolling
	}
	return s.codes.Issue(instance(config.BotID))
}

type worker struct {
	service                 *Service
	config                  credentials.TelegramConfig
	owner                   string
	client                  client
	bound                   atomic.Int64
	boundAfter              atomic.Int64
	ready                   atomic.Bool
	lastUsed                atomic.Int64
	richUnavailable         atomic.Bool
	pollHealth              pollHealth
	startedAt               time.Time
	ctx                     context.Context
	cancel                  context.CancelFunc
	done                    chan struct{}
	tasks                   sync.WaitGroup
	rooms                   sync.Map
	posts                   agentReplyPosts
	wizardMessengerRevision uint64 // guarded by service.mu
	botPacer                *delivery.Pacer
	statusPolicy            statusCardPolicy
	pinUnavailable          sync.Map // exact linkedRoom with a confirmed pin denial
	presentation            atomic.Pointer[installation.ChatPresentation]
}

func (w *worker) launch(task func()) bool {
	if w.ctx.Err() != nil {
		return false
	}
	w.tasks.Go(task)
	return true
}

func (s *Service) Run(ctx context.Context, owner string) {
	for ctx.Err() == nil {
		s.mu.Lock()
		select {
		case <-s.changed:
		default:
		}
		readCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		config, _, err := s.config(readCtx, owner)
		var prefs installation.ChatPresentation
		if err == nil && config.BotID != 0 {
			prefs, err = s.loadPresentation(readCtx, owner)
		}
		cancel()
		if err != nil || config.BotID == 0 {
			s.mu.Unlock()
			var retry <-chan time.Time
			if err != nil {
				s.deps.Logger.Warn("could not load Telegram integration")
				retry = time.After(configRetryDelay)
			}
			select {
			case <-retry:
			case <-s.changed:
			case <-ctx.Done():
			}
			continue
		}
		workerCtx, stop := context.WithCancel(ctx)
		w := &worker{service: s, config: config, owner: owner, client: s.newClient(config.BotToken), ctx: workerCtx,
			cancel: stop, done: make(chan struct{}), startedAt: time.Now().Truncate(time.Second), botPacer: delivery.NewPacer(botWriteInterval, s.deps.Logger)}
		w.presentation.Store(&prefs)
		w.boundAfter.Store(config.BoundAt)
		w.bound.Store(config.BoundUserID)
		s.worker = w
		s.setPollProblem("")
		s.mu.Unlock()

		pollErr := poll(workerCtx, w, func() {
			w.tasks.Go(w.installBoundCommands)
			w.tasks.Go(func() {
				for workerCtx.Err() == nil {
					w.discover()
					if !wait(workerCtx, rediscoveryInterval) {
						return
					}
				}
			})
		}, w.handle)
		stop()
		w.tasks.Wait()
		s.mu.Lock()
		s.worker = nil
		if !errors.Is(pollErr, context.Canceled) && ctx.Err() == nil {
			problem := PollUpdatesRejected
			var refusal apiRefusal
			if errors.As(pollErr, &refusal) && refusal.code == http.StatusConflict {
				problem = PollOtherReceiver
			}
			s.setPollProblem(problem)
			w.logPollStopped(pollErr)
		}
		close(w.done)
		s.mu.Unlock()
		select {
		case <-s.changed:
		case <-ctx.Done():
		}
	}
}

func (w *worker) redeem(m message) (outcome string) {
	scope := instance(w.config.BotID)
	s := w.service
	outcome = "inactive"
	diagnose := s.codes.PendingUntil(scope) != nil
	defer func() {
		if !diagnose {
			return
		}
		s.deps.Logger.Info("Telegram owner binding redemption",
			"event", "telegram_binding_code_redeem", "outcome", outcome)
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker != w || w.ctx.Err() != nil || w.bound.Load() != 0 {
		return
	}
	from := chatintegrations.BindingMessage{
		ID: idString(m.Chat.ID) + ":" + idString(m.ID), UserID: idString(m.From.ID),
		SentAt: time.Unix(m.Date, 0), Precision: time.Second, Direct: true,
	}
	if _, result := s.codes.Check(scope, m.Text, from); result != chatintegrations.BindingAccepted {
		outcome = string(result)
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	defer cancel()
	config, record, err := s.config(ctx, w.owner)
	if err != nil {
		outcome = "credentials_read_failed"
		return
	}
	if config.BotID != w.config.BotID || config.BotToken != w.config.BotToken || config.BoundUserID != 0 {
		outcome = "credentials_changed"
		return
	}
	outcome = "credentials_save_failed"
	config.BoundUserID = m.From.ID
	config.BoundAt = m.Date
	raw, err := json.Marshal(config)
	if err != nil {
		return
	}
	if _, writeOutcome, err := s.deps.Credentials.ReplaceIfCurrent(ctx, w.owner, record, raw); err != nil || writeOutcome != credentials.WriteApplied {
		// Recover storage state if save committed without an acknowledgement.
		s.reload()
		return
	}
	w.boundAfter.Store(m.Date)
	w.bound.Store(m.From.ID)
	outcome = "linked"
	w.tasks.Go(w.installBoundCommands)
	w.tasks.Go(w.discover)
	w.tasks.Go(func() { w.confirmBinding(m) })
	return
}
