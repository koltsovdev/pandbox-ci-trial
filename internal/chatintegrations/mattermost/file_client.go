package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// Allow one second per 256 KiB of file data in addition to the REST budget.
const fileUploadBytesPerSecond = 256 << 10

func (c client) uploadFile(ctx context.Context, channelID, name string, data []byte) (fileInfo, error) {
	transferBudget := time.Second * time.Duration(len(data)) / fileUploadBytesPerSecond
	ctx, cancel := context.WithTimeout(ctx, restRequestTimeout+transferBudget)
	defer cancel()
	var body bytes.Buffer
	body.Grow(len(data) + 512)
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("channel_id", channelID); err != nil {
		return fileInfo{}, err
	}
	file, err := writer.CreateFormFile("files", name)
	if err != nil {
		return fileInfo{}, err
	}
	if _, err := file.Write(data); err != nil {
		return fileInfo{}, err
	}
	if err := writer.Close(); err != nil {
		return fileInfo{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/files", bytes.NewReader(body.Bytes()), writer.FormDataContentType())
	if err != nil {
		return fileInfo{}, err
	}
	defer resp.Body.Close()
	var result struct {
		Files []fileInfo `json:"file_infos"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil ||
		len(result.Files) != 1 || strings.TrimSpace(result.Files[0].ID) == "" || result.Files[0].PostID != "" {
		return fileInfo{}, errResponse
	}
	return result.Files[0], nil
}
