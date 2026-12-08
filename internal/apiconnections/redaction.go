package apiconnections

import (
	"bytes"
	"errors"
	"sort"
	"strings"
)

var errSizeExceeded = errors.New("API size limit exceeded")

type secretRedactor struct{ replacer *strings.Replacer }

func newSecretRedactor(secrets []string) secretRedactor {
	unique := map[string]bool{}
	values := []string{}
	mask := "[REDACTED]"
	for _, secret := range secrets {
		if secret == "" || unique[secret] {
			continue
		}
		unique[secret] = true
		values = append(values, secret)
		if strings.Contains(mask, secret) {
			mask = ""
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	pairs := make([]string, 0, len(values)*2)
	for _, value := range values {
		pairs = append(pairs, value, mask)
	}
	return secretRedactor{replacer: strings.NewReplacer(pairs...)}
}

// NewReplacer examines original input once. Its output is never input for a
// later secret, including duplicate or overlapping authorization values.
func (r secretRedactor) apply(value []byte, limit int) ([]byte, error) {
	output := &boundedRedaction{limit: limit}
	if _, err := r.replacer.WriteString(output, string(value)); err != nil {
		return nil, err
	}
	if output.buffer.Len() == 0 {
		return []byte{}, nil
	}
	return output.buffer.Bytes(), nil
}

type boundedRedaction struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedRedaction) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		return 0, errSizeExceeded
	}
	return b.buffer.Write(p)
}
func (b *boundedRedaction) WriteString(value string) (int, error) {
	if len(value) > b.limit-b.buffer.Len() {
		return 0, errSizeExceeded
	}
	return b.buffer.WriteString(value)
}
