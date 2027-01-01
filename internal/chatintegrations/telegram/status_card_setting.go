package telegram

import (
	"context"
	"sync"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type statusCardPolicy struct {
	mu     sync.Mutex
	mode   credentials.ChannelHeaderMode
	ctx    context.Context
	cancel context.CancelFunc
}

func (w *worker) currentStatusCardPolicy() (credentials.ChannelHeaderMode, context.Context) {
	p := &w.statusPolicy
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx == nil {
		p.mode = w.config.StatusCardMode.Effective()
		p.ctx, p.cancel = context.WithCancel(w.ctx)
	}
	return p.mode, p.ctx
}

func (w *worker) useStatusCardMode(mode credentials.ChannelHeaderMode) {
	p := &w.statusPolicy
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
	p.mode = mode
	p.ctx, p.cancel = context.WithCancel(w.ctx)
}

// SetStatusCardMode changes the mode alone. mayWrite is asked right before the
// write, and its error is returned as it is.
func (s *Service) SetStatusCardMode(ctx context.Context, owner string, mode credentials.ChannelHeaderMode, mayWrite func(context.Context) error) (Settings, error) {
	if !mode.Valid() {
		return Settings{}, ErrInvalidSettings
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	config, record, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, configureCredentialFailure(ConfigureCredentialsRead, record, err)
	}
	if config.BotID == 0 {
		return Settings{}, ErrNotConfigured
	}
	if err := mayWrite(ctx); err != nil {
		return Settings{}, err
	}
	if config.StatusCardMode.Effective() != mode {
		config.StatusCardMode = mode
		if err := s.save(ctx, owner, config); err != nil {
			read, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
			saved, _, readErr := s.config(read, owner)
			cancel()
			failure := configureCredentialFailure(ConfigureCredentialsSave, credentials.Record{}, err)
			if readErr != nil || saved.BotID != config.BotID {
				s.reload()
				return Settings{}, failure
			}
			if saved.StatusCardMode.Effective() != mode {
				return Settings{}, failure
			}
			config = saved
		}
		if w := s.worker; w != nil && w.owner == owner && w.config.BotID == config.BotID {
			w.useStatusCardMode(mode)
		}
	}
	return s.settings(owner, config), nil
}
