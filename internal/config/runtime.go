package config

import (
	"fmt"
	"sync"
	"time"
)

type Snapshot struct {
	Config       *Config
	WebhookToken string
	GitHubToken  string
	LoadedAt     time.Time
}

type Runtime struct {
	path         string
	mu           sync.RWMutex
	cfg          *Config
	webhookToken string
	githubToken  string
	loadedAt     time.Time
}

func LoadRuntime(path string) (*Runtime, error) {
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}

	webhookToken, err := cfg.WebhookToken()
	if err != nil {
		return nil, err
	}

	return &Runtime{
		path:         path,
		cfg:          cfg,
		webhookToken: webhookToken,
		githubToken:  cfg.GitHubToken(),
		loadedAt:     time.Now().UTC(),
	}, nil
}

func (r *Runtime) Snapshot() Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return Snapshot{
		Config:       r.cfg,
		WebhookToken: r.webhookToken,
		GitHubToken:  r.githubToken,
		LoadedAt:     r.loadedAt,
	}
}

func (r *Runtime) Reload() (Snapshot, error) {
	cfg, err := Load(r.path)
	if err != nil {
		return Snapshot{}, fmt.Errorf("reload config: %w", err)
	}

	webhookToken, err := cfg.WebhookToken()
	if err != nil {
		return Snapshot{}, fmt.Errorf("resolve webhook token: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.cfg = cfg
	r.webhookToken = webhookToken
	r.githubToken = cfg.GitHubToken()
	r.loadedAt = time.Now().UTC()

	return Snapshot{
		Config:       r.cfg,
		WebhookToken: r.webhookToken,
		GitHubToken:  r.githubToken,
		LoadedAt:     r.loadedAt,
	}, nil
}
