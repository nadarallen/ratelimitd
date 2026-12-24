// Package config loads and validates YAML configuration and environment
// overrides for ratelimitd.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

const (
	defaultHTTPAddr        = ":8080"
	defaultGRPCAddr        = ":9090"
	defaultShutdownTimeout = 8 * time.Second // below Docker's default 10 s stop grace period
	defaultBackendType     = "redis"
	defaultRedisAddr       = "localhost:6379"
	defaultRedisTimeout    = 50 * time.Millisecond
	defaultRedisPrefix     = "rld"
	defaultMemoryMaxKeys   = 1_000_000
	defaultOnBackendError  = "allow"
	defaultLogLevel        = "info"
)

var policyNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Config holds the full ratelimitd service configuration.
type Config struct {
	Server         ServerConfig   `yaml:"server"`
	Backend        BackendConfig  `yaml:"backend"`
	OnBackendError string         `yaml:"on_backend_error"`
	LogLevel       string         `yaml:"log_level"`
	Policies       []PolicyConfig `yaml:"policies"`
}

// ServerConfig configures network listeners, shutdown, and authentication.
type ServerConfig struct {
	HTTPAddr        string        `yaml:"http_addr"`
	GRPCAddr        string        `yaml:"grpc_addr"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	// APIToken is populated only from RATELIMITD_API_TOKEN.
	APIToken string `yaml:"-"`
}

// BackendConfig selects and configures the rate-limit storage backend.
type BackendConfig struct {
	Type   string       `yaml:"type"`
	Redis  RedisConfig  `yaml:"redis"`
	Memory MemoryConfig `yaml:"memory"`
}

// RedisConfig configures the Redis backend.
type RedisConfig struct {
	Addr string `yaml:"addr"`
	// Password is populated only from RATELIMITD_REDIS_PASSWORD.
	Password  string        `yaml:"-"`
	DB        int           `yaml:"db"`
	Timeout   time.Duration `yaml:"timeout"`
	KeyPrefix string        `yaml:"key_prefix"`
}

// MemoryConfig configures the in-memory backend.
type MemoryConfig struct {
	MaxKeys int `yaml:"max_keys"`
}

// PolicyConfig defines a named rate-limit policy.
type PolicyConfig struct {
	Name      string        `yaml:"name"`
	Algorithm string        `yaml:"algorithm"`
	Rate      int64         `yaml:"rate"`
	Period    time.Duration `yaml:"period"`
	Burst     int64         `yaml:"burst"`
}

// Load reads YAML configuration from path, applies defaults and environment
// overrides via getenv, and validates the resulting Config.
func Load(path string, getenv func(string) string) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // path is an explicit operator config path
	if err != nil {
		return nil, fmt.Errorf("config: open %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)

	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("config: decode %q: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("config: decode %q: multiple YAML documents are not supported", path)
		}
		return nil, fmt.Errorf("config: decode %q: %w", path, err)
	}

	cfg.applyDefaults()
	cfg.applyEnv(getenv)

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.HTTPAddr == "" {
		c.Server.HTTPAddr = defaultHTTPAddr
	}
	if c.Server.GRPCAddr == "" {
		c.Server.GRPCAddr = defaultGRPCAddr
	}
	if c.Server.ShutdownTimeout == 0 {
		c.Server.ShutdownTimeout = defaultShutdownTimeout
	}
	if c.Backend.Type == "" {
		c.Backend.Type = defaultBackendType
	}
	if c.Backend.Redis.Addr == "" {
		c.Backend.Redis.Addr = defaultRedisAddr
	}
	if c.Backend.Redis.Timeout == 0 {
		c.Backend.Redis.Timeout = defaultRedisTimeout
	}
	if c.Backend.Redis.KeyPrefix == "" {
		c.Backend.Redis.KeyPrefix = defaultRedisPrefix
	}
	if c.Backend.Memory.MaxKeys == 0 {
		c.Backend.Memory.MaxKeys = defaultMemoryMaxKeys
	}
	if c.OnBackendError == "" {
		c.OnBackendError = defaultOnBackendError
	}
	if c.LogLevel == "" {
		c.LogLevel = defaultLogLevel
	}
}

func (c *Config) applyEnv(getenv func(string) string) {
	if getenv == nil {
		return
	}
	if v := getenv("RATELIMITD_HTTP_ADDR"); v != "" {
		c.Server.HTTPAddr = v
	}
	if v := getenv("RATELIMITD_GRPC_ADDR"); v != "" {
		c.Server.GRPCAddr = v
	}
	if v := getenv("RATELIMITD_REDIS_ADDR"); v != "" {
		c.Backend.Redis.Addr = v
	}
	if v := getenv("RATELIMITD_REDIS_PASSWORD"); v != "" {
		c.Backend.Redis.Password = v
	}
	if v := getenv("RATELIMITD_API_TOKEN"); v != "" {
		c.Server.APIToken = v
	}
}

// Validate checks that all configuration fields and policies are valid.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config: nil config")
	}
	if c.Server.HTTPAddr == "" {
		return errors.New("config: server.http_addr must not be empty")
	}
	if strings.TrimSpace(c.Server.APIToken) != c.Server.APIToken {
		return errors.New("config: server.api_token (RATELIMITD_API_TOKEN) must not have leading or trailing whitespace")
	}
	if c.Server.ShutdownTimeout <= 0 {
		return fmt.Errorf("config: server.shutdown_timeout (%s) must be > 0", c.Server.ShutdownTimeout)
	}
	switch c.Backend.Type {
	case "redis":
		if c.Backend.Redis.Addr == "" {
			return errors.New("config: backend.redis.addr must not be empty")
		}
		if c.Backend.Redis.DB < 0 {
			return fmt.Errorf("config: backend.redis.db (%d) must be >= 0", c.Backend.Redis.DB)
		}
		if c.Backend.Redis.Timeout <= 0 {
			return fmt.Errorf("config: backend.redis.timeout (%s) must be > 0", c.Backend.Redis.Timeout)
		}
		if c.Backend.Redis.KeyPrefix == "" {
			return errors.New("config: backend.redis.key_prefix must not be empty")
		}
	case "memory":
		if c.Backend.Memory.MaxKeys < 0 {
			return fmt.Errorf("config: backend.memory.max_keys (%d) must be >= 0", c.Backend.Memory.MaxKeys)
		}
		if c.Backend.Redis.Timeout < 0 {
			return fmt.Errorf("config: backend.redis.timeout (%s) must be >= 0", c.Backend.Redis.Timeout)
		}
	default:
		return fmt.Errorf("config: unknown backend.type %q (expected redis or memory)", c.Backend.Type)
	}

	switch c.OnBackendError {
	case "allow", "deny":
	default:
		return fmt.Errorf("config: invalid on_backend_error %q (expected allow or deny)", c.OnBackendError)
	}

	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: invalid log_level %q (expected debug, info, warn, or error)", c.LogLevel)
	}

	_, err := c.parseLimits()
	return err
}

// Limits validates the configured policies and returns them keyed by policy name.
func (c *Config) Limits() (map[string]ratelimit.Limit, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c.parseLimits()
}

func (c *Config) parseLimits() (map[string]ratelimit.Limit, error) {
	if len(c.Policies) == 0 {
		return nil, errors.New("config: at least one policy is required")
	}

	limits := make(map[string]ratelimit.Limit, len(c.Policies))
	for i, p := range c.Policies {
		if !policyNameRE.MatchString(p.Name) {
			return nil, fmt.Errorf("config: policy[%d] invalid name %q", i, p.Name)
		}
		if _, exists := limits[p.Name]; exists {
			return nil, fmt.Errorf("config: duplicate policy name %q", p.Name)
		}
		alg, err := ratelimit.ParseAlgorithm(p.Algorithm)
		if err != nil {
			return nil, fmt.Errorf("config: policy %q: %w", p.Name, err)
		}
		lim := ratelimit.Limit{
			Algorithm: alg,
			Rate:      p.Rate,
			Period:    p.Period,
			Burst:     p.Burst,
		}
		if err := lim.Validate(); err != nil {
			return nil, fmt.Errorf("config: policy %q: %w", p.Name, err)
		}
		limits[p.Name] = lim
	}
	return limits, nil
}
