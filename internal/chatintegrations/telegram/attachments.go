package telegram

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	errAttachmentSource = errors.New("could not confirm the Telegram attachment source")
	errAttachmentSize   = errors.New("the Telegram attachment exceeds the Pandbox upload limit")
)

// Allow the same transfer rate as the Mattermost file adapter.
const fileBytesPerSecond = 256 << 10

func fileTransferAllowance(size int64) time.Duration {
	return time.Duration(size) * time.Second / fileBytesPerSecond
}

func fileBudgetSize(sizes ...*int64) int64 {
	for _, size := range sizes {
		if size != nil {
			return *size
		}
	}
	return session.MaxUploadBytes
}

type Attachments interface {
	UploadFile(ctx context.Context, ownerID, sessionID, name string, data []byte) (string, error)
}

type fileID struct {
	ID   string `json:"file_id"`
	Size *int64 `json:"file_size"`
}

type document struct {
	fileID
	Name string `json:"file_name"`
}

type photo struct {
	fileID
	Width  int32 `json:"width"`
	Height int32 `json:"height"`
}

type attachment struct {
	fileID
	messageID int64
	name      string
}

func (m message) hasFile() bool {
	return m.Document != nil || len(m.Photo) != 0 || m.Animation != nil || m.Voice != nil ||
		m.Video != nil || m.VideoNote != nil || m.Audio != nil || m.Sticker != nil
}

func (m message) attachment() (attachment, error) {
	a := attachment{messageID: m.ID}
	switch {
	case m.Animation != nil: // Telegram also includes document for an animation.
		a = m.Animation.attachment(m.ID, "animation.mp4")
	case m.Document != nil:
		a = m.Document.attachment(m.ID, "file")
	case m.Voice != nil:
		a = m.Voice.attachment(m.ID, voiceFileName)
	case m.Video != nil:
		a = m.Video.attachment(m.ID, "video.mp4")
	case m.VideoNote != nil:
		a = m.VideoNote.attachment(m.ID, "video-note.mp4")
	case m.Audio != nil:
		a = m.Audio.attachment(m.ID, "audio.mp3")
	case len(m.Photo) > 0:
		var area int64
		for _, p := range m.Photo {
			if size := int64(p.Width) * int64(p.Height); p.Width > 0 && p.Height > 0 && size > area {
				area, a.fileID = size, p.fileID
			}
		}
		a.name = "photo.jpg"
	}
	if a.ID == "" || a.Size != nil && *a.Size < 0 {
		return a, errAttachmentSource
	}
	if a.Size != nil && *a.Size > session.MaxUploadBytes {
		return a, errAttachmentSize
	}
	return a, nil
}

func (d document) attachment(messageID int64, fallback string) attachment {
	name := d.Name
	if name == "" {
		name = fallback
	}
	return attachment{fileID: d.fileID, messageID: messageID, name: name}
}

func (c client) downloadAttachment(ctx context.Context, a attachment, authorize func(context.Context) error) ([]byte, error) {
	var file struct {
		fileID
		Path string `json:"file_path"`
	}
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	err := c.call(ctx, "getFile", struct {
		ID string `json:"file_id"`
	}{a.ID}, &file)
	if err != nil {
		var refusal apiRefusal
		if errors.As(err, &refusal) {
			return nil, errAttachmentSource
		}
		return nil, err
	}
	if file.ID != a.ID || file.Size != nil && *file.Size < 0 {
		return nil, errAttachmentSource
	}
	if file.Size != nil && *file.Size > session.MaxUploadBytes {
		return nil, errAttachmentSize
	}
	if a.Size != nil && file.Size != nil && *a.Size != *file.Size {
		return nil, errAttachmentSource
	}
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	return c.readAttachment(ctx, file.Path, a.Size, file.Size)
}

func fileDownloadPath(raw string) (string, bool) {
	parts := strings.Split(raw, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\%?#") ||
			strings.ContainsFunc(part, unicode.IsControl) {
			return "", false
		}
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/"), true
}

func (c client) readAttachment(parent context.Context, path string, sizes ...*int64) ([]byte, error) {
	escaped, ok := fileDownloadPath(path)
	if !ok {
		return nil, errAttachmentSource
	}
	ctx, cancel := context.WithTimeout(parent, requestTimeout+fileTransferAllowance(fileBudgetSize(sizes...)))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+"/file/bot"+c.token+"/"+escaped, nil)
	if err != nil {
		return nil, errAttachmentSource
	}
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The request URL carries the token. Keep it out of returned errors.
		return nil, errUnconfirmed
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		header := response.Header.Get("Retry-After")
		var delay time.Duration
		if seconds, err := strconv.ParseInt(header, 10, 32); err == nil {
			delay = time.Duration(seconds) * time.Second
		} else if retryAt, err := http.ParseTime(header); err == nil {
			delay = time.Until(retryAt)
		}
		return nil, delivery.RateLimited{RetryAfter: delay}
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return nil, errUnconfirmed
	}
	if response.StatusCode != http.StatusOK {
		return nil, errAttachmentSource
	}
	if response.ContentLength > session.MaxUploadBytes {
		return nil, errAttachmentSize
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, session.MaxUploadBytes+1))
	if len(data) > session.MaxUploadBytes {
		return nil, errAttachmentSize
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errUnconfirmed
	}
	for _, size := range sizes {
		if size != nil && int64(len(data)) != *size {
			return nil, errAttachmentSource
		}
	}
	return data, nil
}

func safeAttachmentName(source string) string {
	name := strings.TrimSpace(path.Base(strings.ReplaceAll(source, `\`, "/")))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." || name == "/" {
		name = "attachment"
	}
	return name
}

func attachmentName(bot, chat, message int64, source string) string {
	name := safeAttachmentName(source)
	id := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d", bot, chat, message))
	prefix := fmt.Sprintf("%x-", id)
	for len(prefix)+len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(prefix + name)
}
