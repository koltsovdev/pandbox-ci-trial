package installation

import (
	"errors"
	"strings"
	"testing"
)

func TestGitIdentityDefaultsWhenNothingIsSaved(t *testing.T) {
	if got := (GitIdentitySettings{}).Effective(); got != (GitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}) {
		t.Fatalf("default = %+v", got)
	}
	saved := GitIdentitySettings{Name: "Claude Code via Pandbox", Email: "bot@example.com", Revision: 3}
	if got := saved.Effective(); got.String() != "Claude Code via Pandbox <bot@example.com>" {
		t.Fatalf("saved = %s", got)
	}
}

func TestNormalizeGitIdentityTrimsAndClearsToTheDefault(t *testing.T) {
	if got, err := NormalizeGitIdentity("  ", "\t"); err != nil || got != (GitIdentity{}) {
		t.Fatalf("cleared = %+v, %v", got, err)
	}
	if got, err := NormalizeGitIdentity("  Ana Lima ", " ana@example.com "); err != nil || got != (GitIdentity{Name: "Ana Lima", Email: "ana@example.com"}) {
		t.Fatalf("trimmed = %+v, %v", got, err)
	}
	for _, test := range []struct{ name, email, reason string }{
		{"Ana", "", "Enter an email too"},
		{"", "ana@example.com", "Enter a name too"},
		{strings.Repeat("a", 101), "ana@example.com", "Name must be at most 100 characters."},
		{"Ana <x>", "ana@example.com", "angle brackets"},
		{"Ana\nEvil", "ana@example.com", "control characters"},
		{"...", "ana@example.com", "letter or digit"},
		{"Ana\xff", "ana@example.com", "Name is not valid text."},
		{"Ana", "ana example@example.com", "cannot contain spaces"},
		{"Ana", "<ana@example.com>", "angle brackets"},
		{"Ana", "ana@", "such as agent@example.com"},
		{"Ana", "@example.com", "such as agent@example.com"},
		{"Ana", "ana.example.com", "such as agent@example.com"},
		{"Ana", strings.Repeat("a", 117) + "@example.com", "Email must be at most 128 characters."},
		{"Ana", "ana@exa\x00mple.com", "control characters"},
		{"Ana", "ana@\xffexample.com", "Email is not valid text."},
	} {
		_, err := NormalizeGitIdentity(test.name, test.email)
		var invalid *InvalidGitIdentityError
		if !errors.Is(err, ErrInvalidGitIdentity) || !errors.As(err, &invalid) || !strings.Contains(invalid.Reason, test.reason) {
			t.Fatalf("%q <%q>: err = %v, want %q", test.name, test.email, err, test.reason)
		}
	}
	if err := ValidateGitIdentity(GitIdentity{}); err == nil || !strings.Contains(err.Error(), "clear both to use the default") {
		t.Fatalf("empty identity: %v", err)
	}
	for _, valid := range []GitIdentity{
		{Name: strings.Repeat("Я", 100), Email: "ana@example.com"},
		{Name: `Ana "Q" O'Neil \ #1; x`, Email: "ana+bot@sub.example.com"},
		{Name: "7", Email: "12345+octo@users.noreply.github.com"},
		{Name: "github-actions[bot]", Email: "41898282+github-actions[bot]@users.noreply.github.com"},
		// 128 characters, more than 128 bytes: the limit counts characters.
		{Name: "Ана", Email: strings.Repeat("я", 116) + "@example.com"},
	} {
		if err := ValidateGitIdentity(valid); err != nil {
			t.Fatalf("%s: %v", valid, err)
		}
	}
}
