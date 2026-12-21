package config

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMain sets a valid, non-placeholder LETTUCE_ADMIN_API_KEY for the whole
// config test binary. The BG-30 boot secret gate (config.Load -> ValidateBootSecrets)
// makes an EMPTY admin key fatal in every posture, and clearLettuceEnv deliberately
// does NOT clear this variable, so every existing Load()-based test keeps passing
// without carrying its own admin-key fixture. It sets NOTHING else — the signing
// posture stays whatever the environment provides (production unless a test or the
// CI job sets LETTUCE_SIGNING_KEY_AUTOGEN), so posture-dependent tests set it
// explicitly (see secrets_test.go).
func TestMain(m *testing.M) {
	os.Setenv("LETTUCE_ADMIN_API_KEY", strings.Repeat("A", 44))
	os.Exit(m.Run())
}

// parseIP parses s into a net.IP, failing the test on error.
func parseIP(t *testing.T, s string) net.IP {
	t.Helper()
	ip := net.ParseIP(s)
	if ip == nil {
		t.Fatalf("parseIP: invalid %q", s)
	}
	return ip
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	// Auto-inject head.name if not present so existing tests pass
	// after head.name became required.
	if !strings.Contains(content, "head:") && !strings.Contains(content, "{{{") {
		if strings.TrimSpace(content) == "{}" {
			content = "head: { name: \"test\" }"
		} else {
			content += "\nhead: { name: \"test\" }\n"
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "lettuce.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// minimalConfig is the smallest valid config (head.name is required).
const minimalConfig = `head: { name: "test" }`

func clearLettuceEnv(t *testing.T) {
	t.Helper()
	envVars := []string{
		"LETTUCE_SERVER_HTTP_ADDR", "LETTUCE_SERVER_GRPC_ADDR", "LETTUCE_CORS_ORIGINS",
		"LETTUCE_TRUSTED_PROXIES",
		"LETTUCE_DB_HOST", "LETTUCE_DB_PORT", "LETTUCE_DB_DATABASE",
		"LETTUCE_DB_USER", "LETTUCE_DB_PASSWORD", "LETTUCE_DB_SSL_MODE",
		"LETTUCE_DB_MAX_CONNS", "LETTUCE_DB_MIN_CONNS",
		"LETTUCE_DB_MAX_CONN_LIFETIME", "LETTUCE_DB_MAX_CONN_IDLE_TIME",
		"LETTUCE_LOG_LEVEL", "LETTUCE_LOG_FORMAT",
		"LETTUCE_TLS_CERT_FILE", "LETTUCE_TLS_KEY_FILE", "LETTUCE_TLS_CA_FILE",
		"LETTUCE_SIGNING_PRIVATE_KEY_PATH",
		"LETTUCE_HEAD_NAME", "LETTUCE_HEAD_DESCRIPTION", "LETTUCE_HEAD_URL",
		"LETTUCE_HEAD_INSTANCE_ID", "LETTUCE_REDIS_URL", "LETTUCE_REPLAY_FAIL_MODE",
		"LETTUCE_HEAD_CLAIM_LEASE_SECONDS",
		"LETTUCE_HEAD_DID_BINDING_ENABLED", "LETTUCE_HEAD_DID_RESOLVER_URL",
		"LETTUCE_HEAD_DID_RECHECK_TTL_SECONDS", "LETTUCE_HEAD_DID_RECHECK_INTERVAL_SECONDS",
		"LETTUCE_HEAD_DID_STALE_AFTER_FAILURES", "LETTUCE_HEAD_DID_ROTATION_FREEZE_HOURS",
		"LETTUCE_HEAD_DID_BINDING_COLLECTION",
		"LETTUCE_HEAD_TRUST_GATE_ENABLED", "LETTUCE_HEAD_TRUST_MIN_CORROBORATORS",
		"LETTUCE_HEAD_TRUST_FLOOR",
		"LETTUCE_HEAD_STANDING_BACKPRESSURE_ENABLED", "LETTUCE_HEAD_STANDING_PROBATION_RATE",
		"LETTUCE_HEAD_STANDING_OK_RATE", "LETTUCE_HEAD_STANDING_BENCH_RATE",
		"LETTUCE_HEAD_STANDING_MIN_SAMPLE", "LETTUCE_HEAD_STANDING_BENCH_MINUTES",
		"LETTUCE_HEAD_REGISTRATION_CAP_ENABLED", "LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY",
		"LETTUCE_HEAD_REGISTRATION_POW_ENABLED", "LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS",
		"LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS",
		"LETTUCE_HEAD_HOST_CAP_PER_ACCOUNT", "LETTUCE_HEAD_HOST_CAP_ACTIVE_DAYS",
		"LETTUCE_HEAD_REQUIRE_RESULT_COMPARISON",
		"LETTUCE_HEAD_DISPATCH_SHUFFLE_SEED",
	}
	for _, e := range envVars {
		if orig, ok := os.LookupEnv(e); ok {
			t.Cleanup(func() { os.Setenv(e, orig) })
		} else {
			t.Cleanup(func() { os.Unsetenv(e) })
		}
		os.Unsetenv(e)
	}
}

func TestLoadValidConfig(t *testing.T) {
	clearLettuceEnv(t)
	// This fixture uses a short DB password on a public host, which the BG-30 boot
	// secret gate flags. It exercises config PARSING, not the secret posture, so pin
	// the dev posture explicitly (the gate then warns instead of failing).
	t.Setenv("LETTUCE_SIGNING_KEY_AUTOGEN", "true")
	path := writeTestConfig(t, `
server:
  http_addr: ":3000"
  grpc_addr: ":4000"
database:
  host: "db.example.com"
  port: 5433
  database: "mydb"
  user: "myuser"
  password: "secret"
  ssl_mode: "require"
  max_conns: 10
  min_conns: 2
  max_conn_lifetime: "2h"
  max_conn_idle_time: "15m"
log:
  level: "debug"
  format: "text"
head:
  name: "test-server"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.HTTPAddr != ":3000" {
		t.Errorf("HTTPAddr = %q, want %q", cfg.Server.HTTPAddr, ":3000")
	}
	if cfg.Server.GRPCAddr != ":4000" {
		t.Errorf("GRPCAddr = %q, want %q", cfg.Server.GRPCAddr, ":4000")
	}
	if cfg.Database.Host != "db.example.com" {
		t.Errorf("Database.Host = %q, want %q", cfg.Database.Host, "db.example.com")
	}
	if cfg.Database.Port != 5433 {
		t.Errorf("Database.Port = %d, want %d", cfg.Database.Port, 5433)
	}
	if cfg.Database.Password != "secret" {
		t.Errorf("Database.Password = %q, want %q", cfg.Database.Password, "secret")
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("Log.Level = %q, want %q", cfg.Log.Level, "debug")
	}
	if cfg.Log.Format != "text" {
		t.Errorf("Log.Format = %q, want %q", cfg.Log.Format, "text")
	}
}

func TestLoadMissingFile(t *testing.T) {
	clearLettuceEnv(t)
	_, err := Load("/nonexistent/path/lettuce.yaml")
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

func TestLoadInvalidYAML(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `{{{invalid yaml!!!`)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for invalid YAML, got nil")
	}
}

func TestDefaults(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tests := []struct {
		name string
		got  interface{}
		want interface{}
	}{
		{"Server.HTTPAddr", cfg.Server.HTTPAddr, ":8080"},
		{"Server.GRPCAddr", cfg.Server.GRPCAddr, ":9090"},
		{"Database.Host", cfg.Database.Host, "localhost"},
		{"Database.Port", cfg.Database.Port, 5432},
		{"Database.Database", cfg.Database.Database, "lettuce"},
		{"Database.User", cfg.Database.User, "lettuce"},
		{"Database.SSLMode", cfg.Database.SSLMode, "prefer"},
		{"Database.MaxConns", cfg.Database.MaxConns, 25},
		{"Database.MinConns", cfg.Database.MinConns, 5},
		{"Database.MaxConnLifetime", cfg.Database.MaxConnLifetime, "1h"},
		{"Database.MaxConnIdleTime", cfg.Database.MaxConnIdleTime, "30m"},
		{"Log.Level", cfg.Log.Level, "info"},
		{"Log.Format", cfg.Log.Format, "json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("%s = %v, want %v", tt.name, tt.got, tt.want)
			}
		})
	}
}

func TestEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `
database:
  password: "yaml-password"
  port: 5432
log:
  level: "info"
`)
	t.Setenv("LETTUCE_DB_PASSWORD", "env-password")
	t.Setenv("LETTUCE_DB_PORT", "9999")
	t.Setenv("LETTUCE_LOG_LEVEL", "debug")
	t.Setenv("LETTUCE_SERVER_HTTP_ADDR", ":7070")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Database.Password != "env-password" {
		t.Errorf("Password = %q, want %q", cfg.Database.Password, "env-password")
	}
	if cfg.Database.Port != 9999 {
		t.Errorf("Port = %d, want %d", cfg.Database.Port, 9999)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("Log.Level = %q, want %q", cfg.Log.Level, "debug")
	}
	if cfg.Server.HTTPAddr != ":7070" {
		t.Errorf("HTTPAddr = %q, want %q", cfg.Server.HTTPAddr, ":7070")
	}
}

func TestEnvOverrideInvalidPort(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_DB_PORT", "abc")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for non-numeric LETTUCE_DB_PORT, got nil")
	}
}

func TestEnvOverrideInvalidMaxConns(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_DB_MAX_CONNS", "xyz")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for non-numeric LETTUCE_DB_MAX_CONNS, got nil")
	}
}

func TestEnvOverrideConnLifetime(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_DB_MAX_CONN_LIFETIME", "2h")
	t.Setenv("LETTUCE_DB_MAX_CONN_IDLE_TIME", "45m")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Database.MaxConnLifetime != "2h" {
		t.Errorf("MaxConnLifetime = %q, want %q", cfg.Database.MaxConnLifetime, "2h")
	}
	if cfg.Database.MaxConnIdleTime != "45m" {
		t.Errorf("MaxConnIdleTime = %q, want %q", cfg.Database.MaxConnIdleTime, "45m")
	}
}

func TestValidation(t *testing.T) {
	clearLettuceEnv(t)

	tests := []struct {
		name    string
		config  string
		wantErr bool
	}{
		{
			name:    "port zero gets defaulted",
			config:  `database: { port: 0, password: "x" }`,
			wantErr: false,
		},
		{
			name:    "invalid port negative",
			config:  `database: { port: -1, password: "x" }`,
			wantErr: true,
		},
		{
			name:    "invalid port too high",
			config:  `database: { port: 70000, password: "x" }`,
			wantErr: true,
		},
		{
			name:    "max_conns negative",
			config:  `database: { password: "x", max_conns: -1 }`,
			wantErr: true,
		},
		{
			name:    "min_conns greater than max_conns",
			config:  `database: { password: "x", max_conns: 5, min_conns: 10 }`,
			wantErr: true,
		},
		{
			name:    "invalid log level",
			config:  `log: { level: "verbose" }`,
			wantErr: true,
		},
		{
			name:    "invalid log format",
			config:  `log: { format: "xml" }`,
			wantErr: true,
		},
		{
			name:    "invalid ssl mode",
			config:  `database: { password: "x", ssl_mode: "bogus" }`,
			wantErr: true,
		},
		{
			name:    "invalid max_conn_lifetime duration",
			config:  `database: { password: "x", max_conn_lifetime: "not-a-duration" }`,
			wantErr: true,
		},
		{
			name:    "invalid max_conn_idle_time duration",
			config:  `database: { password: "x", max_conn_idle_time: "nope" }`,
			wantErr: true,
		},
		{
			name:    "tls cert without key",
			config:  `tls: { cert_file: "/path/cert.pem" }`,
			wantErr: true,
		},
		{
			name:    "tls key without cert",
			config:  `tls: { key_file: "/path/key.pem" }`,
			wantErr: true,
		},
		{
			name:    "valid tls both set",
			config:  "tls: { cert_file: \"/path/cert.pem\", key_file: \"/path/key.pem\" }\nhead: { name: \"test\" }",
			wantErr: false,
		},
		{
			name:    "valid tls both empty",
			config:  minimalConfig,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearLettuceEnv(t)
			path := writeTestConfig(t, tt.config)
			_, err := Load(path)
			if (err != nil) != tt.wantErr {
				t.Errorf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestDatabaseURL(t *testing.T) {
	cfg := DatabaseConfig{
		Host:     "db.example.com",
		Port:     5433,
		Database: "mydb",
		User:     "myuser",
		Password: "s3cret",
		SSLMode:  "require",
	}
	got := cfg.DatabaseURL()
	want := "postgres://myuser:s3cret@db.example.com:5433/mydb?sslmode=require"
	if got != want {
		t.Errorf("DatabaseURL() = %q, want %q", got, want)
	}
}

func TestDatabaseURLSpecialChars(t *testing.T) {
	cfg := DatabaseConfig{
		Host:     "localhost",
		Port:     5432,
		Database: "lettuce",
		User:     "lettuce",
		Password: "p@ss:word/special",
		SSLMode:  "prefer",
	}
	got := cfg.DatabaseURL()
	parsed, err := url.Parse(got)
	if err != nil || parsed.User == nil {
		t.Fatal("expected a valid database URL with user information")
	}
	password, ok := parsed.User.Password()
	if !ok || password != cfg.Password || parsed.User.Username() != cfg.User {
		t.Fatal("database credentials did not survive URL encoding")
	}
	if parsed.String() != got {
		t.Fatal("database URL does not use canonical escaping")
	}
	parsed.User = nil
	if parsed.String() != "postgres://"+cfg.Host+":5432/lettuce?sslmode=prefer" {
		t.Fatal("unexpected database URL structure")
	}
}

func TestLoadExampleConfig(t *testing.T) {
	clearLettuceEnv(t)
	cfg, err := Load("../../lettuce.yaml.example")
	if err != nil {
		t.Fatalf("failed to load example config: %v", err)
	}
	if cfg.Server.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want %q", cfg.Server.HTTPAddr, ":8080")
	}
	if cfg.Database.Port != 5432 {
		t.Errorf("Port = %d, want %d", cfg.Database.Port, 5432)
	}
}

func TestHeadConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid config with all fields",
			cfg: HeadConfig{
				Name:               "My Head",
				Description:        "A test head",
				URL:                "https://example.com",
				DefaultLeafWeights: map[string]int{"prime-gap": 10, "protein-fold": 5},
			},
			wantErr: false,
		},
		{
			name: "valid config name only",
			cfg: HeadConfig{
				Name: "Minimal Head",
			},
			wantErr: false,
		},
		{
			name: "valid config with URL no weights",
			cfg: HeadConfig{
				Name: "Head With URL",
				URL:  "https://example.com:8080/path",
			},
			wantErr: false,
		},
		{
			name: "valid config with empty weights map",
			cfg: HeadConfig{
				Name:               "Head Empty Weights",
				DefaultLeafWeights: map[string]int{},
			},
			wantErr: false,
		},
		{
			name: "valid config with nil weights",
			cfg: HeadConfig{
				Name:               "Head Nil Weights",
				DefaultLeafWeights: nil,
			},
			wantErr: false,
		},
		{
			name:    "missing name",
			cfg:     HeadConfig{},
			wantErr: true,
			errMsg:  "head.name is required",
		},
		{
			name: "empty name",
			cfg: HeadConfig{
				Name: "",
				URL:  "https://example.com",
			},
			wantErr: true,
			errMsg:  "head.name is required",
		},
		{
			name: "invalid URL no scheme",
			cfg: HeadConfig{
				Name: "Bad URL Head",
				URL:  "example.com",
			},
			wantErr: true,
			errMsg:  "head.url must include scheme and host",
		},
		{
			name: "invalid URL scheme only",
			cfg: HeadConfig{
				Name: "Scheme Only Head",
				URL:  "https://",
			},
			wantErr: true,
			errMsg:  "head.url must include scheme and host",
		},
		{
			name: "invalid URL no host",
			cfg: HeadConfig{
				Name: "No Host Head",
				URL:  "file:///path/to/file",
			},
			wantErr: true,
			errMsg:  "head.url must include scheme and host",
		},
		{
			name: "no URL passes",
			cfg: HeadConfig{
				Name: "No URL Head",
				URL:  "",
			},
			wantErr: false,
		},
		{
			name: "weight value of zero",
			cfg: HeadConfig{
				Name:               "Zero Weight Head",
				DefaultLeafWeights: map[string]int{"prime-gap": 0},
			},
			wantErr: true,
			errMsg:  "must be > 0, got 0",
		},
		{
			name: "weight value negative",
			cfg: HeadConfig{
				Name:               "Negative Weight Head",
				DefaultLeafWeights: map[string]int{"prime-gap": -1},
			},
			wantErr: true,
			errMsg:  "must be > 0, got -1",
		},
		{
			name: "one valid one invalid weight",
			cfg: HeadConfig{
				Name:               "Mixed Weights Head",
				DefaultLeafWeights: map[string]int{"good-leaf": 5, "bad-leaf": 0},
			},
			wantErr: true,
			errMsg:  "must be > 0, got 0",
		},
		{
			name: "large valid weight",
			cfg: HeadConfig{
				Name:               "Big Weight Head",
				DefaultLeafWeights: map[string]int{"prime-gap": 1000000},
			},
			wantErr: false,
		},
		{
			name: "valid layer-1 dispatch knobs",
			cfg: HeadConfig{
				Name:                    "L1 Head",
				MaxBatchPerRequest:      8,
				MinRetryDelaySeconds:    30,
				MaxRetryDelaySeconds:    900,
				RetryDelayJitterPct:     0.20,
				TargetRequestRatePerSec: 500,
				LeaseSeconds:            900,
			},
			wantErr: false,
		},
		{
			name: "max_retry_delay at stale threshold rejected",
			cfg: HeadConfig{
				Name:                 "Stale Delay Head",
				MaxRetryDelaySeconds: 1800,
			},
			wantErr: true,
			errMsg:  "max_retry_delay_seconds must be < 1800",
		},
		{
			name: "lease above former stale threshold accepted (no upper bound)",
			cfg: HeadConfig{
				Name:         "Long Lease Head",
				LeaseSeconds: 100000,
			},
			wantErr: false,
		},
		{
			name: "min greater than max retry delay rejected",
			cfg: HeadConfig{
				Name:                 "Inverted Delay Head",
				MinRetryDelaySeconds: 600,
				MaxRetryDelaySeconds: 300,
			},
			wantErr: true,
			errMsg:  "min_retry_delay_seconds",
		},
		{
			name: "valid min_send_interval below max retry delay",
			cfg: HeadConfig{
				Name:                   "Send Floor Head",
				MinSendIntervalSeconds: 30,
				MaxRetryDelaySeconds:   900,
			},
			wantErr: false,
		},
		{
			name: "negative min_send_interval is the disable sentinel (valid)",
			cfg: HeadConfig{
				Name:                   "Disabled Send Floor Head",
				MinSendIntervalSeconds: -1,
			},
			wantErr: false,
		},
		{
			name: "min_send_interval above max retry delay rejected",
			cfg: HeadConfig{
				Name:                   "Excessive Send Floor Head",
				MinSendIntervalSeconds: 1000,
				MaxRetryDelaySeconds:   900,
			},
			wantErr: true,
			errMsg:  "must be <= max_retry_delay_seconds",
		},
		{
			name: "jitter pct >= 1 rejected",
			cfg: HeadConfig{
				Name:                "Bad Jitter Head",
				RetryDelayJitterPct: 1.0,
			},
			wantErr: true,
			errMsg:  "retry_delay_jitter_pct must be in [0, 1)",
		},
		{
			name: "negative max batch rejected",
			cfg: HeadConfig{
				Name:               "Neg Batch Head",
				MaxBatchPerRequest: -1,
			},
			wantErr: true,
			errMsg:  "max_batch_per_request must be >= 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("HeadConfig.Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if got := err.Error(); !contains(got, tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", got, tt.errMsg)
				}
			}
		})
	}
}

func TestHeadEffectiveDispatchDefaults(t *testing.T) {
	// Zero-valued HeadConfig yields the documented dispatch defaults. The
	// max-batch ceiling was raised to 64 in Layer 2 (a safety ceiling, not the
	// limiter) so short-unit leafs can fill their work_buffer_hours.
	var h HeadConfig
	if got := h.EffectiveMaxBatch(); got != 64 {
		t.Errorf("EffectiveMaxBatch() = %d, want 64", got)
	}
	if got := h.EffectiveMinRetryDelaySeconds(); got != 30 {
		t.Errorf("EffectiveMinRetryDelaySeconds() = %d, want 30", got)
	}
	if got := h.EffectiveMaxRetryDelaySeconds(); got != 900 {
		t.Errorf("EffectiveMaxRetryDelaySeconds() = %d, want 900", got)
	}
	if got := h.EffectiveRetryDelayJitterPct(); got != 0.20 {
		t.Errorf("EffectiveRetryDelayJitterPct() = %v, want 0.20", got)
	}
	if got := h.EffectiveTargetRequestRatePerSec(); got != 500 {
		t.Errorf("EffectiveTargetRequestRatePerSec() = %v, want 500", got)
	}
	if got := h.EffectiveLeaseSeconds(); got != 900 {
		t.Errorf("EffectiveLeaseSeconds() = %d, want 900", got)
	}
	if got := h.EffectiveMinSendIntervalSeconds(); got != 30 {
		t.Errorf("EffectiveMinSendIntervalSeconds() = %d, want 30 (enabled by default)", got)
	}
	// A negative value is the explicit disable sentinel.
	if got := (HeadConfig{MinSendIntervalSeconds: -1}).EffectiveMinSendIntervalSeconds(); got != 0 {
		t.Errorf("EffectiveMinSendIntervalSeconds(-1) = %d, want 0 (disabled)", got)
	}
	// The default floor is clamped to never exceed the effective max retry delay.
	if got := (HeadConfig{MaxRetryDelaySeconds: 20}).EffectiveMinSendIntervalSeconds(); got != 20 {
		t.Errorf("EffectiveMinSendIntervalSeconds() with max_retry=20 = %d, want 20 (clamped)", got)
	}

	// Non-zero values are returned verbatim.
	h2 := HeadConfig{
		MaxBatchPerRequest:      4,
		MinRetryDelaySeconds:    10,
		MaxRetryDelaySeconds:    600,
		RetryDelayJitterPct:     0.1,
		TargetRequestRatePerSec: 250,
		LeaseSeconds:            300,
		MinSendIntervalSeconds:  15,
	}
	if got := h2.EffectiveMinSendIntervalSeconds(); got != 15 {
		t.Errorf("EffectiveMinSendIntervalSeconds() = %d, want 15", got)
	}
	if got := h2.EffectiveMaxBatch(); got != 4 {
		t.Errorf("EffectiveMaxBatch() = %d, want 4", got)
	}
	if got := h2.EffectiveLeaseSeconds(); got != 300 {
		t.Errorf("EffectiveLeaseSeconds() = %d, want 300", got)
	}
	if got := h2.EffectiveTargetRequestRatePerSec(); got != 250 {
		t.Errorf("EffectiveTargetRequestRatePerSec() = %v, want 250", got)
	}
}

func TestDispatchShuffleSeedSetting(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "test", dispatch_shuffle_seed: " from-file " }`)
	for raw, want := range map[string]string{"": "from-file", "  ": "", " override ": "override"} {
		t.Setenv("LETTUCE_HEAD_DISPATCH_SHUFFLE_SEED", raw)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Head.EffectiveDispatchShuffleSeed(); got != want {
			t.Errorf("seed override %q gave %q, want %q", raw, got, want)
		}
	}
}

func TestHeadDispatchEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_MAX_BATCH_PER_REQUEST", "5")
	t.Setenv("LETTUCE_HEAD_MIN_RETRY_DELAY_SECONDS", "15")
	t.Setenv("LETTUCE_HEAD_MAX_RETRY_DELAY_SECONDS", "600")
	t.Setenv("LETTUCE_HEAD_RETRY_DELAY_JITTER_PCT", "0.1")
	t.Setenv("LETTUCE_HEAD_TARGET_REQUEST_RATE_PER_SEC", "250")
	t.Setenv("LETTUCE_HEAD_LEASE_SECONDS", "450")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Head.MaxBatchPerRequest != 5 {
		t.Errorf("MaxBatchPerRequest = %d, want 5", cfg.Head.MaxBatchPerRequest)
	}
	if cfg.Head.MinRetryDelaySeconds != 15 {
		t.Errorf("MinRetryDelaySeconds = %d, want 15", cfg.Head.MinRetryDelaySeconds)
	}
	if cfg.Head.MaxRetryDelaySeconds != 600 {
		t.Errorf("MaxRetryDelaySeconds = %d, want 600", cfg.Head.MaxRetryDelaySeconds)
	}
	if cfg.Head.RetryDelayJitterPct != 0.1 {
		t.Errorf("RetryDelayJitterPct = %v, want 0.1", cfg.Head.RetryDelayJitterPct)
	}
	if cfg.Head.TargetRequestRatePerSec != 250 {
		t.Errorf("TargetRequestRatePerSec = %v, want 250", cfg.Head.TargetRequestRatePerSec)
	}
	if cfg.Head.LeaseSeconds != 450 {
		t.Errorf("LeaseSeconds = %d, want 450", cfg.Head.LeaseSeconds)
	}
}

// TestHeadMaxInflightPerCore: the in-flight ceiling's copies per core default to 2 when
// unset, a set value (negative = scaling off) is returned verbatim, and the env override
// threads through Load.
func TestHeadMaxInflightPerCore(t *testing.T) {
	if got := (HeadConfig{}).EffectiveMaxInflightPerCore(); got != 2 {
		t.Errorf("EffectiveMaxInflightPerCore() = %d, want 2 (default)", got)
	}
	if got := (HeadConfig{MaxInflightPerCore: 4}).EffectiveMaxInflightPerCore(); got != 4 {
		t.Errorf("EffectiveMaxInflightPerCore(4) = %d, want 4", got)
	}
	if got := (HeadConfig{MaxInflightPerCore: -1}).EffectiveMaxInflightPerCore(); got != -1 {
		t.Errorf("EffectiveMaxInflightPerCore(-1) = %d, want -1 (scaling off, verbatim)", got)
	}

	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_MAX_INFLIGHT_PER_CORE", "-1")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Head.MaxInflightPerCore != -1 {
		t.Errorf("MaxInflightPerCore = %d, want -1 from env", cfg.Head.MaxInflightPerCore)
	}
	t.Setenv("LETTUCE_HEAD_MAX_INFLIGHT_PER_CORE", "two")
	if _, err := Load(path); err == nil {
		t.Error("Load() with a non-integer LETTUCE_HEAD_MAX_INFLIGHT_PER_CORE: want an error")
	}
}

// TestHeadMaintenanceAdmissionCap exercises the FIX-4 maintenance-admission knob:
// the Effective accessor returns 0 to derive (default and negative), a positive
// value verbatim; the env override threads through Load; Validate rejects negative.
func TestHeadMaintenanceAdmissionCap(t *testing.T) {
	var zero HeadConfig
	if got := zero.EffectiveMaintenanceAdmissionCap(); got != 0 {
		t.Errorf("zero MaintenanceAdmissionCap should derive (return 0), got %d", got)
	}
	neg := HeadConfig{MaintenanceAdmissionCap: -1}
	if got := neg.EffectiveMaintenanceAdmissionCap(); got != 0 {
		t.Errorf("negative MaintenanceAdmissionCap should return 0 to derive, got %d", got)
	}
	pos := HeadConfig{MaintenanceAdmissionCap: 7}
	if got := pos.EffectiveMaintenanceAdmissionCap(); got != 7 {
		t.Errorf("explicit MaintenanceAdmissionCap should be returned verbatim, got %d", got)
	}

	// Validate rejects a negative value.
	bad := HeadConfig{Name: "x", MaintenanceAdmissionCap: -5}
	if err := bad.Validate(); err == nil {
		t.Errorf("Validate should reject negative maintenance_admission_cap")
	}

	// Env override threads through Load.
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_MAINTENANCE_ADMISSION_CAP", "9")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Head.MaintenanceAdmissionCap != 9 {
		t.Errorf("MaintenanceAdmissionCap = %d, want 9", cfg.Head.MaintenanceAdmissionCap)
	}
}

// TestHeadScaleOutDefaults exercises the Layer 3 Effective accessors on a
// zero-valued HeadConfig: claim lease defaults to 120, replay fail-mode defaults
// to "open" (fail-open), and EffectiveInstanceID generates a fresh UUID each call
// when InstanceID is unset.
func TestHeadScaleOutDefaults(t *testing.T) {
	var h HeadConfig
	if got := h.EffectiveClaimLeaseSeconds(); got != 120 {
		t.Errorf("EffectiveClaimLeaseSeconds() = %d, want 120", got)
	}
	if got := h.EffectiveReplayFailMode(); got != "open" {
		t.Errorf("EffectiveReplayFailMode() = %q, want %q", got, "open")
	}
	if !h.ReplayFailsOpen() {
		t.Error("ReplayFailsOpen() = false, want true by default")
	}

	// Unset InstanceID auto-generates and is non-nil; two calls differ.
	id1 := h.EffectiveInstanceID()
	id2 := h.EffectiveInstanceID()
	if id1 == uuid.Nil {
		t.Error("EffectiveInstanceID() returned the nil UUID for unset InstanceID")
	}
	if id1 == id2 {
		t.Error("EffectiveInstanceID() should generate a fresh UUID each call when InstanceID is unset")
	}

	// A configured InstanceID is parsed and returned verbatim.
	fixed := "11111111-1111-1111-1111-111111111111"
	h2 := HeadConfig{InstanceID: fixed}
	if got := h2.EffectiveInstanceID().String(); got != fixed {
		t.Errorf("EffectiveInstanceID() = %q, want %q", got, fixed)
	}

	// Explicit claim lease + fail mode returned verbatim.
	h3 := HeadConfig{ClaimLeaseSeconds: 60, ReplayFailMode: "closed"}
	if got := h3.EffectiveClaimLeaseSeconds(); got != 60 {
		t.Errorf("EffectiveClaimLeaseSeconds() = %d, want 60", got)
	}
	if got := h3.EffectiveReplayFailMode(); got != "closed" {
		t.Errorf("EffectiveReplayFailMode() = %q, want %q", got, "closed")
	}
	if h3.ReplayFailsOpen() {
		t.Error("ReplayFailsOpen() = true for closed mode, want false")
	}
}

// TestHeadScaleOutValidate covers the Layer 3 Validate rules: instance_id must
// be a UUID; replay_fail_mode must be open|closed; claim_lease_seconds must
// satisfy the flush-cadence floor and stay below lease_seconds.
func TestHeadScaleOutValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid scale-out knobs",
			cfg:     HeadConfig{Name: "x", InstanceID: "22222222-2222-2222-2222-222222222222", ReplayFailMode: "closed", ClaimLeaseSeconds: 120},
			wantErr: false,
		},
		{
			name:    "empty scale-out knobs ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name:    "invalid instance id",
			cfg:     HeadConfig{Name: "x", InstanceID: "not-a-uuid"},
			wantErr: true,
			errMsg:  "head.instance_id must be a valid UUID",
		},
		{
			name:    "invalid replay fail mode",
			cfg:     HeadConfig{Name: "x", ReplayFailMode: "halfopen"},
			wantErr: true,
			errMsg:  "head.replay_fail_mode must be",
		},
		{
			name:    "negative claim lease",
			cfg:     HeadConfig{Name: "x", ClaimLeaseSeconds: -1},
			wantErr: true,
			errMsg:  "claim_lease_seconds must be >= 0",
		},
		{
			name:    "claim lease below 5s floor",
			cfg:     HeadConfig{Name: "x", ClaimLeaseSeconds: 4},
			wantErr: true,
			errMsg:  "is too short",
		},
		{
			name:    "claim lease below 10x flush floor",
			cfg:     HeadConfig{Name: "x", ClaimLeaseSeconds: 5, FlushIntervalMs: 1000},
			wantErr: true,
			errMsg:  "is too short",
		},
		{
			name:    "claim lease not below volunteer lease",
			cfg:     HeadConfig{Name: "x", ClaimLeaseSeconds: 900, LeaseSeconds: 900},
			wantErr: true,
			errMsg:  "must be < lease_seconds",
		},
		{
			name:    "claim lease just below volunteer lease",
			cfg:     HeadConfig{Name: "x", ClaimLeaseSeconds: 120, LeaseSeconds: 300},
			wantErr: false,
		},
		{
			// HARDENING 1: claim_lease_seconds is UNSET (defaults to 120) but a
			// small explicit lease_seconds makes the DEFAULTED claim lease (120)
			// >= the reservation lease. The old guard (raw ClaimLeaseSeconds > 0)
			// skipped this and silently violated the invariant; Validate must now
			// compare EFFECTIVE values and reject it.
			name:    "default claim lease vs small explicit lease rejected",
			cfg:     HeadConfig{Name: "x", LeaseSeconds: 60},
			wantErr: true,
			errMsg:  "must be < lease_seconds",
		},
		{
			// Boundary: default claim lease (120) equal to an explicit lease (120)
			// is still a violation — the claim lease must be STRICTLY below.
			name:    "default claim lease equal to explicit lease rejected",
			cfg:     HeadConfig{Name: "x", LeaseSeconds: 120},
			wantErr: true,
			errMsg:  "must be < lease_seconds",
		},
		{
			// Both unset: defaulted claim lease (120) < defaulted reservation
			// lease (900) — the common production-default path stays valid.
			name:    "both leases unset uses defaults ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestHeadScaleOutEnvOverrides threads the Layer 3 env knobs through Load.
func TestHeadScaleOutEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_INSTANCE_ID", "33333333-3333-3333-3333-333333333333")
	t.Setenv("LETTUCE_REDIS_URL", "redis://redis:6379")
	t.Setenv("LETTUCE_REPLAY_FAIL_MODE", "closed")
	t.Setenv("LETTUCE_HEAD_CLAIM_LEASE_SECONDS", "90")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Head.InstanceID != "33333333-3333-3333-3333-333333333333" {
		t.Errorf("InstanceID = %q, unexpected", cfg.Head.InstanceID)
	}
	if cfg.Head.RedisURL != "redis://redis:6379" {
		t.Errorf("RedisURL = %q, unexpected", cfg.Head.RedisURL)
	}
	if cfg.Head.ReplayFailMode != "closed" {
		t.Errorf("ReplayFailMode = %q, want closed", cfg.Head.ReplayFailMode)
	}
	if cfg.Head.ClaimLeaseSeconds != 90 {
		t.Errorf("ClaimLeaseSeconds = %d, want 90", cfg.Head.ClaimLeaseSeconds)
	}
}

func TestHeadEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_NAME", "from-env")
	t.Setenv("LETTUCE_HEAD_DESCRIPTION", "env description")
	t.Setenv("LETTUCE_HEAD_URL", "https://example.com")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Head.Name != "from-env" {
		t.Errorf("Head.Name = %q, want %q", cfg.Head.Name, "from-env")
	}
	if cfg.Head.Description != "env description" {
		t.Errorf("Head.Description = %q, want %q", cfg.Head.Description, "env description")
	}
	if cfg.Head.URL != "https://example.com" {
		t.Errorf("Head.URL = %q, want %q", cfg.Head.URL, "https://example.com")
	}
}

func TestTrustedProxiesEnvOverrideAndParse(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_TRUSTED_PROXIES", "10.0.0.0/8, 172.16.0.0/12 , 192.168.1.5")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.TrustedProxies != "10.0.0.0/8, 172.16.0.0/12 , 192.168.1.5" {
		t.Errorf("TrustedProxies = %q, unexpected", cfg.Server.TrustedProxies)
	}

	nets, err := cfg.Server.ParsedTrustedProxies()
	if err != nil {
		t.Fatalf("ParsedTrustedProxies error: %v", err)
	}
	if len(nets) != 3 {
		t.Fatalf("expected 3 parsed networks, got %d", len(nets))
	}

	// Bare IP should have become a /32.
	if ones, _ := nets[2].Mask.Size(); ones != 32 {
		t.Errorf("bare IP should be /32, got /%d", ones)
	}

	// Sanity: 10.1.2.3 is contained by the first CIDR.
	if !nets[0].Contains(parseIP(t, "10.1.2.3")) {
		t.Error("10.0.0.0/8 should contain 10.1.2.3")
	}
}

func TestTrustedProxiesEmptyIsNil(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	nets, err := cfg.Server.ParsedTrustedProxies()
	if err != nil {
		t.Fatalf("ParsedTrustedProxies error: %v", err)
	}
	if len(nets) != 0 {
		t.Errorf("empty trusted_proxies should yield no networks, got %d", len(nets))
	}
}

func TestTrustedProxiesInvalidFailsValidation(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_TRUSTED_PROXIES", "not-a-cidr")
	if _, err := Load(path); err == nil {
		t.Fatal("expected validation error for invalid trusted_proxies, got nil")
	}
}

// TestDIDBindingDefaults verifies the Effective accessors on a zero-valued
// HeadConfig return the documented DID identity-binding defaults, and that
// DIDBindingEnabled is off by default.
func TestDIDBindingDefaults(t *testing.T) {
	var h HeadConfig
	if h.DIDBindingEnabled {
		t.Error("DIDBindingEnabled should default to false")
	}
	if got := h.EffectiveDIDResolverURL(); got != "https://plc.directory" {
		t.Errorf("EffectiveDIDResolverURL() = %q, want %q", got, "https://plc.directory")
	}
	if got := h.EffectiveDIDRecheckTTLSeconds(); got != 3600 {
		t.Errorf("EffectiveDIDRecheckTTLSeconds() = %d, want 3600", got)
	}
	if got := h.EffectiveDIDRecheckIntervalSeconds(); got != 300 {
		t.Errorf("EffectiveDIDRecheckIntervalSeconds() = %d, want 300", got)
	}
	if got := h.EffectiveDIDStaleAfterFailures(); got != 3 {
		t.Errorf("EffectiveDIDStaleAfterFailures() = %d, want 3", got)
	}
	if got := h.EffectiveDIDRotationFreezeHours(); got != 72 {
		t.Errorf("EffectiveDIDRotationFreezeHours() = %d, want 72", got)
	}
	if got := h.EffectiveDIDBindingCollection(); got != "tech.scios.lettuce.keyAuthorization" {
		t.Errorf("EffectiveDIDBindingCollection() = %q, want %q", got, "tech.scios.lettuce.keyAuthorization")
	}

	// Explicit non-zero values are returned verbatim.
	h2 := HeadConfig{
		DIDResolverURL:            "https://did.example.com",
		DIDRecheckTTLSeconds:      120,
		DIDRecheckIntervalSeconds: 60,
		DIDStaleAfterFailures:     5,
		DIDRotationFreezeHours:    12,
		DIDBindingCollection:      "com.example.custom",
	}
	if got := h2.EffectiveDIDResolverURL(); got != "https://did.example.com" {
		t.Errorf("EffectiveDIDResolverURL() = %q, want verbatim", got)
	}
	if got := h2.EffectiveDIDRecheckTTLSeconds(); got != 120 {
		t.Errorf("EffectiveDIDRecheckTTLSeconds() = %d, want 120", got)
	}
	if got := h2.EffectiveDIDRecheckIntervalSeconds(); got != 60 {
		t.Errorf("EffectiveDIDRecheckIntervalSeconds() = %d, want 60", got)
	}
	if got := h2.EffectiveDIDStaleAfterFailures(); got != 5 {
		t.Errorf("EffectiveDIDStaleAfterFailures() = %d, want 5", got)
	}
	if got := h2.EffectiveDIDRotationFreezeHours(); got != 12 {
		t.Errorf("EffectiveDIDRotationFreezeHours() = %d, want 12", got)
	}
	if got := h2.EffectiveDIDBindingCollection(); got != "com.example.custom" {
		t.Errorf("EffectiveDIDBindingCollection() = %q, want verbatim", got)
	}
}

// TestDIDBindingValidate covers the DID knob Validate rules: the TTL/interval/
// stale-after knobs reject negatives (raw 0 is the unset->default sentinel and must
// pass), rotation_freeze_hours may be 0 but not negative, and a malformed resolver
// URL is rejected.
func TestDIDBindingValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "all DID knobs unset ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name:    "valid explicit DID knobs",
			cfg:     HeadConfig{Name: "x", DIDBindingEnabled: true, DIDResolverURL: "https://plc.directory", DIDRecheckTTLSeconds: 600, DIDRecheckIntervalSeconds: 60, DIDStaleAfterFailures: 4, DIDRotationFreezeHours: 0},
			wantErr: false,
		},
		{
			name:    "rotation freeze zero is valid",
			cfg:     HeadConfig{Name: "x", DIDRotationFreezeHours: 0},
			wantErr: false,
		},
		{
			name:    "negative recheck ttl rejected",
			cfg:     HeadConfig{Name: "x", DIDRecheckTTLSeconds: -1},
			wantErr: true,
			errMsg:  "did_recheck_ttl_seconds must be >= 0",
		},
		{
			name:    "negative recheck interval rejected",
			cfg:     HeadConfig{Name: "x", DIDRecheckIntervalSeconds: -1},
			wantErr: true,
			errMsg:  "did_recheck_interval_seconds must be >= 0",
		},
		{
			name:    "negative stale-after rejected",
			cfg:     HeadConfig{Name: "x", DIDStaleAfterFailures: -1},
			wantErr: true,
			errMsg:  "did_stale_after_failures must be >= 0",
		},
		{
			name:    "negative rotation freeze rejected",
			cfg:     HeadConfig{Name: "x", DIDRotationFreezeHours: -1},
			wantErr: true,
			errMsg:  "did_rotation_freeze_hours must be >= 0",
		},
		{
			name:    "resolver url without scheme rejected",
			cfg:     HeadConfig{Name: "x", DIDResolverURL: "plc.directory"},
			wantErr: true,
			errMsg:  "did_resolver_url must include scheme and host",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestDIDBindingEnvOverrides threads the DID env knobs through Load.
func TestDIDBindingEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_DID_BINDING_ENABLED", "true")
	t.Setenv("LETTUCE_HEAD_DID_RESOLVER_URL", "https://did.example.org")
	t.Setenv("LETTUCE_HEAD_DID_RECHECK_TTL_SECONDS", "1800")
	t.Setenv("LETTUCE_HEAD_DID_RECHECK_INTERVAL_SECONDS", "120")
	t.Setenv("LETTUCE_HEAD_DID_STALE_AFTER_FAILURES", "6")
	t.Setenv("LETTUCE_HEAD_DID_ROTATION_FREEZE_HOURS", "24")
	t.Setenv("LETTUCE_HEAD_DID_BINDING_COLLECTION", "com.example.keyauth")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Head.DIDBindingEnabled {
		t.Error("DIDBindingEnabled = false, want true")
	}
	if cfg.Head.DIDResolverURL != "https://did.example.org" {
		t.Errorf("DIDResolverURL = %q, unexpected", cfg.Head.DIDResolverURL)
	}
	if cfg.Head.DIDRecheckTTLSeconds != 1800 {
		t.Errorf("DIDRecheckTTLSeconds = %d, want 1800", cfg.Head.DIDRecheckTTLSeconds)
	}
	if cfg.Head.DIDRecheckIntervalSeconds != 120 {
		t.Errorf("DIDRecheckIntervalSeconds = %d, want 120", cfg.Head.DIDRecheckIntervalSeconds)
	}
	if cfg.Head.DIDStaleAfterFailures != 6 {
		t.Errorf("DIDStaleAfterFailures = %d, want 6", cfg.Head.DIDStaleAfterFailures)
	}
	if cfg.Head.DIDRotationFreezeHours != 24 {
		t.Errorf("DIDRotationFreezeHours = %d, want 24", cfg.Head.DIDRotationFreezeHours)
	}
	if cfg.Head.DIDBindingCollection != "com.example.keyauth" {
		t.Errorf("DIDBindingCollection = %q, unexpected", cfg.Head.DIDBindingCollection)
	}
}

// TestDIDBindingEnvOverrideInvalidBool rejects a non-boolean enabled flag.
func TestDIDBindingEnvOverrideInvalidBool(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, minimalConfig)
	t.Setenv("LETTUCE_HEAD_DID_BINDING_ENABLED", "notabool")
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for non-boolean LETTUCE_HEAD_DID_BINDING_ENABLED, got nil")
	}
}

// TestFinalizationSweepDefaults verifies the recovery-sweep Effective accessors on a
// zero-valued HeadConfig (unset -> documented defaults) and that explicit values pass through.
func TestFinalizationSweepDefaults(t *testing.T) {
	h := HeadConfig{}
	if got := h.EffectiveFinalizationSweepIntervalSeconds(); got != 60 {
		t.Errorf("EffectiveFinalizationSweepIntervalSeconds() = %d, want 60", got)
	}
	if got := h.EffectiveFinalizationSweepGraceSeconds(); got != 300 {
		t.Errorf("EffectiveFinalizationSweepGraceSeconds() = %d, want 300", got)
	}
	if got := h.EffectiveFinalizationSweepBatch(); got != 100 {
		t.Errorf("EffectiveFinalizationSweepBatch() = %d, want 100", got)
	}

	h2 := HeadConfig{
		FinalizationSweepIntervalSeconds: 15,
		FinalizationSweepGraceSeconds:    45,
		FinalizationSweepBatch:           250,
	}
	if got := h2.EffectiveFinalizationSweepIntervalSeconds(); got != 15 {
		t.Errorf("EffectiveFinalizationSweepIntervalSeconds() = %d, want 15", got)
	}
	if got := h2.EffectiveFinalizationSweepGraceSeconds(); got != 45 {
		t.Errorf("EffectiveFinalizationSweepGraceSeconds() = %d, want 45", got)
	}
	if got := h2.EffectiveFinalizationSweepBatch(); got != 250 {
		t.Errorf("EffectiveFinalizationSweepBatch() = %d, want 250", got)
	}
}

// TestFinalizationSweepValidate covers the recovery-sweep knob Validate rules: raw 0 is the
// unset->default sentinel and must pass; negatives are rejected.
func TestFinalizationSweepValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{name: "all unset ok", cfg: HeadConfig{Name: "x"}, wantErr: false},
		{
			name:    "valid explicit knobs",
			cfg:     HeadConfig{Name: "x", FinalizationSweepIntervalSeconds: 30, FinalizationSweepGraceSeconds: 120, FinalizationSweepBatch: 50},
			wantErr: false,
		},
		{
			name:    "negative interval rejected",
			cfg:     HeadConfig{Name: "x", FinalizationSweepIntervalSeconds: -1},
			wantErr: true,
			errMsg:  "finalization_sweep_interval_seconds must be >= 0",
		},
		{
			name:    "negative grace rejected",
			cfg:     HeadConfig{Name: "x", FinalizationSweepGraceSeconds: -1},
			wantErr: true,
			errMsg:  "finalization_sweep_grace_seconds must be >= 0",
		},
		{
			name:    "negative batch rejected",
			cfg:     HeadConfig{Name: "x", FinalizationSweepBatch: -1},
			wantErr: true,
			errMsg:  "finalization_sweep_batch must be >= 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestFinalizationSweepEnvOverrides threads the recovery-sweep env knobs through Load.
func TestFinalizationSweepEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_FINALIZATION_SWEEP_INTERVAL_SECONDS", "90")
	t.Setenv("LETTUCE_HEAD_FINALIZATION_SWEEP_GRACE_SECONDS", "600")
	t.Setenv("LETTUCE_HEAD_FINALIZATION_SWEEP_BATCH", "42")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Head.FinalizationSweepIntervalSeconds != 90 {
		t.Errorf("FinalizationSweepIntervalSeconds = %d, want 90", cfg.Head.FinalizationSweepIntervalSeconds)
	}
	if cfg.Head.FinalizationSweepGraceSeconds != 600 {
		t.Errorf("FinalizationSweepGraceSeconds = %d, want 600", cfg.Head.FinalizationSweepGraceSeconds)
	}
	if cfg.Head.FinalizationSweepBatch != 42 {
		t.Errorf("FinalizationSweepBatch = %d, want 42", cfg.Head.FinalizationSweepBatch)
	}
}

// TestTrustGateDefaults verifies the trust-gate defaults on a zero-valued HeadConfig:
// the gate is off, and the Effective accessors return the documented head defaults
// (K=1, floor/W=25).
func TestTrustGateDefaults(t *testing.T) {
	h := HeadConfig{}
	if h.TrustGateEnabled {
		t.Error("TrustGateEnabled should default to false")
	}
	if got := h.EffectiveTrustMinCorroborators(); got != 1 {
		t.Errorf("EffectiveTrustMinCorroborators() = %d, want 1", got)
	}
	if got := h.EffectiveTrustFloor(); got != 25 {
		t.Errorf("EffectiveTrustFloor() = %d, want 25", got)
	}

	h2 := HeadConfig{TrustMinCorroborators: 3, TrustFloor: 50}
	if got := h2.EffectiveTrustMinCorroborators(); got != 3 {
		t.Errorf("EffectiveTrustMinCorroborators() = %d, want 3 (verbatim)", got)
	}
	if got := h2.EffectiveTrustFloor(); got != 50 {
		t.Errorf("EffectiveTrustFloor() = %d, want 50 (verbatim)", got)
	}
}

// TestTrustGateValidate covers the trust knob Validate rules: K and the floor reject
// negatives (raw 0 is the unset->default sentinel and must pass).
func TestTrustGateValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "trust knobs unset ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name:    "valid explicit trust knobs",
			cfg:     HeadConfig{Name: "x", TrustGateEnabled: true, TrustMinCorroborators: 2, TrustFloor: 10},
			wantErr: false,
		},
		{
			name:    "negative min_corroborators rejected",
			cfg:     HeadConfig{Name: "x", TrustMinCorroborators: -1},
			wantErr: true,
			errMsg:  "trust_min_corroborators must be >= 0",
		},
		{
			name:    "negative trust_floor rejected",
			cfg:     HeadConfig{Name: "x", TrustFloor: -1},
			wantErr: true,
			errMsg:  "trust_floor must be >= 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestTrustGateEnvOverrides threads the trust env knobs through Load.
func TestTrustGateEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_TRUST_GATE_ENABLED", "true")
	t.Setenv("LETTUCE_HEAD_TRUST_MIN_CORROBORATORS", "2")
	t.Setenv("LETTUCE_HEAD_TRUST_FLOOR", "40")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Head.TrustGateEnabled {
		t.Error("TrustGateEnabled = false, want true")
	}
	if cfg.Head.TrustMinCorroborators != 2 {
		t.Errorf("TrustMinCorroborators = %d, want 2", cfg.Head.TrustMinCorroborators)
	}
	if cfg.Head.TrustFloor != 40 {
		t.Errorf("TrustFloor = %d, want 40", cfg.Head.TrustFloor)
	}
	if got := cfg.Head.EffectiveTrustFloor(); got != 40 {
		t.Errorf("EffectiveTrustFloor() = %d, want 40", got)
	}
}

// TestTrustGateEnvOverrideInvalid rejects a non-boolean gate flag and a non-integer K.
func TestTrustGateEnvOverrideInvalid(t *testing.T) {
	t.Run("non-boolean gate", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_TRUST_GATE_ENABLED", "notabool")
		if _, err := Load(path); err == nil {
			t.Fatal("expected error for non-boolean LETTUCE_HEAD_TRUST_GATE_ENABLED, got nil")
		}
	})
	t.Run("non-integer min_corroborators", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_TRUST_MIN_CORROBORATORS", "abc")
		if _, err := Load(path); err == nil {
			t.Fatal("expected error for non-integer LETTUCE_HEAD_TRUST_MIN_CORROBORATORS, got nil")
		}
	})
	t.Run("negative floor fails validation", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_TRUST_FLOOR", "-3")
		if _, err := Load(path); err == nil {
			t.Fatal("expected validation error for negative LETTUCE_HEAD_TRUST_FLOOR, got nil")
		}
	})
}

// TestStandingBackpressureDefaults verifies the standing-backpressure defaults on a
// zero-valued HeadConfig: the machine is off, and the Effective accessors return the
// documented head defaults (probation 0.50, ok 0.25, bench 0.75, min-sample 5, and a
// 1440-minute auto-bench). A fully-set config returns its values verbatim.
func TestStandingBackpressureDefaults(t *testing.T) {
	h := HeadConfig{}
	if h.StandingBackpressureEnabled {
		t.Error("StandingBackpressureEnabled should default to false")
	}
	if got := h.EffectiveStandingProbationRate(); got != 0.50 {
		t.Errorf("EffectiveStandingProbationRate() = %v, want 0.50", got)
	}
	if got := h.EffectiveStandingOKRate(); got != 0.25 {
		t.Errorf("EffectiveStandingOKRate() = %v, want 0.25", got)
	}
	if got := h.EffectiveStandingBenchRate(); got != 0.75 {
		t.Errorf("EffectiveStandingBenchRate() = %v, want 0.75", got)
	}
	if got := h.EffectiveStandingMinSample(); got != 5 {
		t.Errorf("EffectiveStandingMinSample() = %d, want 5", got)
	}
	if got := h.EffectiveStandingBenchMinutes(); got != 1440 {
		t.Errorf("EffectiveStandingBenchMinutes() = %d, want 1440", got)
	}

	h2 := HeadConfig{
		StandingProbationRate: 0.6,
		StandingOKRate:        0.3,
		StandingBenchRate:     0.8,
		StandingMinSample:     10,
		StandingBenchMinutes:  720,
	}
	if got := h2.EffectiveStandingProbationRate(); got != 0.6 {
		t.Errorf("EffectiveStandingProbationRate() = %v, want 0.6 (verbatim)", got)
	}
	if got := h2.EffectiveStandingOKRate(); got != 0.3 {
		t.Errorf("EffectiveStandingOKRate() = %v, want 0.3 (verbatim)", got)
	}
	if got := h2.EffectiveStandingBenchRate(); got != 0.8 {
		t.Errorf("EffectiveStandingBenchRate() = %v, want 0.8 (verbatim)", got)
	}
	if got := h2.EffectiveStandingMinSample(); got != 10 {
		t.Errorf("EffectiveStandingMinSample() = %d, want 10 (verbatim)", got)
	}
	if got := h2.EffectiveStandingBenchMinutes(); got != 720 {
		t.Errorf("EffectiveStandingBenchMinutes() = %d, want 720 (verbatim)", got)
	}
}

// TestStandingBackpressureValidate covers the standing-knob Validate rules: the rates,
// the min-sample, and the bench duration reject negatives (raw 0 is the unset->default
// sentinel and must pass); a set rate above 1 is rejected; and the EFFECTIVE rates must
// order 0 < ok < probation <= bench <= 1 — a partial override that inverts the band
// against a default is rejected on the effective values.
func TestStandingBackpressureValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "standing knobs unset ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name: "valid explicit standing knobs",
			cfg: HeadConfig{
				Name:                        "x",
				StandingBackpressureEnabled: true,
				StandingProbationRate:       0.6,
				StandingOKRate:              0.3,
				StandingBenchRate:           0.8,
				StandingMinSample:           10,
				StandingBenchMinutes:        720,
			},
			wantErr: false,
		},
		{
			name:    "negative rate rejected",
			cfg:     HeadConfig{Name: "x", StandingProbationRate: -0.1},
			wantErr: true,
			errMsg:  "standing_probation_rate must be >= 0",
		},
		{
			name:    "rate above 1 rejected",
			cfg:     HeadConfig{Name: "x", StandingBenchRate: 1.5},
			wantErr: true,
			errMsg:  "standing_bench_rate must be in (0, 1]",
		},
		{
			name:    "ok_rate >= probation_rate rejected",
			cfg:     HeadConfig{Name: "x", StandingProbationRate: 0.5, StandingOKRate: 0.5},
			wantErr: true,
			errMsg:  "must satisfy 0 < ok_rate",
		},
		{
			name:    "probation_rate > bench_rate rejected",
			cfg:     HeadConfig{Name: "x", StandingProbationRate: 0.9, StandingBenchRate: 0.8},
			wantErr: true,
			errMsg:  "must satisfy 0 < ok_rate",
		},
		{
			name:    "negative min_sample rejected",
			cfg:     HeadConfig{Name: "x", StandingMinSample: -1},
			wantErr: true,
			errMsg:  "standing_min_sample must be >= 0",
		},
		{
			name:    "negative bench_minutes rejected",
			cfg:     HeadConfig{Name: "x", StandingBenchMinutes: -1},
			wantErr: true,
			errMsg:  "standing_bench_minutes must be >= 0",
		},
		{
			// Only the OK rate is set (0.9); the probation rate defaults to 0.50, so the
			// effective band inverts (0.9 !< 0.50). Proves the ordering runs on effective
			// values, not just the raw fields.
			name:    "effective inversion via defaults rejected",
			cfg:     HeadConfig{Name: "x", StandingOKRate: 0.9},
			wantErr: true,
			errMsg:  "must satisfy 0 < ok_rate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestStandingBackpressureEnvOverrides threads the standing env knobs through Load.
func TestStandingBackpressureEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_STANDING_BACKPRESSURE_ENABLED", "true")
	t.Setenv("LETTUCE_HEAD_STANDING_PROBATION_RATE", "0.6")
	t.Setenv("LETTUCE_HEAD_STANDING_OK_RATE", "0.3")
	t.Setenv("LETTUCE_HEAD_STANDING_BENCH_RATE", "0.8")
	t.Setenv("LETTUCE_HEAD_STANDING_MIN_SAMPLE", "10")
	t.Setenv("LETTUCE_HEAD_STANDING_BENCH_MINUTES", "720")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Head.StandingBackpressureEnabled {
		t.Error("StandingBackpressureEnabled = false, want true")
	}
	if cfg.Head.StandingProbationRate != 0.6 {
		t.Errorf("StandingProbationRate = %v, want 0.6", cfg.Head.StandingProbationRate)
	}
	if cfg.Head.StandingOKRate != 0.3 {
		t.Errorf("StandingOKRate = %v, want 0.3", cfg.Head.StandingOKRate)
	}
	if cfg.Head.StandingBenchRate != 0.8 {
		t.Errorf("StandingBenchRate = %v, want 0.8", cfg.Head.StandingBenchRate)
	}
	if cfg.Head.StandingMinSample != 10 {
		t.Errorf("StandingMinSample = %d, want 10", cfg.Head.StandingMinSample)
	}
	if cfg.Head.StandingBenchMinutes != 720 {
		t.Errorf("StandingBenchMinutes = %d, want 720", cfg.Head.StandingBenchMinutes)
	}
}

// TestStandingBackpressureEnvOverrideInvalid rejects a non-boolean enabled flag, a
// non-float rate, and a non-integer min-sample.
func TestStandingBackpressureEnvOverrideInvalid(t *testing.T) {
	t.Run("non-boolean enabled", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_STANDING_BACKPRESSURE_ENABLED", "notabool")
		if _, err := Load(path); err == nil {
			t.Fatal("expected error for non-boolean LETTUCE_HEAD_STANDING_BACKPRESSURE_ENABLED, got nil")
		}
	})
	t.Run("non-float rate", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_STANDING_PROBATION_RATE", "abc")
		if _, err := Load(path); err == nil {
			t.Fatal("expected error for non-float LETTUCE_HEAD_STANDING_PROBATION_RATE, got nil")
		}
	})
	t.Run("non-integer min_sample", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_STANDING_MIN_SAMPLE", "abc")
		if _, err := Load(path); err == nil {
			t.Fatal("expected error for non-integer LETTUCE_HEAD_STANDING_MIN_SAMPLE, got nil")
		}
	})
}

// TestRegistrationCapDefaults verifies the registration-cap defaults on a zero-valued
// HeadConfig: the cap is off, and EffectiveRegistrationCapPerIPPerDay resolves the
// documented default (10) for both the unset (0) and negative cases (they share the
// <= 0 branch), while an explicit positive value is returned verbatim.
func TestRegistrationCapDefaults(t *testing.T) {
	h := HeadConfig{}
	if h.RegistrationCapEnabled {
		t.Error("RegistrationCapEnabled should default to false")
	}
	if got := h.EffectiveRegistrationCapPerIPPerDay(); got != 10 {
		t.Errorf("EffectiveRegistrationCapPerIPPerDay() = %d, want 10", got)
	}
	// A negative value shares the unset (<= 0) branch and resolves to the default.
	if got := (HeadConfig{RegistrationCapPerIPPerDay: -1}).EffectiveRegistrationCapPerIPPerDay(); got != 10 {
		t.Errorf("EffectiveRegistrationCapPerIPPerDay(-1) = %d, want 10 (default)", got)
	}
	// An explicit positive value is returned verbatim.
	if got := (HeadConfig{RegistrationCapPerIPPerDay: 3}).EffectiveRegistrationCapPerIPPerDay(); got != 3 {
		t.Errorf("EffectiveRegistrationCapPerIPPerDay(3) = %d, want 3 (verbatim)", got)
	}
}

// TestRegistrationCapValidate covers the registration-cap Validate rules: the per-IP
// cap rejects a negative value (raw 0 is the unset->default sentinel and must pass),
// while unset and positive values are accepted on an otherwise-valid config.
func TestRegistrationCapValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "registration cap knobs unset ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name:    "zero per-ip cap ok (unset sentinel)",
			cfg:     HeadConfig{Name: "x", RegistrationCapPerIPPerDay: 0},
			wantErr: false,
		},
		{
			name:    "valid explicit registration cap knobs",
			cfg:     HeadConfig{Name: "x", RegistrationCapEnabled: true, RegistrationCapPerIPPerDay: 25},
			wantErr: false,
		},
		{
			name:    "negative per-ip cap rejected",
			cfg:     HeadConfig{Name: "x", RegistrationCapPerIPPerDay: -1},
			wantErr: true,
			errMsg:  "registration_cap_per_ip_per_day must be >= 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestRegistrationCapEnvOverrides threads the registration-cap env knobs through Load.
func TestRegistrationCapEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_REGISTRATION_CAP_ENABLED", "true")
	t.Setenv("LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY", "25")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Head.RegistrationCapEnabled {
		t.Error("RegistrationCapEnabled = false, want true")
	}
	if cfg.Head.RegistrationCapPerIPPerDay != 25 {
		t.Errorf("RegistrationCapPerIPPerDay = %d, want 25", cfg.Head.RegistrationCapPerIPPerDay)
	}
	if got := cfg.Head.EffectiveRegistrationCapPerIPPerDay(); got != 25 {
		t.Errorf("EffectiveRegistrationCapPerIPPerDay() = %d, want 25", got)
	}
}

// TestRegistrationCapEnvOverrideInvalid rejects a non-boolean enabled flag and a
// non-integer per-IP cap, and each error names the offending variable.
func TestRegistrationCapEnvOverrideInvalid(t *testing.T) {
	t.Run("non-boolean enabled", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_REGISTRATION_CAP_ENABLED", "banana")
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error for non-boolean LETTUCE_HEAD_REGISTRATION_CAP_ENABLED, got nil")
		}
		if !contains(err.Error(), "LETTUCE_HEAD_REGISTRATION_CAP_ENABLED") {
			t.Errorf("error = %q, want it to name LETTUCE_HEAD_REGISTRATION_CAP_ENABLED", err.Error())
		}
	})
	t.Run("non-integer per-ip cap", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY", "banana")
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error for non-integer LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY, got nil")
		}
		if !contains(err.Error(), "LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY") {
			t.Errorf("error = %q, want it to name LETTUCE_HEAD_REGISTRATION_CAP_PER_IP_PER_DAY", err.Error())
		}
	})
}

// TestRegistrationPowDefaults verifies the registration proof-of-work defaults on a
// zero-valued HeadConfig: enforcement is off, and the Effective accessors resolve the
// documented defaults (20 difficulty bits, a 600-second challenge TTL) for both the
// unset (0) and negative cases (they share the <= 0 branch), while explicit in-band
// values are returned verbatim.
func TestRegistrationPowDefaults(t *testing.T) {
	h := HeadConfig{}
	if h.RegistrationPowEnabled {
		t.Error("RegistrationPowEnabled should default to false")
	}
	if got := h.EffectiveRegistrationPowDifficultyBits(); got != 20 {
		t.Errorf("EffectiveRegistrationPowDifficultyBits() = %d, want 20", got)
	}
	if got := h.EffectiveRegistrationPowChallengeTTLSeconds(); got != 600 {
		t.Errorf("EffectiveRegistrationPowChallengeTTLSeconds() = %d, want 600", got)
	}
	// Negative raw values share the unset (<= 0) branch and resolve to the defaults.
	neg := HeadConfig{RegistrationPowDifficultyBits: -1, RegistrationPowChallengeTTLSeconds: -1}
	if got := neg.EffectiveRegistrationPowDifficultyBits(); got != 20 {
		t.Errorf("EffectiveRegistrationPowDifficultyBits(-1) = %d, want 20 (default)", got)
	}
	if got := neg.EffectiveRegistrationPowChallengeTTLSeconds(); got != 600 {
		t.Errorf("EffectiveRegistrationPowChallengeTTLSeconds(-1) = %d, want 600 (default)", got)
	}
	// Explicit in-band values are returned verbatim.
	set := HeadConfig{RegistrationPowDifficultyBits: 16, RegistrationPowChallengeTTLSeconds: 300}
	if got := set.EffectiveRegistrationPowDifficultyBits(); got != 16 {
		t.Errorf("EffectiveRegistrationPowDifficultyBits(16) = %d, want 16 (verbatim)", got)
	}
	if got := set.EffectiveRegistrationPowChallengeTTLSeconds(); got != 300 {
		t.Errorf("EffectiveRegistrationPowChallengeTTLSeconds(300) = %d, want 300 (verbatim)", got)
	}
}

// TestRegistrationPowValidate covers the registration proof-of-work Validate rules. The
// difficulty and TTL knobs reject NEGATIVE raw values (raw 0 is the unset->default
// sentinel and must pass, resolving to in-band defaults). The range bounds are then
// enforced on the EFFECTIVE values — mirroring the standing-band precedent — so an
// explicit out-of-band override fails boot rather than silently shipping a free or
// hours-long puzzle: difficulty must land in [8, 32] bits and the challenge TTL must be
// at least 60 seconds.
func TestRegistrationPowValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HeadConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "registration pow knobs unset ok",
			cfg:     HeadConfig{Name: "x"},
			wantErr: false,
		},
		{
			name:    "zero pow knobs ok (unset sentinel resolves to in-band defaults)",
			cfg:     HeadConfig{Name: "x", RegistrationPowDifficultyBits: 0, RegistrationPowChallengeTTLSeconds: 0},
			wantErr: false,
		},
		{
			name:    "valid explicit registration pow knobs",
			cfg:     HeadConfig{Name: "x", RegistrationPowEnabled: true, RegistrationPowDifficultyBits: 16, RegistrationPowChallengeTTLSeconds: 120},
			wantErr: false,
		},
		{
			name:    "negative difficulty bits rejected",
			cfg:     HeadConfig{Name: "x", RegistrationPowDifficultyBits: -1},
			wantErr: true,
			errMsg:  "registration_pow_difficulty_bits must be >= 0",
		},
		{
			name:    "negative challenge ttl rejected",
			cfg:     HeadConfig{Name: "x", RegistrationPowChallengeTTLSeconds: -1},
			wantErr: true,
			errMsg:  "registration_pow_challenge_ttl_seconds must be >= 0",
		},
		{
			// bits 7 is below the min 8 — the effective-value bound rejects a
			// difficulty so low the puzzle is effectively free.
			name:    "effective difficulty below min rejected",
			cfg:     HeadConfig{Name: "x", RegistrationPowDifficultyBits: 7},
			wantErr: true,
			errMsg:  "registration_pow_difficulty_bits must be in [8, 32]",
		},
		{
			// bits 33 is above the max 32 — the effective-value bound rejects a
			// difficulty so high the expected client work stretches to minutes-to-hours.
			name:    "effective difficulty above max rejected",
			cfg:     HeadConfig{Name: "x", RegistrationPowDifficultyBits: 33},
			wantErr: true,
			errMsg:  "registration_pow_difficulty_bits must be in [8, 32]",
		},
		{
			// ttl 30 is below the 60-second floor — too short for a slow browser or a
			// loaded machine to solve-and-submit within the window.
			name:    "effective challenge ttl below floor rejected",
			cfg:     HeadConfig{Name: "x", RegistrationPowChallengeTTLSeconds: 30},
			wantErr: true,
			errMsg:  "registration_pow_challenge_ttl_seconds must be >= 60",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errMsg)
				}
				if !contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

// TestRegistrationPowEnvOverrides threads the registration proof-of-work env knobs
// through Load and checks both the raw fields and their Effective values.
func TestRegistrationPowEnvOverrides(t *testing.T) {
	clearLettuceEnv(t)
	path := writeTestConfig(t, `head: { name: "from-yaml" }`)
	t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_ENABLED", "true")
	t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS", "24")
	t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS", "300")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Head.RegistrationPowEnabled {
		t.Error("RegistrationPowEnabled = false, want true")
	}
	if cfg.Head.RegistrationPowDifficultyBits != 24 {
		t.Errorf("RegistrationPowDifficultyBits = %d, want 24", cfg.Head.RegistrationPowDifficultyBits)
	}
	if cfg.Head.RegistrationPowChallengeTTLSeconds != 300 {
		t.Errorf("RegistrationPowChallengeTTLSeconds = %d, want 300", cfg.Head.RegistrationPowChallengeTTLSeconds)
	}
	if got := cfg.Head.EffectiveRegistrationPowDifficultyBits(); got != 24 {
		t.Errorf("EffectiveRegistrationPowDifficultyBits() = %d, want 24", got)
	}
	if got := cfg.Head.EffectiveRegistrationPowChallengeTTLSeconds(); got != 300 {
		t.Errorf("EffectiveRegistrationPowChallengeTTLSeconds() = %d, want 300", got)
	}
}

// TestRegistrationPowEnvOverrideInvalid rejects a non-boolean enforcement flag, a
// non-integer difficulty, and a non-integer challenge TTL, and each error names the
// offending variable.
func TestRegistrationPowEnvOverrideInvalid(t *testing.T) {
	t.Run("non-boolean enabled", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_ENABLED", "banana")
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error for non-boolean LETTUCE_HEAD_REGISTRATION_POW_ENABLED, got nil")
		}
		if !contains(err.Error(), "LETTUCE_HEAD_REGISTRATION_POW_ENABLED") {
			t.Errorf("error = %q, want it to name LETTUCE_HEAD_REGISTRATION_POW_ENABLED", err.Error())
		}
	})
	t.Run("non-integer difficulty bits", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS", "banana")
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error for non-integer LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS, got nil")
		}
		if !contains(err.Error(), "LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS") {
			t.Errorf("error = %q, want it to name LETTUCE_HEAD_REGISTRATION_POW_DIFFICULTY_BITS", err.Error())
		}
	})
	t.Run("non-integer challenge ttl", func(t *testing.T) {
		clearLettuceEnv(t)
		path := writeTestConfig(t, minimalConfig)
		t.Setenv("LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS", "banana")
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error for non-integer LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS, got nil")
		}
		if !contains(err.Error(), "LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS") {
			t.Errorf("error = %q, want it to name LETTUCE_HEAD_REGISTRATION_POW_CHALLENGE_TTL_SECONDS", err.Error())
		}
	})
}

// contains reports whether s contains substr. Avoids importing strings package.
func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestRequireResultComparison(t *testing.T) {
	var cfg Config
	t.Setenv("LETTUCE_HEAD_REQUIRE_RESULT_COMPARISON", "true")
	if err := applyEnvOverrides(&cfg); err != nil || !cfg.Head.RequireResultComparison {
		t.Fatalf("override failed: %v", err)
	}
	t.Setenv("LETTUCE_HEAD_REQUIRE_RESULT_COMPARISON", "invalid")
	if err := applyEnvOverrides(&cfg); err == nil {
		t.Fatal("invalid comparison policy accepted")
	}
}
