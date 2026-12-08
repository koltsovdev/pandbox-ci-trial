package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
)

// Audio is one in-memory recording. ContentType must be an allowlisted
// base media type; FileName only carries the matching extension.
type Audio struct {
	Data        []byte
	ContentType string
	FileName    string
}

// Transcript is the recognized text and OpenAI's request ID for diagnostics.
type Transcript struct {
	Text      string
	RequestID string
	Status    int
}

// Transcribe sends one request. It never retries: a timeout or unknown
// outcome may already have been billed.
func (c *Client) Transcribe(ctx context.Context, key string, audio Audio) (Transcript, error) {
	if !ValidKey(key) {
		return Transcript{}, &Error{Outcome: OutcomeKeyRejected}
	}
	request, err := c.transcriptionRequest(ctx, key, audio)
	if err != nil {
		return Transcript{}, &Error{Outcome: OutcomeFailed, cause: err}
	}
	response, err := c.http.Do(request)
	if err != nil {
		return Transcript{}, transportError(ctx)
	}
	defer response.Body.Close()
	return readTranscript(ctx, response)
}

// transcriptionRequest streams the audio from the caller's buffer between the
// multipart framing, so a transcription holds one copy of the recording.
func (c *Client) transcriptionRequest(ctx context.Context, key string, audio Audio) (*http.Request, error) {
	head, tail, contentType, err := transcriptionFraming(audio)
	if err != nil {
		return nil, err
	}
	body := io.MultiReader(bytes.NewReader(head), bytes.NewReader(audio.Data), bytes.NewReader(tail))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/audio/transcriptions", body)
	if err != nil {
		return nil, err
	}
	request.ContentLength = int64(len(head) + len(audio.Data) + len(tail))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", contentType)
	return request, nil
}

// transcriptionFraming returns the multipart bytes before and after the file
// content: the fixed model, automatic language and JSON response format.
func transcriptionFraming(audio Audio) ([]byte, []byte, string, error) {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	for _, field := range [][2]string{{"model", TranscriptionModel}, {"response_format", "json"}} {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return nil, nil, "", err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, audio.FileName))
	header.Set("Content-Type", audio.ContentType)
	if _, err := writer.CreatePart(header); err != nil {
		return nil, nil, "", err
	}
	head := bytes.Clone(buffer.Bytes())
	buffer.Reset()
	if err := writer.Close(); err != nil {
		return nil, nil, "", err
	}
	return head, buffer.Bytes(), writer.FormDataContentType(), nil
}

// readTranscript decodes a bounded response; failures carry metadata only.
func readTranscript(ctx context.Context, response *http.Response) (Transcript, error) {
	requestID := safeRequestID(response.Header.Get("X-Request-Id"))
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil || len(payload) > maxResponseBytes {
		failure := transportError(ctx)
		failure.Status, failure.RequestID = response.StatusCode, requestID
		return Transcript{}, failure
	}
	if response.StatusCode != http.StatusOK {
		return Transcript{}, &Error{Outcome: statusOutcome(response.StatusCode, payload), Status: response.StatusCode, RequestID: requestID}
	}
	var decoded struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(payload, &decoded) != nil || decoded.Text == nil {
		return Transcript{}, &Error{Outcome: OutcomeFailed, Status: response.StatusCode, RequestID: requestID}
	}
	return Transcript{Text: *decoded.Text, RequestID: requestID, Status: response.StatusCode}, nil
}
