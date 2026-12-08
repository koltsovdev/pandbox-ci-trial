package mattermost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	errTooManyFiles = errors.New("too many Mattermost attachments")
	errFileTooLarge = errors.New("attachment exceeds the Mattermost upload limit")
	errFileSource   = errors.New("could not confirm the Mattermost attachment source")
)

// Attachment preparation ends before any SendMessage admission is attempted.
type inputPreparationError struct{ error }

func (e inputPreparationError) Unwrap() error { return e.error }

type fileInfo struct {
	ID        string `json:"id"`
	PostID    string `json:"post_id"`
	ChannelID string `json:"channel_id"`
	Name      string `json:"name"`
	Size      *int64 `json:"size"`
}

func (c client) fileInfo(ctx context.Context, id string) (fileInfo, error) {
	var info fileInfo
	err := c.request(ctx, http.MethodGet, "/files/"+url.PathEscape(id)+"/info", nil, &info)
	return info, withOperation(err, "read_file_info")
}

func (c client) downloadFile(ctx context.Context, id string, size int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, "/files/"+url.PathEscape(id), nil, "")
	if err != nil {
		return nil, withOperation(err, "download_file")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, session.MaxUploadBytes+1))
	if len(data) > session.MaxUploadBytes {
		return nil, errFileTooLarge
	}
	if err != nil || int64(len(data)) != size {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return nil, withOperation(errRequestTimeout, "download_file")
		}
		return nil, withOperation(errResponse, "download_file")
	}
	return data, nil
}

// Give every file an outcome before reporting a refusal or sending the
// post. A temporary loss of a file's outcome keeps the whole post unsent.
func (w *worker) uploadPostFiles(ctx context.Context, r *room, link Link, p post) ([]string, []string, error) {
	if len(p.FileIDs) == 0 {
		return nil, nil, nil
	}
	if len(p.FileIDs) > conversation.MaxMessageAttachments {
		return nil, nil, errTooManyFiles
	}
	sessionID, err := w.attachmentSession(ctx, r, link, p)
	if err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(p.FileIDs))
	uploaded := make(map[string]string, len(p.FileIDs))
	var refusals []string
	for index, id := range p.FileIDs {
		if name, known := uploaded[id]; known {
			if name != "" {
				names = append(names, name)
			}
			continue
		}
		name, info, err := w.uploadPostFile(ctx, sessionID, p, id)
		if err != nil {
			if reason := inboundFileRefusal(index, info, err); reason != "" {
				uploaded[id] = ""
				refusals = append(refusals, reason)
				continue
			}
			return nil, nil, err
		}
		uploaded[id] = name
		names = append(names, name)
	}
	return names, refusals, nil
}

// The caller has read back p and confirmed owner and room access.
func (w *worker) attachmentSession(ctx context.Context, r *room, link Link, p post) (string, error) {
	if p.ID == "" || p.ChannelID != r.id || link.ChannelID != r.id || link.Instance != w.server ||
		!w.authorized(p.UserID) || w.service.deps.Attachments == nil {
		return "", errFileSource
	}
	snapshot, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || snapshot.ID != link.ConversationID || snapshot.SessionID == "" || snapshot.Status.Terminal() {
		return "", errFileSource
	}
	current, err := w.link(ctx, r)
	if err != nil || current != link {
		return "", errFileSource
	}
	return snapshot.SessionID, nil
}

func (w *worker) uploadPostFile(ctx context.Context, sessionID string, p post, id string) (string, fileInfo, error) {
	if id == "" || ctx.Err() != nil || !w.authorized(p.UserID) {
		return "", fileInfo{}, errFileSource
	}
	var info fileInfo
	err := retryInbound(ctx, func() error {
		var err error
		info, err = w.client.fileInfo(ctx, id)
		return err
	})
	if err != nil {
		return "", fileInfo{}, err
	}
	if info.ID != id || info.PostID != p.ID || info.ChannelID != p.ChannelID || info.Size == nil || *info.Size < 0 {
		return "", fileInfo{}, errFileSource
	}
	if *info.Size > session.MaxUploadBytes {
		return "", info, errFileTooLarge
	}
	var data []byte
	err = retryInbound(ctx, func() error {
		var err error
		data, err = w.client.downloadFile(ctx, id, *info.Size)
		return err
	})
	if err != nil {
		return "", info, err
	}
	if ctx.Err() != nil || !w.authorized(p.UserID) {
		return "", info, errFileSource
	}
	name := attachmentName(id, info.Name)
	if _, err := w.service.deps.Attachments.UploadFile(ctx, w.owner, sessionID, name, data); err != nil {
		return "", info, err
	}
	return name, info, nil
}

func inboundFileRefusal(index int, info fileInfo, err error) string {
	label := fmt.Sprintf("File %d of this post", index+1)
	if info.Name != "" {
		label = fmt.Sprintf("%q", info.Name)
	}
	var status statusError
	switch {
	case errors.Is(err, errFileTooLarge):
		return label + " was not sent: it is larger than 10 MiB."
	case errors.Is(err, session.ErrInvalidInput):
		return label + " was not sent: the sandbox cannot take this file right now."
	case errors.Is(err, statusError(http.StatusNotFound)):
		return label + " was not sent: it is no longer in Mattermost."
	case errors.As(err, &status) && status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return fmt.Sprintf("%s was not sent: Mattermost refused it (HTTP %d).", label, status)
	default:
		return ""
	}
}

func attachmentName(id, original string) string {
	name := strings.TrimSpace(path.Base(strings.ReplaceAll(original, `\`, "/")))
	if name == "" || name == "." || name == ".." || name == "/" {
		name = "attachment"
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '-'
		}
		return r
	}, name)
	digest := sha256.Sum256([]byte(id))
	prefix := hex.EncodeToString(digest[:]) + "-"
	for len(prefix)+len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimRightFunc(prefix+name, unicode.IsSpace)
}

func attachmentNotice(err error) string {
	switch {
	case errors.Is(err, errTooManyFiles):
		return fmt.Sprintf("Pandbox could not send this post. Resend it with at most %d files, or upload the files in Pandbox.", conversation.MaxMessageAttachments)
	case errors.Is(err, errFileTooLarge):
		return fmt.Sprintf("Pandbox could not send this post. Resend it with files no larger than %d MiB each.", session.MaxUploadBytes/(1<<20))
	default:
		return "Pandbox could not prepare the attachments. Your post was not sent to the agent. Resend it, or upload the files in Pandbox and send your message there."
	}
}
