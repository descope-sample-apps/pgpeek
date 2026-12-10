// Package config loads all runtime settings from environment variables, with a
// "<VAR>_FILE" fallback so secrets can be supplied via mounted files (Docker
// secrets / k8s projected volumes) instead of inline env values.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Config is the fully-resolved application configuration.
type Config struct {
	Server                  Server
	DB                      DB
	Databases               []DatabaseEntry
	DefaultDatabaseID       string
	StorePath               string
	RowCap                  int
	CatalogLimitBytes       int
	RequireCloudflareAccess bool
	// CloudflareAccessTeamDomain enables Cf-Access-Jwt-Assertion verification
	// against https://<team>/cdn-cgi/access/certs when set.
	CloudflareAccessTeamDomain string
	CloudflareAccessAUD        []string
	MCPUnmasked                bool
	MCPAuth                    MCPAuth
}

// Server holds HTTP server settings.
type Server struct {
	Listen            string
	ReadHeaderTimeout time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
	TLSCertFile       string
	TLSKeyFile        string
}

// TLSEnabled reports whether a cert+key pair was configured.
func (s Server) TLSEnabled() bool {
	return s.TLSCertFile != "" && s.TLSKeyFile != ""
}

// DB holds database connection settings.
type DB struct {
	DSN              string
	MaxConns         int32
	StatementTimeout time.Duration
	IdleTxTimeout    time.Duration

	// IAMAuth enables RDS/Aurora IAM authentication: the password is replaced
	// per-connection by a short-lived token minted from AWS credentials.
	IAMAuth bool
	Region  string
}

// Load reads and validates configuration from the environment.
func Load() (*Config, error) {
	stmtTimeout := envDur("PGPEEK_STATEMENT_TIMEOUT", 30*time.Second)
	iamAuth := envBool("PGPEEK_DB_IAM_AUTH", false)
	region := env("PGPEEK_AWS_REGION", os.Getenv("AWS_REGION"))
	databases, defaultDatabaseID, err := loadDatabases(iamAuth, region)
	if err != nil {
		return nil, err
	}
	mcpAuth, err := loadMCPAuth()
	if err != nil {
		return nil, err
	}

	c := &Config{
		Server: Server{
			Listen:            env("PGPEEK_LISTEN", ":8080"),
			ReadHeaderTimeout: envDur("PGPEEK_READ_HEADER_TIMEOUT", 10*time.Second),
			WriteTimeout:      envDur("PGPEEK_WRITE_TIMEOUT", stmtTimeout+30*time.Second),
			IdleTimeout:       envDur("PGPEEK_IDLE_TIMEOUT", 120*time.Second),
			ShutdownTimeout:   envDur("PGPEEK_SHUTDOWN_TIMEOUT", 15*time.Second),
			TLSCertFile:       os.Getenv("PGPEEK_TLS_CERT_FILE"),
			TLSKeyFile:        os.Getenv("PGPEEK_TLS_KEY_FILE"),
		},
		DB: DB{
			DSN:              "",
			MaxConns:         int32(envInt("PGPEEK_MAX_CONNS", 8)),
			StatementTimeout: stmtTimeout,
			IdleTxTimeout:    envDur("PGPEEK_IDLE_TX_TIMEOUT", 30*time.Second),
			IAMAuth:          iamAuth,
			Region:           region,
		},
		Databases:         databases,
		DefaultDatabaseID: defaultDatabaseID,
		StorePath:         env("PGPEEK_STORE_PATH", "/data/pgpeek.db"),
		RowCap:            envInt("PGPEEK_ROW_CAP", 1000),
		// 0 means "use db.MaxCatalogBytes"; PGPEEK_CATALOG_LIMIT_BYTES only needs
		// setting to override that default for unusually large schemas.
		CatalogLimitBytes:          envInt("PGPEEK_CATALOG_LIMIT_BYTES", 0),
		RequireCloudflareAccess:    envBool("PGPEEK_REQUIRE_CLOUDFLARE_ACCESS", false),
		CloudflareAccessTeamDomain: cloudflareTeamDomain(os.Getenv("PGPEEK_CLOUDFLARE_ACCESS_TEAM_DOMAIN")),
		CloudflareAccessAUD:        splitList(os.Getenv("PGPEEK_CLOUDFLARE_ACCESS_AUD")),
		MCPUnmasked:                envBool("PGPEEK_MCP_UNMASKED", false),
		MCPAuth:                    mcpAuth,
	}
	if err := applyDefaultDatabase(c); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.RowCap <= 0 {
		return errors.New("PGPEEK_ROW_CAP must be > 0")
	}
	if c.DB.MaxConns <= 0 {
		return errors.New("PGPEEK_MAX_CONNS must be > 0")
	}
	if c.DB.IAMAuth && c.DB.Region == "" {
		return errors.New("PGPEEK_DB_IAM_AUTH requires PGPEEK_AWS_REGION (or AWS_REGION)")
	}
	if err := validateDatabases(c.Databases); err != nil {
		return err
	}
	if (c.Server.TLSCertFile == "") != (c.Server.TLSKeyFile == "") {
		return errors.New("PGPEEK_TLS_CERT_FILE and PGPEEK_TLS_KEY_FILE must be set together")
	}
	if c.CloudflareAccessTeamDomain == "" && len(c.CloudflareAccessAUD) > 0 {
		return errors.New("PGPEEK_CLOUDFLARE_ACCESS_AUD requires PGPEEK_CLOUDFLARE_ACCESS_TEAM_DOMAIN")
	}
	if c.CloudflareAccessTeamDomain != "" {
		if !c.RequireCloudflareAccess {
			return errors.New("PGPEEK_CLOUDFLARE_ACCESS_TEAM_DOMAIN requires PGPEEK_REQUIRE_CLOUDFLARE_ACCESS=true")
		}
		if len(c.CloudflareAccessAUD) == 0 {
			return errors.New("PGPEEK_CLOUDFLARE_ACCESS_TEAM_DOMAIN requires PGPEEK_CLOUDFLARE_ACCESS_AUD")
		}
		if strings.ContainsAny(c.CloudflareAccessTeamDomain, "/?#@:") || strings.ContainsFunc(c.CloudflareAccessTeamDomain, unicode.IsSpace) {
			return errors.New("PGPEEK_CLOUDFLARE_ACCESS_TEAM_DOMAIN must be a bare host such as <team>.cloudflareaccess.com")
		}
	}
	return nil
}

// envOrFile returns the value of key, or the trimmed contents of the file named
// by "<key>_FILE", or "" if neither is set. This is the mounted-secret path.
func envOrFile(key string) (string, error) {
	if v := os.Getenv(key); v != "" {
		return v, nil
	}
	if path := os.Getenv(key + "_FILE"); path != "" {
		// The path is supplied by the operator (env var / mounted-secret
		// convention), not by any request input — this is the intended use.
		b, err := os.ReadFile(path) //nolint:gosec // operator-controlled secret path
		if err != nil {
			return "", fmt.Errorf("read %s_FILE: %w", key, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// cloudflareTeamDomain strips an optional https:// prefix and trailing slash.
// A value that strips to nothing is kept raw so validation rejects it.
func cloudflareTeamDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	return cmp.Or(strings.TrimSuffix(strings.TrimPrefix(raw, "https://"), "/"), raw)
}

func splitList(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
