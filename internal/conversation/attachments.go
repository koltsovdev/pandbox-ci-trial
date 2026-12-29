package conversation

import (
	"strings"

	"github.com/koltsovdev/pandbox/internal/session"
)

// Attachments of a message: files the client uploaded to the
// sandbox's attachment directory (PUT /v1/sessions/{id}/files/{name}),
// named in the message. V1 passes the agent a reference, not file bytes:
// it never reads the sandbox at admission, so a file that is missing,
// changed or deleted changes neither the message nor a retry of its key.
// The agent's text is composed once, when the message (or its edit) is
// accepted, and stored as the payload's text: what a process gets, and
// what an earlier release sends after a rollback, is that text.

// MaxMessageAttachments bounds the files of one message, repeats included: the
// per-post maximum of Mattermost, a limit of the V1 API.
const MaxMessageAttachments = 10

// FileAttachment is one file of a message: its name in the attachment
// directory, normalized as the upload does, and the path V1 derives from
// it.
type FileAttachment struct {
	File string `bson:"file" json:"file"`
	Path string `bson:"path" json:"path"`
}

// attachmentNames normalizes the file names of a request as the upload
// does, in their order, repeats kept; false when one is not a valid name
// or there are more than MaxMessageAttachments. Absent and empty are both none.
func attachmentNames(names []string) ([]string, bool) {
	if len(names) == 0 {
		return nil, true
	}
	if len(names) > MaxMessageAttachments {
		return nil, false
	}
	normalized := make([]string, len(names))
	for index, name := range names {
		name, valid := session.AttachmentName(name)
		if !valid {
			return nil, false
		}
		normalized[index] = name
	}
	return normalized, true
}

// attachmentFiles are the attachments of normalized names, with the path
// V1 derives (a client never sets one).
func attachmentFiles(names []string) []FileAttachment {
	if len(names) == 0 {
		return nil
	}
	files := make([]FileAttachment, len(names))
	for index, name := range names {
		files[index] = FileAttachment{File: name, Path: session.AttachmentPath(name)}
	}
	return files
}

// AttachmentHeader separates the original text from the paths Pandbox adds.
const AttachmentHeader = "\n\n[Attached files — read them to see the content]\n"

// composedText is the text the agent gets: the user's text, then the block
// that names each file's path, byte for byte the block of `new`
// (server/internal/mattermost/message_shared.go, AppendAttachmentReferences),
// its leading blank line included. Without files it is the text unchanged.
func composedText(text string, files []FileAttachment) string {
	if len(files) == 0 {
		return text
	}
	var block strings.Builder
	block.WriteString(text)
	block.WriteString(AttachmentHeader)
	for _, file := range files {
		block.WriteString("- ")
		block.WriteString(file.Path)
		block.WriteString("\n")
	}
	return block.String()
}

// SplitComposedText is the inverse of composedText: the user's text of a
// text composed with files, and true. It is false, with text unchanged,
// when text does not end with exactly the block of files; without files
// the text is the user's. A block the user wrote stays: only the last
// one, V1's, is removed.
func SplitComposedText(text string, files []FileAttachment) (string, bool) {
	if len(files) == 0 {
		return text, true
	}
	if user, found := strings.CutSuffix(text, composedText("", files)); found {
		return user, true
	}
	return text, false
}

// contentFiles is a copy of the payload's attachments for a view.
func (p MessagePayload) contentFiles() []FileAttachment {
	if len(p.Files) == 0 {
		return nil
	}
	return append([]FileAttachment(nil), p.Files...)
}

// attachmentData is the attachments of a user.input or message.edited
// event: names and paths, never content; nil (left out) without files.
func attachmentData(files []FileAttachment) []map[string]any {
	if len(files) == 0 {
		return nil
	}
	data := make([]map[string]any, len(files))
	for index, file := range files {
		data[index] = map[string]any{"file": file.File, "path": file.Path}
	}
	return data
}
