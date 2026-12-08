package tools

import (
	"strings"
	"testing"
)

func TestSafeFailureReasonIsOneBoundedLineWithoutSecrets(t *testing.T) {
	got := SafeFailureReason("Claude 2.1.316: CLI command failed: -p exit=1\nAuthorization: Bearer abc.def token=s3cr3t https://user:pw@example.com/x sk-ant-0123456789abcdef \x1b[31m")
	for _, leaked := range []string{"abc.def", "s3cr3t", "user:pw", "sk-ant-0123456789abcdef", "\n", "\x1b"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("leaked %q in %q", leaked, got)
		}
	}
	if !strings.HasPrefix(got, "Claude 2.1.316: CLI command failed: -p exit=1") {
		t.Fatalf("cause lost: %q", got)
	}
	long := SafeFailureReason(strings.Repeat("é", 400))
	if len(long) > FailureReasonLimit || !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, "é") {
		t.Fatalf("unbounded or broken rune: %d %q", len(long), long[len(long)-8:])
	}
}

func TestSafeFailureReasonKeepsDigestsAndManagedPaths(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	value := "remove failed-build smoke container " + id + " under /opt/pandbox/environment/data/installs/claude"
	if got := SafeFailureReason(value); got != value {
		t.Fatalf("diagnostic identity was redacted: %q", got)
	}
}
