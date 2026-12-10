package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/descope-sample-apps/pgpeek/internal/db"
	"github.com/descope-sample-apps/pgpeek/internal/store"
)

const testCloudflareAUD = "app-aud-tag"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newCloudflareJWTTestServer(t *testing.T, q Querier, opts ...Option) (*httptest.Server, *fakeDescopeServer, *syncBuffer) {
	t.Helper()
	idp := newFakeDescopeServer(t)
	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logs := &syncBuffer{}
	verifier := newCloudflareAccessVerifier(context.Background(), idp.metadata.Issuer, idp.server.URL+"/jwks", []string{"other-aud", testCloudflareAUD})
	registry := fakeRegistry{
		defaultID: "primary",
		metadata:  []db.PoolMetadata{{ID: "primary", Name: "Primary"}},
		pools:     map[string]Querier{"primary": q},
	}
	opts = append([]Option{RequireCloudflareAccess(true), WithCloudflareAccessVerifier(verifier)}, opts...)
	srv := NewWithRegistry(registry, st, fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("x")}},
		slog.New(slog.NewJSONHandler(logs, nil)), time.Second, opts...)
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	return ts, idp, logs
}

func cloudflareToken(t *testing.T, idp *fakeDescopeServer, overrides map[string]any) string {
	t.Helper()
	claims := map[string]any{"aud": []string{testCloudflareAUD}, "email": "alice@example.com", "scope": nil}
	for k, v := range overrides {
		claims[k] = v
	}
	return idp.token(t, testCloudflareAUD, claims)
}

func TestCloudflareAccessJWTVerification(t *testing.T) {
	ts, idp, _ := newCloudflareJWTTestServer(t, &fakeQuerier{})
	cases := []struct {
		name     string
		token    string
		status   int
		identity string
	}{
		{"valid user", cloudflareToken(t, idp, nil), http.StatusOK, "alice@example.com"},
		{"service token", cloudflareToken(t, idp, map[string]any{"email": nil, "common_name": "svc.access"}), http.StatusOK, "svc.access"},
		{"expired", cloudflareToken(t, idp, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), http.StatusForbidden, ""},
		{"wrong audience", cloudflareToken(t, idp, map[string]any{"aud": []string{"someone-else"}}), http.StatusForbidden, ""},
		{"wrong issuer", cloudflareToken(t, idp, map[string]any{"iss": "https://evil.cloudflareaccess.com"}), http.StatusForbidden, ""},
		{"no identity", cloudflareToken(t, idp, map[string]any{"email": nil}), http.StatusForbidden, ""},
		{"malformed email claim", cloudflareToken(t, idp, map[string]any{"email": 42}), http.StatusForbidden, ""},
		{"missing", "", http.StatusForbidden, ""},
		{"garbage", "not-a-jwt", http.StatusForbidden, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/user", nil)
			if tc.token != "" {
				req.Header.Set(cloudflareAccessJWTHeader, tc.token)
			}
			// A spoofed email header must never become the identity.
			req.Header.Set(cloudflareAccessEmailHeader, "mallory@example.com")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if tc.status != http.StatusOK {
				return
			}
			var user map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if user["email"] != tc.identity || user["provider"] != "cloudflare-access" {
				t.Fatalf("user = %v, want %s", user, tc.identity)
			}
		})
	}

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}
}

type headerTransport struct {
	header http.Header
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.header {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connectMCPWithHeader(t *testing.T, ts *httptest.Server, header http.Header) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "pgpeek-test", Version: "v0.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             ts.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: headerTransport{header: header}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func piiQuerier() *fakeQuerier {
	return &fakeQuerier{result: &db.Result{
		Columns:  []string{"id", "email", "note", "payload"},
		Rows:     [][]any{{int64(7), "bob@example.com", "from 10.1.2.3 by carol@example.com", json.RawMessage(`{"seen":"2001:db8:1:2::1"}`)}},
		RowCount: 1,
	}}
}

const auditSQL = "select * from users where email = 'bob@example.com' and id = 4242"

func TestMCPQueryMasksPIIAndAuditsVerifiedIdentity(t *testing.T) {
	ts, idp, logs := newCloudflareJWTTestServer(t, piiQuerier())
	session := connectMCPWithHeader(t, ts, http.Header{cloudflareAccessJWTHeader: {cloudflareToken(t, idp, nil)}})

	output := decodeMCPOutput[mcpQueryOutput](t, callMCPTool(t, session, "query", map[string]any{"sql": auditSQL}))
	want := []any{float64(7), "<masked>", "from 10.1.x.x by <email>", map[string]any{"seen": "2001:db8:x"}}
	got, _ := json.Marshal(output.Rows[0])
	wantJSON, _ := json.Marshal(want)
	if string(got) != string(wantJSON) {
		t.Fatalf("row = %s, want %s", got, wantJSON)
	}

	line := auditLine(t, logs.String(), "mcp tool")
	if line["identity"] != "alice@example.com" || line["tool"] != "query" || line["databaseID"] != "primary" || line["rows"] != float64(1) || line["error"] != false {
		t.Fatalf("audit line = %v", line)
	}
	if line["sql"] != "select * from users where email = '' and id = 0" {
		t.Fatalf("audit sql = %q", line["sql"])
	}
	if strings.Contains(logs.String(), "bob@example.com") || strings.Contains(logs.String(), "4242") {
		t.Fatalf("logs leaked literals: %s", logs.String())
	}
}

func TestMCPQueryUnmasked(t *testing.T) {
	ts, idp, _ := newCloudflareJWTTestServer(t, piiQuerier(), MCPUnmasked(true))
	session := connectMCPWithHeader(t, ts, http.Header{cloudflareAccessJWTHeader: {cloudflareToken(t, idp, nil)}})
	output := decodeMCPOutput[mcpQueryOutput](t, callMCPTool(t, session, "query", map[string]any{"sql": "select 1"}))
	if output.Rows[0][1] != "bob@example.com" {
		t.Fatalf("row = %v, want unmasked", output.Rows[0])
	}
}

func TestAPIQueryAuditsVerifiedIdentity(t *testing.T) {
	ts, idp, logs := newCloudflareJWTTestServer(t, piiQuerier())
	body, _ := json.Marshal(queryRequest{SQL: auditSQL})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/query", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(cloudflareAccessJWTHeader, cloudflareToken(t, idp, nil))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	result := decode[db.Result](t, resp)
	if result.Rows[0][1] != "bob@example.com" {
		t.Fatalf("web UI rows must stay unmasked, got %v", result.Rows[0])
	}
	line := auditLine(t, logs.String(), "api query")
	if line["identity"] != "alice@example.com" || line["sql"] != "select * from users where email = '' and id = 0" || line["rows"] != float64(1) {
		t.Fatalf("audit line = %v", line)
	}
}

func auditLine(t *testing.T, logs, msg string) map[string]any {
	t.Helper()
	for _, raw := range strings.Split(strings.TrimSpace(logs), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(raw), &line) == nil && line["msg"] == msg {
			return line
		}
	}
	t.Fatalf("no %q audit line in logs:\n%s", msg, logs)
	return nil
}

func TestNewCloudflareAccessVerifier(t *testing.T) {
	v := NewCloudflareAccessVerifier(context.Background(), "team.cloudflareaccess.com", []string{testCloudflareAUD})
	if v.verifier == nil || len(v.aud) != 1 {
		t.Fatalf("verifier = %+v", v)
	}
}

func TestMCPIdentityFallbacks(t *testing.T) {
	cases := []struct {
		name string
		req  *mcp.CallToolRequest
		want string
	}{
		{"no request", nil, "anonymous"},
		{"no extra", &mcp.CallToolRequest{}, "anonymous"},
		{"descope token", &mcp.CallToolRequest{Extra: &mcp.RequestExtra{TokenInfo: &auth.TokenInfo{UserID: "U1"}}}, "U1"},
		{"email header", &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{cloudflareAccessEmailHeader: {" a@example.com "}}}}, "a@example.com"},
		{"blank email header", &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{cloudflareAccessEmailHeader: {"  "}}}}, "anonymous"},
		{"nothing", &mcp.CallToolRequest{Extra: &mcp.RequestExtra{}}, "anonymous"},
	}
	for _, tc := range cases {
		if got := mcpIdentity(context.Background(), tc.req); got != tc.want {
			t.Errorf("%s: mcpIdentity = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCloudflareAccessVerifierEnforcedWithoutRequireFlag(t *testing.T) {
	ts, _, _ := newCloudflareJWTTestServer(t, &fakeQuerier{}, RequireCloudflareAccess(false))
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/user", nil)
	req.Header.Set(cloudflareAccessEmailHeader, "mallory@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 whenever a verifier is configured", resp.StatusCode)
	}
}

func TestMCPQueryErrorMasksValuesAndAuditsDefaultDatabase(t *testing.T) {
	q := &fakeQuerier{err: &pgconn.PgError{Message: `invalid input syntax for type integer: "bob@example.com"`, Code: "22P02"}}
	ts, idp, logs := newCloudflareJWTTestServer(t, q)
	session := connectMCPWithHeader(t, ts, http.Header{cloudflareAccessJWTHeader: {cloudflareToken(t, idp, nil)}})

	result := callMCPTool(t, session, "query", map[string]any{"sql": "select email::int from users"})
	if text := mcpText(t, result); !result.IsError || strings.Contains(text, "bob@example.com") || !strings.Contains(text, "<email>") {
		t.Fatalf("error result = %v %q, want masked error", result.IsError, text)
	}
	line := auditLine(t, logs.String(), "mcp tool")
	if line["databaseID"] != "primary" || line["error"] != true {
		t.Fatalf("audit line = %v, want default databaseID on failure", line)
	}
}
