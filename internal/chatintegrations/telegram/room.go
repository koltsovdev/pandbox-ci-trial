package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	privateWriteInterval = time.Second
	groupWriteInterval   = 3 * time.Second
	roomActionTimeout    = 30 * time.Second
	roomInboxCapacity    = 32
)

type room struct {
	mu              sync.Mutex
	id              int64
	pacer           *delivery.Pacer
	menu            *menu
	form            controlView
	closing         closeView
	deliveryDelay   atomic.Pointer[outputDelay]
	priority        sync.Map
	wizard          *wizardView
	wizardCard      *wizardCard
	wizardBlocked   string
	wizardBlockedID string
	newHintSent     bool
	output          delivery.RoomOutput[deliveryMarks]
	freshGeneration string // confirmed by this worker's link insertion, under mu
	presence        *roomPresence
	inboxOnce       sync.Once
	inbox           chan roomUpdate
	queuedMu        sync.Mutex
	queuedText      map[int64]queuedText
	inputRetryAt    time.Time
	migrationNotice string
	migrationTo     atomic.Int64

	// Only the room's current output reader uses these. RoomOutput joins a
	// reader before replacing it, so a resumed reader can reuse exact IDs.
	plans    planHistory
	activity activityHistory
}

type choice struct {
	label string
	run   func(context.Context, string)
}

type menu struct {
	messageID  int64
	threadID   int64
	link       Link
	generation string
	choices    map[string]choice
	wizard     bool
	expires    time.Time
}

func (w *worker) room(id int64) *room {
	if value, ok := w.rooms.Load(id); ok {
		return value.(*room)
	}
	interval := privateWriteInterval
	if id < 0 {
		interval = groupWriteInterval
	}
	value, _ := w.rooms.LoadOrStore(id, &room{id: id, pacer: delivery.NewPacer(interval, w.service.deps.Logger)})
	return value.(*room)
}

func (w *worker) send(ctx context.Context, r *room, request sendMessage, authorize func(context.Context) error) error {
	return w.write(ctx, r, authorize, func(ctx context.Context) error {
		_, err := w.client.send(ctx, request)
		return err
	})
}

func (w *worker) write(ctx context.Context, r *room, authorize, send func(context.Context) error) error {
	err := r.pacer.Write(ctx, func(context.Context) error { return nil }, func(ctx context.Context) error {
		return w.botPacer.Attempt(ctx, authorize, send)
	})
	return w.observeChatMigration(r.id, err)
}

func (w *worker) say(ctx context.Context, r *room, text string) {
	for _, part := range splitText(text, textLimit) {
		if err := w.send(ctx, r, sendMessage{ChatID: r.id, Text: part}, func(ctx context.Context) error {
			return w.access(ctx, r.id, w.bound.Load())
		}); err != nil {
			return
		}
	}
}

func (w *worker) link(ctx context.Context, r *room) (Link, error) {
	link, err := w.service.deps.Links.TelegramLink(ctx, w.owner, w.config.BotID, r.id)
	if errors.Is(err, ErrNoLink) {
		return Link{}, nil
	}
	return link, err
}

func (w *worker) guard(ctx context.Context, r *room, expected Link, generation string) error {
	if expected != (Link{}) {
		return w.authorize(ctx, expected, generation)
	}
	if err := w.access(ctx, r.id, w.bound.Load()); err != nil {
		return err
	}
	current, err := w.link(ctx, r)
	if err == nil && current != expected {
		return delivery.ErrLinkChanged
	}
	return err
}

func (w *worker) show(ctx context.Context, r *room, link Link, text string, choices ...choice) {
	rows := make([][]choice, 0, len(choices))
	for _, item := range choices {
		rows = append(rows, []choice{item})
	}
	w.showRows(ctx, r, link, text, rows)
}

func (w *worker) showRows(ctx context.Context, r *room, link Link, text string, rows [][]choice) {
	var generation string
	if link != (Link{}) {
		cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
		if err != nil {
			if r.wizardCard == nil {
				w.say(ctx, r, "Pandbox could not load the room controls. Send status to try again.")
			}
			return
		}
		generation = cp.Generation
	}
	next, keyboard := newMenu(link, generation, rows)
	if link != (Link{}) && r.wizardCard != nil {
		if w.publishWizard(ctx, r, text, next, keyboard) {
			r.stopWizardObserver()
			r.wizardCard, r.wizard = nil, nil
			r.wizardBlocked, r.wizardBlockedID = "", ""
		}
		return
	}
	var posted message
	err := w.write(ctx, r, func(ctx context.Context) error {
		return w.guard(ctx, r, link, generation)
	}, func(ctx context.Context) error {
		var err error
		posted, err = w.client.send(ctx, sendMessage{ChatID: r.id, Text: text, Keyboard: keyboard})
		return err
	})
	if err == nil {
		next.messageID, next.threadID = posted.ID, posted.ThreadID
		r.menu = next
	}
}

func newMenu(link Link, generation string, rows [][]choice) (*menu, *inlineKeyboard) {
	next := &menu{link: link, generation: generation, choices: make(map[string]choice)}
	keyboard := &inlineKeyboard{Buttons: make([][]inlineButton, 0, len(rows))}
	for _, row := range rows {
		buttons := make([]inlineButton, 0, len(row))
		for _, item := range row {
			key := rand.Text()
			next.choices[key] = item
			buttons = append(buttons, inlineButton{Text: item.label, Data: key})
		}
		keyboard.Buttons = append(keyboard.Buttons, buttons)
	}
	return next, keyboard
}

func (w *worker) handle(event update) {
	if w.ctx.Err() != nil {
		return
	}
	switch {
	case event.Message != nil:
		m := *event.Message
		if w.handleMigrationMessage(m, event.settled) {
			return
		}
		if w.acceptMessage(m) {
			r := w.room(m.Chat.ID)
			if command := parseRoomCommand(m, w.config.Username); command.kind == "cancel" && m.MediaGroup == "" {
				w.startCancel(r, m, command, event.settled)
				return
			}
			w.enqueueUpdate(r, roomUpdate{message: &m, settled: event.settled})
			return
		}
	case event.EditedMessage != nil:
		w.editQueuedMessage(*event.EditedMessage)
	case event.Callback != nil:
		query := *event.Callback
		if w.acceptCallback(query) && w.launch(func() {
			w.handleCallback(query)
			w.settleRoomUpdate(roomUpdate{settled: event.settled})
		}) {
			return
		}
	case event.MyChatMember != nil:
		change := event.MyChatMember
		if change.Chat.group() && change.NewChatMember.User.ID == w.config.BotID && w.afterBinding(change.Date) {
			if value, exists := w.rooms.Load(change.Chat.ID); exists {
				r := value.(*room)
				w.enqueueUpdate(r, roomUpdate{settled: event.settled, action: func() {
					r.mu.Lock()
					if p := r.presence; p != nil {
						select {
						case p.pinChanges <- struct{}{}:
						default:
						}
					}
					r.mu.Unlock()
					w.checkLinkedChat(change.Chat.ID)
				}})
				return
			}
		}
	}
	if event.settled != nil {
		event.settled()
	}
}

// The one poller establishes update order. Independent queues keep a slow
// write or Retry-After in one chat from delaying input in other chats.
func (w *worker) enqueueUpdate(r *room, item roomUpdate) {
	r.inboxOnce.Do(func() {
		// One chat can receive the entire unacknowledged poll window.
		// Reserve another slot for its internally scheduled migration.
		r.inbox = make(chan roomUpdate, updateBatchSize+1)
		w.tasks.Go(func() { w.readInbox(r) })
	})
	if item.message != nil && !r.trackQueuedMessage(*item.message) {
		w.settleRoomUpdate(item)
		return
	}
	select {
	case r.inbox <- item:
	default:
		if item.message != nil {
			r.claimQueuedMessage(*item.message)
		}
		// The poll window and the single migration per source chat bound
		// admission. Keep anything outside that budget unacknowledged.
		w.service.deps.Logger.Error("Telegram room exceeded the poll window")
	}
}

func (w *worker) afterBinding(date int64) bool {
	fence := w.boundAfter.Load()
	return fence == 0 || date > fence
}

func (w *worker) acceptMessage(m message) bool {
	if m.Chat.Type == chatPrivate && w.bound.Load() == 0 {
		w.handlePrivateBinding(m)
		return false
	}
	if m.ID <= 0 {
		return false
	}
	if command, bare := startCommand(m.Text, w.config.Username); command &&
		(!bare || m.Chat.Type != chatPrivate || m.ReplyTo != nil || m.IsTopic) {
		return false
	}
	if m.Chat.group() && w.bound.Load() == 0 {
		// An exposed code is spent even if an anonymous administrator posted it.
		value := m.Text
		if value == "" {
			value = m.Caption
		}
		w.discardExposedCode(value, m.Date)
	}
	if m.From == nil || m.From.ID <= 0 || m.From.IsBot || !supportedChat(m.Chat, m.From.ID) {
		return false
	}
	return m.SenderChat == nil && m.From.ID == w.bound.Load() && w.afterBinding(m.Date) && w.ctx.Err() == nil &&
		(strings.TrimSpace(m.Text) != "" || m.hasFile() || m.MediaGroup != "")
}

// handleMessage returns an error only when the room inbox needs to decide
// whether to retry or report a refusal.
func (w *worker) handleMessage(m message, input *roomInput, albumItems ...message) error {
	if w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	if m.From == nil || m.From.ID != w.bound.Load() || !w.afterBinding(m.Date) {
		return nil
	}
	r := w.room(m.Chat.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := w.inputContext(input, 0)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.pendingChatMigration(r.id); err != nil {
		return err
	}
	if input.link != (Link{}) {
		return w.deliverInput(ctx, r, input, m, albumItems)
	}

	link, err := w.link(ctx, r)
	if err != nil {
		return err
	}
	if command, _ := startCommand(m.Text, w.config.Username); command {
		if link == (Link{}) && m.Chat.Type == chatPrivate {
			w.home(ctx, r, link)
		}
		return nil
	}
	if len(albumItems) != 0 && !validAttachmentSources(m, albumItems, w.bound.Load()) {
		return errAttachmentSource
	}
	commandMessage := albumCommandMessage(m, albumItems)
	command := parseRoomCommand(commandMessage, w.config.Username)
	if command.kind == "" && !command.ignore && commandMessage.ExternalReply == nil && len(albumItems) != 0 {
		for _, part := range append([]message{m}, albumItems...) {
			switch parsed := parseRoomCommand(part, w.config.Username); {
			case parsed.ignore:
				return nil
			case parsed.kind != "":
				// Multiple captions do not prove the album is a single command.
				command = roomCommand{kind: "refuse"}
			}
		}
	}
	if command.ignore {
		return nil
	}
	if command.sandbox != "" {
		handled, err := w.namedConnect(ctx, r, link, commandMessage, command)
		if handled || err != nil {
			return err
		}
		command = roomCommand{} // An unmatched bare name is ordinary input.
	}
	if link == (Link{}) {
		if command.kind == "new" {
			if err := w.checkAccess(ctx, r, link); err != nil {
				return err
			}
			w.openWizard(ctx, r)
		} else if command.kind == "connect" && w.service.deps.Connections != nil {
			w.openConnect(ctx, r, m.From.ID)
		} else if command.kind == "disconnect" && w.service.deps.Connections != nil {
			w.say(ctx, r, "This chat is not connected. Send /connect to choose a session.")
		} else if m.Chat.Type == chatPrivate {
			w.home(ctx, r, link)
		}
		return nil
	}
	if command.kind != "" {
		if err := w.checkAccess(ctx, r, link); err != nil {
			if command.kind == "close" {
				w.retryCommandPrivately(ctx, m, "/close")
				return nil
			}
			return err
		}
	}

	if command.kind == "cancel" {
		if target, ok := w.commandLink(ctx, r, link, commandMessage, true); ok {
			if role, ok := w.commandRole(ctx, r, target, commandMessage, command); ok {
				if current, ok := w.getRoom(ctx, r, link); ok {
					w.cancelCommand(ctx, r, target, current, commandMessage, role)
				}
			}
		}
		return nil
	}
	if w.handleCommand(ctx, r, link, commandMessage, command) {
		return nil
	}
	input.link = link
	return w.deliverInput(ctx, r, input, m, albumItems)
}

func (w *worker) deliverInput(ctx context.Context, r *room, input *roomInput, m message, albumItems []message) error {
	link := input.link
	if input.generation == "" {
		checkpoint, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
		if err != nil {
			return err
		}
		// getUpdates acknowledges one prefix for the whole bot. A message
		// processed by an old worker may reappear after this chat relinks.
		firstDate := m.Date
		for _, item := range albumItems {
			firstDate = min(firstDate, item.Date)
		}
		if !afterRoomLink(firstDate, checkpoint) {
			if firstDate == checkpoint.LinkedAt.Unix() {
				const notice = "This message arrived while the room was being set up and was not sent to the agent. Please send it again."
				w.sayToLink(ctx, r, linkedRoom{link, checkpoint.Generation}, notice)
			}
			return nil
		}
		input.generation = checkpoint.Generation
	}
	if input.request == nil {
		if err := w.followOutput(ctx, r, link); err != nil {
			return err
		}
	}
	return w.sendInput(ctx, r, input, m, albumItems)
}

func supportedChat(c chat, owner int64) bool {
	return (c.Type == chatPrivate && c.ID == owner) || (c.group() && c.ID < 0)
}

func (w *worker) acceptCallback(query callbackQuery) bool {
	m := query.Message
	return w.ctx.Err() == nil && query.From.ID > 0 && query.From.ID == w.bound.Load() && !query.From.IsBot && query.InlineMessageID == "" &&
		m != nil && m.ID > 0 && m.Date > 0 && w.afterBinding(m.Date) && supportedChat(m.Chat, query.From.ID)
}

func (w *worker) handleCallback(query callbackQuery) {
	if !w.acceptCallback(query) {
		return
	}
	m := query.Message
	r := w.room(m.Chat.ID)
	ctx, cancel := context.WithTimeout(w.ctx, roomActionTimeout)
	defer cancel()
	if !r.mu.TryLock() {
		_ = w.client.answerCallback(ctx, query.ID, "Pandbox is processing an action in this channel. Please try again.")
		return
	}
	defer r.mu.Unlock()
	current, consume := r.findMenu(*m)
	expired := "This button has expired. Send the command again to reopen it."
	if r.wizardCard != nil && (m.ID == r.wizardCard.id || r.wizardCard.id == 0) {
		expired = "This button has expired. Send /new to reopen the wizard in this channel."
	}
	if current == nil || (!current.expires.IsZero() && !time.Now().Before(current.expires)) {
		_ = w.client.answerCallback(ctx, query.ID, expired)
		return
	}
	item, ok := current.choices[query.Data]
	if !ok {
		_ = w.client.answerCallback(ctx, query.ID, expired)
		return
	}
	// A wizard tap is acknowledged before membership lookup or paced writes.
	// The exact active message and single-use token have already been checked.
	if current.wizard {
		w.acknowledgeTap(query.ID)
	}
	if !w.callbackAllowed(ctx, r, current) {
		if !current.wizard {
			_ = w.client.answerCallback(ctx, query.ID, "This menu is no longer available.")
		}
		return
	}
	if !consume() {
		_ = w.client.answerCallback(ctx, query.ID, expired)
		return
	}
	if current.wizard {
		w.showWizardLoading(ctx, r, item.label)
		// A paced Telegram write can wait while the chat is linked or its
		// owner loses access. Recheck before doing the selected action.
		if !w.callbackAllowed(ctx, r, current) {
			return
		}
	} else {
		w.acknowledgeTap(query.ID)
	}
	item.run(ctx, query.Data)
}

func (w *worker) callbackAllowed(ctx context.Context, r *room, current *menu) bool {
	err := w.guard(ctx, r, current.link, current.generation)
	if errors.Is(err, errAccessUnknown) || errors.Is(err, errAccessDenied) {
		w.holdForAccess(ctx, r, current.link, err)
	}
	return err == nil
}

func (w *worker) acknowledgeTap(id string) {
	w.tasks.Go(func() {
		_ = w.client.answerCallback(w.ctx, id, "")
	})
}

func (w *worker) checkAccess(ctx context.Context, r *room, link Link) error {
	if err := w.access(ctx, r.id, w.bound.Load()); err != nil {
		w.holdForAccess(ctx, r, link, err)
		return err
	}
	return nil
}

func (w *worker) holdForAccess(ctx context.Context, r *room, link Link, cause error) {
	if !errors.Is(cause, errAccessDenied) {
		return
	}
	r.menu, r.form, r.closing = nil, controlView{}, closeView{}
	if link != (Link{}) {
		if cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link); err == nil {
			w.noteOutputAccess(ctx, linkedRoom{link, cp.Generation}, true)
		}
	}
}

func (w *worker) discover() {
	if w.bound.Load() == 0 || w.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	links, err := w.service.deps.Links.TelegramLinks(ctx, w.owner, w.config.BotID)
	cancel()
	if err == nil {
		for _, link := range links {
			w.checkLinkedChat(link.ChatID)
		}
	}
}

func (w *worker) checkLinkedChat(chatID int64) {
	r := w.room(chatID)
	if to := r.migrationTo.Load(); to != 0 {
		w.moveChatLink(chatID, to)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(w.ctx, roomActionTimeout)
	defer cancel()
	link, err := w.link(ctx, r)
	if err == nil && link != (Link{}) {
		w.startPresence(ctx, r, link)
		if w.followOutput(ctx, r, link) == nil {
			w.retireFinishedRoom(ctx, r, link)
		}
	} else if err == nil {
		r.stopPresence()
	}
}
