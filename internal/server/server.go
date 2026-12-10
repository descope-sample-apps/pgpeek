// Package server wires the HTTP and MCP handlers for read-only PostgreSQL
// browsing, saved-query CRUD, CSV export, the static UI, and k8s probes.
package server

import (
	"io/fs"
	"log/slog"
	"net/http"
	"time"
)

// Server holds the dependencies for the HTTP handlers.
type Server struct {
	registry                DatabaseRegistry
	store                   QueryStore
	web                     fs.FS
	log                     *slog.Logger
	queryWait               time.Duration
	exportSlots             chan struct{}
	requireCloudflareAccess bool
	cloudflareAccess        *CloudflareAccessVerifier
	mcpUnmasked             bool
	mcpAuthorization        *MCPAuthorization
	version                 string
	commit                  string
	buildDate               string
}

type Option func(*Server)

func RequireCloudflareAccess(require bool) Option {
	return func(s *Server) { s.requireCloudflareAccess = require }
}

// WithCloudflareAccessVerifier makes RequireCloudflareAccess verify the
// Cf-Access-Jwt-Assertion JWT instead of only checking header presence.
func WithCloudflareAccessVerifier(v *CloudflareAccessVerifier) Option {
	return func(s *Server) { s.cloudflareAccess = v }
}

// MCPUnmasked disables PII masking of MCP query results.
func MCPUnmasked(unmasked bool) Option {
	return func(s *Server) { s.mcpUnmasked = unmasked }
}

func Version(version string) Option {
	return func(s *Server) { s.version = version }
}

func BuildInfo(version, commit, buildDate string) Option {
	return func(s *Server) {
		s.version = version
		s.commit = commit
		s.buildDate = buildDate
	}
}

func WithMCPAuthorization(authz *MCPAuthorization) Option {
	return func(s *Server) { s.mcpAuthorization = authz }
}

// New constructs a Server.
func New(pool Querier, st QueryStore, web fs.FS, log *slog.Logger, queryWait time.Duration, opts ...Option) *Server {
	return NewWithRegistry(NewSingleDatabaseRegistry(pool), st, web, log, queryWait, opts...)
}

func NewWithRegistry(registry DatabaseRegistry, st QueryStore, web fs.FS, log *slog.Logger, queryWait time.Duration, opts ...Option) *Server {
	s := &Server{registry: registry, store: st, web: web, log: log, queryWait: queryWait, exportSlots: make(chan struct{}, 1), version: "dev"}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Routes returns the configured handler.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Probes
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":    "ok",
			"version":   s.version,
			"commit":    s.commit,
			"buildDate": s.buildDate,
		})
	})
	mux.HandleFunc("GET /readyz", s.handleReady)

	// API
	mux.HandleFunc("GET /api/user", s.handleUser)
	mux.HandleFunc("GET /api/databases", s.handleDatabases)
	mux.HandleFunc("GET /api/meta", s.handleMeta)
	mux.HandleFunc("GET /api/schema", s.handleSchema)
	mux.HandleFunc("POST /api/query", s.handleQuery)
	mux.HandleFunc("POST /api/query/count", s.handleQueryCount)
	mux.HandleFunc("POST /api/query/cell", s.handleQueryCell)
	mux.HandleFunc("POST /api/export", s.handleExport)
	mux.HandleFunc("GET /api/tables", s.handleTables)
	mux.HandleFunc("GET /api/tables/{schema}/{table}/columns", s.handleColumns)
	mux.HandleFunc("GET /api/tables/{schema}/{table}/definition", s.handleViewDefinition)
	mux.HandleFunc("GET /api/tables/{schema}/{table}/fks", s.handleForeignKeys)
	mux.HandleFunc("GET /api/tables/{schema}/{table}/data", s.handleTableData)
	mux.HandleFunc("GET /api/tables/{schema}/{table}/data/cell", s.handleTableCell)
	mux.HandleFunc("GET /api/queries", s.handleListQueries)
	mux.HandleFunc("POST /api/queries", s.handleCreateQuery)
	mux.HandleFunc("PUT /api/queries/{id}", s.handleUpdateQuery)
	mux.HandleFunc("DELETE /api/queries/{id}", s.handleDeleteQuery)

	// MCP (stateless Streamable HTTP, optionally protected by Descope OAuth)
	mcpHandler := s.mcpHandler()
	mux.Handle("GET /mcp", mcpHandler)
	mux.Handle("POST /mcp", mcpHandler)
	mux.Handle("DELETE /mcp", mcpHandler)
	if s.mcpAuthorization != nil {
		mux.Handle("OPTIONS /mcp", mcpHandler)
		metadataHandler := s.mcpAuthorization.metadataHandler()
		mux.Handle("GET /.well-known/oauth-protected-resource", metadataHandler)
		mux.Handle("OPTIONS /.well-known/oauth-protected-resource", metadataHandler)
	}

	// Static UI
	mux.Handle("GET /", staticHandler(s.web, s.version))

	return securityHeaders(logging(s.log, requireCloudflareAccess(s.requireCloudflareAccess, s.cloudflareAccess, s.log, mux)))
}

func (s *Server) handleUser(w http.ResponseWriter, r *http.Request) {
	u := cloudflareAccessUser(r)
	writeJSON(w, http.StatusOK, map[string]string{"provider": u.Provider, "email": u.Email})
}
