package telegram

// queuedText holds only the editable body of a pending original update.
// The inbox owns sender, attachments and reply routing from the original.
type queuedText struct {
	owner, date, editDate int64
	chatType              string
	text, caption         string
}

func (r *room) trackQueuedMessage(m message) bool {
	r.queuedMu.Lock()
	defer r.queuedMu.Unlock()
	if _, exists := r.queuedText[m.ID]; exists {
		return false
	}
	if r.queuedText == nil {
		r.queuedText = make(map[int64]queuedText)
	}
	r.queuedText[m.ID] = queuedText{m.From.ID, m.Date, 0, m.Chat.Type, m.Text, m.Caption}
	return true
}

func (r *room) claimQueuedMessage(m message) message {
	r.queuedMu.Lock()
	defer r.queuedMu.Unlock()
	if waiting, exists := r.queuedText[m.ID]; exists {
		m.Text, m.Caption = waiting.text, waiting.caption
		delete(r.queuedText, m.ID)
	}
	return m
}

func (w *worker) editQueuedMessage(edit message) {
	owner := w.bound.Load()
	if edit.ID <= 0 || edit.EditDate < edit.Date || edit.EditDate <= 0 || !w.afterBinding(edit.Date) ||
		owner <= 0 || edit.From == nil || edit.From.ID != owner || edit.From.IsBot ||
		edit.SenderChat != nil || !supportedChat(edit.Chat, owner) {
		return
	}
	value, exists := w.rooms.Load(edit.Chat.ID)
	if !exists {
		return
	}
	r := value.(*room)
	r.queuedMu.Lock()
	defer r.queuedMu.Unlock()
	waiting, exists := r.queuedText[edit.ID]
	if !exists || waiting.owner != owner || waiting.date != edit.Date || waiting.chatType != edit.Chat.Type ||
		edit.EditDate < waiting.editDate {
		return
	}
	// A later edit may replace the text, never its admission authority. The
	// resulting original still passes the normal access and generation checks.
	waiting.text, waiting.caption, waiting.editDate = edit.Text, edit.Caption, edit.EditDate
	r.queuedText[edit.ID] = waiting
}
