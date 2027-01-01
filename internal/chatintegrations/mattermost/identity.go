package mattermost

import (
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
)

type IdentitySupport string

const (
	identitySupported   IdentitySupport = "supported"
	identityUnsupported IdentitySupport = "not_supported"
	identityUnchecked   IdentitySupport = "not_checked_yet"
)

type identityFlags struct {
	username string
	icon     string
}

type verifiedIdentity struct {
	config credentials.MattermostConfig
	flags  identityFlags
}

func sameBotConfiguration(a, b credentials.MattermostConfig) bool {
	a.BoundUserID, b.BoundUserID = "", ""
	a.ChannelHeaderMode, b.ChannelHeaderMode = "", ""
	a.WizardMessenger, b.WizardMessenger = "", ""
	return a == b
}

func (s *Service) identitySupport(config credentials.MattermostConfig) IdentitySupport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identitySupportLocked(config)
}

func (s *Service) identitySupportLocked(config credentials.MattermostConfig) IdentitySupport {
	var flags identityFlags
	var observed IdentitySupport
	if sameBotConfiguration(config, s.verifiedIdentity.config) {
		flags = s.verifiedIdentity.flags
	}
	if w := s.worker; w != nil && w.ctx.Err() == nil && sameBotConfiguration(config, w.config) {
		if w.identityFlags != nil {
			flags = *w.identityFlags
		}
		observed = w.identityResult
	}
	return supportForIdentity(flags, observed)
}

func supportForIdentity(flags identityFlags, observed IdentitySupport) IdentitySupport {
	switch {
	case flags.username == "false" || flags.icon == "false" || observed == identityUnsupported:
		return identityUnsupported
	case flags.username == "true" && flags.icon == "true" && observed == identitySupported:
		return identitySupported
	default:
		return identityUnchecked
	}
}

func (s *Service) recordVerifiedIdentity(config credentials.MattermostConfig, flags identityFlags) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifiedIdentity = verifiedIdentity{config: config, flags: flags}
	if w := s.worker; w != nil && w.ctx.Err() == nil && sameBotConfiguration(config, w.config) {
		w.identityFlags = &flags
	}
}

func (w *worker) recordIdentityFlags(flags identityFlags) {
	w.noteIdentity(func() { w.identityFlags = &flags })
}

// noteIdentity keeps what the active worker learned and tells of a support
// that changed by it.
func (w *worker) noteIdentity(learn func()) {
	s := w.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker != w || w.ctx.Err() != nil {
		return
	}
	before := s.identitySupportLocked(w.config)
	learn()
	if s.identitySupportLocked(w.config) != before {
		s.settingsChanged()
	}
}

func (w *worker) observeIdentity(input, result post) bool {
	observed := identitySupported
	for _, key := range []string{"from_webhook", "override_username", "override_icon_url"} {
		expected, _ := input.Props[key].(string)
		if result.Props[key] != expected || expected == "" {
			observed = identityUnsupported
			break
		}
	}
	if w.service != nil {
		w.noteIdentity(func() { w.identityResult = observed })
	}
	return observed == identitySupported
}

type answerIdentity struct {
	prefix   string
	fallback string
	props    map[string]any
}

func (identity answerIdentity) prefixWidth() int {
	return max(utf8.RuneCountInString(identity.prefix), utf8.RuneCountInString(identity.fallback))
}

const maxOverrideNameRunes = 60

func (w *worker) answerIdentity(current conversation.Conversation, event conversation.Event) answerIdentity {
	result := answerIdentity{props: make(map[string]any)}
	mode := w.outputPresentation().AuthorDisplay
	if mode == installation.ChatAuthorBot {
		return result
	}
	label := chatintegrations.AuthorLabel(current, event)
	if label == "" {
		return result
	}
	result.prefix = "**" + label + "**\n\n"
	if mode != installation.ChatAuthorAutomatic {
		return result
	}
	var support IdentitySupport
	if w.service != nil {
		support = w.service.identitySupport(w.config)
	}
	spec := chatintegrations.AnswerAgentSpec(current, event)
	iconURL := agentIconURL(w.config.PublicURL, spec.Kind)
	if support == identityUnsupported || iconURL == "" {
		return result
	}
	if w.service != nil && w.service.deps.IconVersion != nil {
		if version := w.service.deps.IconVersion(w.owner, spec.Kind); version != "" {
			iconURL += "?v=" + version
		}
	}
	result.props["from_webhook"] = "true"
	result.props["override_username"] = cutCardText(strings.Join(strings.Fields(label), " "), maxOverrideNameRunes)
	result.props["override_icon_url"] = iconURL
	result.prefix, result.fallback = "", result.prefix
	return result
}

// An existing editable card retains the author treatment it first displayed.
func (identity answerIdentity) confirmed(p post) answerIdentity {
	if p.authorFallback != "" {
		identity.prefix, identity.fallback = p.authorFallback, ""
	}
	if p.authorStripped {
		identity.props = withoutIdentityOverride(identity.props)
	}
	return identity
}

func agentIconURL(base, kind string) string {
	if path := integrationicons.AgentPath(kind); path != "" {
		return base + path
	}
	return ""
}

func agentDisplayName(spec conversation.AgentSpec) string {
	return chatintegrations.AgentDisplayName(spec)
}

func roleLabel(role conversation.Role) string {
	if role == conversation.Peer {
		return "Peer"
	}
	return "Primary"
}
