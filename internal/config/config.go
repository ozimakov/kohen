// Package config defines the operator-scoped configuration (SPEC §12, §16):
// security allow-lists and fail-safe timing that an operator/platform team sets
// at install time, distinct from per-ConfigSync tenant fields.
package config

import (
	"fmt"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// DefaultMaxDegradedDuration bounds how long a ConfigSync may serve last-known-
// good secrets before hard-failing (SPEC R8.11); also used as a general
// fail-safe ceiling.
const DefaultMaxDegradedDuration = 15 * time.Minute

const (
	// DefaultMaxConcurrentReconciles is how many ConfigSyncs are processed at once.
	DefaultMaxConcurrentReconciles = 10
	// DefaultGitTimeout bounds a single git fetch.
	DefaultGitTimeout = 2 * time.Minute
)

// Config is the operator-scoped configuration.
type Config struct {
	// SourceAllowList restricts git source hosts/prefixes (SPEC R-AUTH.3). Empty
	// means "no operator restriction" (per-tenant validation still applies).
	SourceAllowList []string `json:"sourceAllowList,omitempty"`

	// SecretStoreAllowList restricts permissible ExternalSecret secret stores
	// by name (SPEC R-AUTH.4). Empty means no store restriction. Enforced by
	// the apply-if-present manifest guard rails (internal/manifest.Guard).
	SecretStoreAllowList []string `json:"secretStoreAllowList,omitempty"`

	// MaxDegradedDuration bounds degraded (last-known-good) serving (R8.11).
	MaxDegradedDuration metav1.Duration `json:"maxDegradedDuration,omitempty"`

	// AllowInsecureGitTLS permits skipping TLS verification for git (test/dev
	// only, off by default; SPEC R-AUTH.7).
	AllowInsecureGitTLS bool `json:"allowInsecureGitTLS,omitempty"`

	// MaxConcurrentReconciles is how many ConfigSyncs are processed at once. A
	// single git host can use half of them, a namespace all but one (SPEC T10).
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles,omitempty"`

	// GitTimeout bounds a single git fetch, from DNS lookup to checkout.
	GitTimeout metav1.Duration `json:"gitTimeout,omitempty"`
}

// Default returns a Config with documented defaults applied.
func Default() *Config {
	c := &Config{}
	c.applyDefaults()
	return c
}

// Load reads a YAML/JSON config file and applies defaults. An empty path returns
// Default(). Unknown keys are an error: a misspelled allow-list must not silently
// leave the operator unrestricted.
func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading operator config %q: %w", path, err)
	}
	if err := yaml.UnmarshalStrict(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing operator config %q: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.MaxDegradedDuration.Duration == 0 {
		c.MaxDegradedDuration.Duration = DefaultMaxDegradedDuration
	}
	if c.MaxConcurrentReconciles == 0 {
		c.MaxConcurrentReconciles = DefaultMaxConcurrentReconciles
	}
	if c.GitTimeout.Duration == 0 {
		c.GitTimeout.Duration = DefaultGitTimeout
	}
}

func (c *Config) validate() error {
	switch {
	case c.MaxDegradedDuration.Duration < 0:
		return fmt.Errorf("maxDegradedDuration must be positive")
	case c.MaxConcurrentReconciles < 0:
		return fmt.Errorf("maxConcurrentReconciles must be positive")
	case c.GitTimeout.Duration < 0:
		return fmt.Errorf("gitTimeout must be positive")
	}
	return nil
}
