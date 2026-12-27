package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	maxCauseRows  = 12
	maxCauseDepth = 16
)

// ParameterFailure is implemented by trusted configuration validation. Codes
// and names are metadata, never an exception string or the parameter value.
type ParameterFailure interface {
	error
	DiagnosticCode() string
	DiagnosticParameter() string
}

// ErrorAttrs never serializes Error(), which may include URL credentials or
// user data. Wrapping preserves the original syscall/code and managed path.
func ErrorAttrs(err error) []slog.Attr {
	attrs, causes, truncated := errorAttrs(err)
	if len(causes) != 0 || truncated {
		attrs = append(attrs, slog.Any(CauseChainField, encodeCauseChain(causes, truncated)))
	}
	return attrs
}

func errorAttrs(err error) ([]slog.Attr, [][]slog.Attr, bool) {
	if err == nil {
		return nil, nil, false
	}
	var pathError *os.PathError
	var system *os.SyscallError
	var errno syscall.Errno
	var attrs []slog.Attr
	if errors.As(err, &pathError) {
		attrs = append(attrs, slog.String("syscall", ID(pathError.Op)), slog.String("path", ManagedPath(pathError.Path)))
	}
	if errors.As(err, &system) {
		attrs = append(attrs, slog.String("syscall", ID(system.Syscall)))
	}
	code := "operation_failed"
	var classified interface{ DiagnosticReasonCode() string }
	if errors.As(err, &classified) {
		if safe := ID(classified.DiagnosticReasonCode()); safe != "" {
			code = safe
		}
	}
	var parameter ParameterFailure
	if errors.As(err, &parameter) {
		if safeCode, safeParameter := ID(parameter.DiagnosticCode()), ID(parameter.DiagnosticParameter()); safeCode != "" && safeParameter != "" {
			code = safeCode
			attrs = append(attrs, slog.String("error_reason", safeCode), slog.String("error_parameter", safeParameter))
		}
	}
	if errors.As(err, &errno) {
		attrs = append(attrs, slog.Int("errno", int(errno)))
		switch errno {
		case syscall.EACCES:
			code = "EACCES"
		case syscall.EPERM:
			code = "EPERM"
		case syscall.ENOENT:
			code = "ENOENT"
		case syscall.ENOSPC:
			code = "ENOSPC"
		case syscall.ECONNREFUSED:
			code = "ECONNREFUSED"
		case syscall.ETIMEDOUT:
			code = "ETIMEDOUT"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		code = "deadline_exceeded"
	}
	if errors.Is(err, context.Canceled) {
		code = "canceled"
	}
	operation, causes, truncated := operationAttrs(err)
	return append(append(attrs, slog.String("error_code", code)), operation...), causes, truncated
}

// ErrorSignature uses the same safe classification as exported records. It is
// only a coalescing key; arbitrary exception text never participates.
func ErrorSignature(err error) string {
	var signature strings.Builder
	attrs, causes, _ := errorAttrs(err)
	writeSignatureAttrs(&signature, attrs)
	for _, cause := range causes {
		signature.WriteByte('[')
		writeSignatureAttrs(&signature, cause)
		signature.WriteByte(']')
	}
	return signature.String()
}

func writeSignatureAttrs(signature *strings.Builder, fields []slog.Attr) {
	for _, attribute := range fields {
		if transientAttribute(attribute.Key) {
			continue
		}
		signature.WriteString(attribute.Key)
		signature.WriteByte('=')
		signature.WriteString(signatureAttrValue(attribute.Value).String())
		signature.WriteByte(';')
	}
}

func signatureAttrValue(value slog.Value) slog.Value {
	if value.Kind() != slog.KindGroup {
		return value
	}
	filtered := []slog.Attr{}
	for _, child := range value.Group() {
		if !transientAttribute(child.Key) {
			filtered = append(filtered, child)
		}
	}
	return slog.GroupValue(filtered...)
}

// OperationError adds metadata at an external boundary without replacing its
// cause. Only trusted operation/reason names and explicitly safe attrs belong
// here; Error() and arbitrary response text are never exported.
type OperationError struct {
	Operation, Reason string
	Duration          time.Duration
	Attrs             []slog.Attr
	Err               error
}

func (e *OperationError) Error() string { return e.Operation + ": " + e.Err.Error() }
func (e *OperationError) Unwrap() error { return e.Err }
func At(operation, reason string, started time.Time, err error, attrs ...slog.Attr) error {
	if err == nil {
		return nil
	}
	return &OperationError{Operation: operation, Reason: reason, Duration: time.Since(started), Err: err, Attrs: attrs}
}

func causeAttrs(err error) []slog.Attr {
	attrs := []slog.Attr{slog.String("error_type", fmt.Sprintf("%T", err))}
	code := "unclassified"
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		code = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		code = "deadline_exceeded"
	case errors.Is(err, io.ErrUnexpectedEOF):
		code = "unexpected_eof"
	case errors.Is(err, io.EOF):
		code = "eof"
	case errors.As(err, &syntax):
		code = "json_syntax"
		attrs = append(attrs, slog.Int64("json_offset", syntax.Offset))
	case errors.As(err, &shape):
		code = "json_type"
		attrs = append(attrs, slog.Int64("json_offset", shape.Offset))
	case errors.As(err, &network) && network.Timeout():
		code = "transport_timeout"
	}
	var classified interface{ DiagnosticReasonCode() string }
	if errors.As(err, &classified) {
		if safe := ID(classified.DiagnosticReasonCode()); safe != "" {
			code = safe
		}
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		attrs = append(attrs, slog.Int("errno", int(errno)))
	}
	var system *os.SyscallError
	if errors.As(err, &system) {
		attrs = append(attrs, slog.String("syscall", ID(system.Syscall)))
	}
	return append(attrs, slog.String("cause_code", code))
}

// Preserve top-level operation fields for queries and keep wrapped and joined
// causes in traversal order for the packed log field and the coalescing key.
func operationAttrs(err error) ([]slog.Attr, [][]slog.Attr, bool) {
	var attrs []slog.Attr
	var causes [][]slog.Attr
	truncated := false
	found := false
	var walk func(error, int)
	walk = func(current error, depth int) {
		if current == nil {
			return
		}
		if len(causes) >= maxCauseRows || depth >= maxCauseDepth {
			truncated = true
			return
		}
		if operation, ok := current.(*OperationError); ok {
			fields := []slog.Attr{slog.String("failure_operation", ID(operation.Operation)), slog.String("failure_reason", ID(operation.Reason))}
			fields = append(fields, causeAttrs(operation.Err)...)
			fields = append(fields, operation.Attrs...)
			if !found {
				attrs = append(attrs, fields...)
				attrs = append(attrs, slog.Duration("failure_duration_ms", operation.Duration))
				found = true
			}
			fields = append(fields, slog.Duration("duration_ms", operation.Duration))
			causes = append(causes, fields)
		} else {
			// Retain concrete leaf types, even for errors with no recognized code.
			if _, one := current.(interface{ Unwrap() error }); !one {
				if _, many := current.(interface{ Unwrap() []error }); !many {
					causes = append(causes, causeAttrs(current))
				}
			}
		}
		switch value := current.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range value.Unwrap() {
				if len(causes) >= maxCauseRows {
					truncated = true
					break
				}
				walk(child, depth+1)
			}
		case interface{ Unwrap() error }:
			walk(value.Unwrap(), depth+1)
		}
	}
	walk(err, 0)
	return attrs, causes, truncated
}

func transientAttribute(key string) bool {
	switch key {
	case "duration_ms", "failure_duration_ms", "runtime_request_id", "exec_id", "attempt", "runtime_attempts", "next_attempt_at":
		return true
	}
	return false
}
