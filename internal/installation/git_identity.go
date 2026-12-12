package installation

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The neutral identity sandboxes commit with until the owner saves one. The
// .invalid domain is reserved, so it never names a real mailbox.
const (
	DefaultGitName  = "Pandbox Agent"
	DefaultGitEmail = "agent@pandbox.invalid"

	MaxGitNameLength  = 100
	MaxGitEmailLength = 128
)

var (
	ErrInvalidGitIdentity  = errors.New("invalid Git identity")
	ErrGitIdentityConflict = errors.New("conflicting Git identity revision")
)

// GitIdentity is the author and committer every new sandbox gets in its
// global Git configuration.
type GitIdentity struct {
	Name  string `json:"name" bson:"name"`
	Email string `json:"email" bson:"email"`
}

func (i GitIdentity) String() string { return i.Name + " <" + i.Email + ">" }

func DefaultGitIdentity() GitIdentity {
	return GitIdentity{Name: DefaultGitName, Email: DefaultGitEmail}
}

// GitIdentitySettings is the owner's saved Git identity. An empty name and
// email select the default.
type GitIdentitySettings struct {
	Name     string `json:"name" bson:"name"`
	Email    string `json:"email" bson:"email"`
	Revision int64  `json:"revision" bson:"revision"`
}

// Effective is the identity a new sandbox receives.
func (s GitIdentitySettings) Effective() GitIdentity {
	if s.Name == "" && s.Email == "" {
		return DefaultGitIdentity()
	}
	return GitIdentity{Name: s.Name, Email: s.Email}
}

// InvalidGitIdentityError carries the reason the owner sees.
type InvalidGitIdentityError struct {
	Reason string
}

func (e *InvalidGitIdentityError) Error() string { return "invalid Git identity: " + e.Reason }

func (e *InvalidGitIdentityError) Is(target error) bool { return target == ErrInvalidGitIdentity }

// NormalizeGitIdentity trims both values. Both empty select the default;
// otherwise both are required and must be valid.
func NormalizeGitIdentity(name, email string) (GitIdentity, error) {
	identity := GitIdentity{Name: strings.TrimSpace(name), Email: strings.TrimSpace(email)}
	if identity.Name == "" && identity.Email == "" {
		return GitIdentity{}, nil
	}
	return identity, ValidateGitIdentity(identity)
}

// ValidateGitIdentity accepts what Git records verbatim: a name with a letter
// or digit and an address with one local part and one domain, both on one line
// and without the angle brackets that delimit the address in a commit.
func ValidateGitIdentity(identity GitIdentity) error {
	invalid := func(reason string) error { return &InvalidGitIdentityError{Reason: reason} }
	switch {
	case identity.Name == "" && identity.Email == "":
		return invalid("Enter a name and an email, or clear both to use the default.")
	case identity.Name == "":
		return invalid("Enter a name too, or clear the email to use the default.")
	case identity.Email == "":
		return invalid("Enter an email too, or clear the name to use the default.")
	case !utf8.ValidString(identity.Name) || identity.Name != strings.TrimSpace(identity.Name):
		return invalid("Name is not valid text.")
	case utf8.RuneCountInString(identity.Name) > MaxGitNameLength:
		return invalid(fmt.Sprintf("Name must be at most %d characters.", MaxGitNameLength))
	case strings.ContainsFunc(identity.Name, forbiddenInGitIdentity) || !strings.ContainsFunc(identity.Name, isLetterOrDigit):
		return invalid("Name needs a letter or digit and cannot contain angle brackets or control characters.")
	case !utf8.ValidString(identity.Email):
		return invalid("Email is not valid text.")
	case utf8.RuneCountInString(identity.Email) > MaxGitEmailLength:
		return invalid(fmt.Sprintf("Email must be at most %d characters.", MaxGitEmailLength))
	case strings.ContainsFunc(identity.Email, func(r rune) bool { return forbiddenInGitIdentity(r) || unicode.IsSpace(r) }):
		return invalid("Email cannot contain spaces, angle brackets or control characters.")
	}
	if at := strings.LastIndexByte(identity.Email, '@'); at <= 0 || at == len(identity.Email)-1 {
		return invalid("Enter an email address such as agent@example.com.")
	}
	return nil
}

func forbiddenInGitIdentity(r rune) bool { return r == '<' || r == '>' || unicode.IsControl(r) }

func isLetterOrDigit(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
