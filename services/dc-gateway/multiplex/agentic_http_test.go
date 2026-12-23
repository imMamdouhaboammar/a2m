package multiplex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/approval"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/auth"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/mcp"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/process"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/session"
)

func newTestAgenticServer(t *testing.T) (*Server, *http.ServeMux) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("A2M_SESSIONS_DIR", filepath.Join(tmp, "sessions"))
	t.Setenv("A2M_APPROVALS_DIR", filepath.Join(tmp, "approvals"))
	t.Setenv("A2M_AUTH_DIR", filepath.Join(tmp, "auth"))

	sup := process.NewSupervisor()
	hub := NewMultiplexHub(sup, "")
	reg := mcp.NewRegistry(sup, nil, nil, nil)
	s := NewServer(reg, sup, hub, nil)

	mux := http.NewServeMux()
	s.registerAgenticRoutes(mux)
	return s, mux
}

func TestAgenticHTTPApprovalsListAndRespond(t *testing.T) {
	s, mux := newTestAgenticServer(t)
	broker := s.registry.ApprovalBroker()
	if broker == nil {
		t.Fatal("expected approval broker to be initialized")
	}

	p1, err := broker.Propose("sess-1", "execute_command", []byte(`{"command":"rm -rf /tmp/foo"}`), []byte(`{}`), "destructive test")
	if err != nil {
		t.Fatalf("propose p1: %v", err)
	}
	p2, err := broker.Propose("sess-2", "execute_command", []byte(`{"command":"git push --force"}`), []byte(`{}`), "force push")
	if err != nil {
		t.Fatalf("propose p2: %v", err)
	}

	// List all pending approvals.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/approvals", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/approvals: got %d: %s", rec.Code, rec.Body.String())
	}
	var allResp struct {
		Pending []*approval.Proposal `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &allResp); err != nil {
		t.Fatal(err)
	}
	if len(allResp.Pending) != 2 {
		t.Fatalf("expected 2 pending proposals, got %d", len(allResp.Pending))
	}

	// Filter by session_id.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/approvals?session_id=sess-1", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/approvals?session_id=sess-1: got %d: %s", rec.Code, rec.Body.String())
	}
	var filteredResp struct {
		Pending []*approval.Proposal `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &filteredResp); err != nil {
		t.Fatal(err)
	}
	if len(filteredResp.Pending) != 1 || filteredResp.Pending[0].RequestID != p1.RequestID {
		t.Fatalf("expected only %s, got %+v", p1.RequestID, filteredResp.Pending)
	}

	// Approve p1.
	body, _ := json.Marshal(map[string]string{
		"request_id": p1.RequestID,
		"decision":   "approve",
		"note":       "looks safe",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/respond", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/approvals/respond (approve): got %d: %s", rec.Code, rec.Body.String())
	}
	var approved approval.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &approved); err != nil {
		t.Fatal(err)
	}
	if approved.Status != approval.StatusApproved || approved.Note != "looks safe" {
		t.Fatalf("unexpected approved proposal: %+v", approved)
	}

	// Deny p2.
	body, _ = json.Marshal(map[string]string{
		"request_id": p2.RequestID,
		"decision":   "deny",
		"note":       "not allowed",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/respond", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/approvals/respond (deny): got %d: %s", rec.Code, rec.Body.String())
	}
	var denied approval.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &denied); err != nil {
		t.Fatal(err)
	}
	if denied.Status != approval.StatusDenied {
		t.Fatalf("unexpected denied proposal: %+v", denied)
	}

	// Invalid decision -> 400.
	body, _ = json.Marshal(map[string]string{
		"request_id": p1.RequestID,
		"decision":   "maybe",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/respond", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid decision, got %d: %s", rec.Code, rec.Body.String())
	}

	// Missing proposal -> 404.
	body, _ = json.Marshal(map[string]string{
		"request_id": "apr_000000000000000000000000",
		"decision":   "approve",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/respond", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown request_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// Invalid JSON body -> 400.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/respond", bytes.NewBufferString("{bad"))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad JSON, got %d", rec.Code)
	}
}

func TestAgenticHTTPSessionsLedgerAndInject(t *testing.T) {
	s, mux := newTestAgenticServer(t)
	store := s.registry.SessionStore()
	if store == nil {
		t.Fatal("expected session store to be initialized")
	}

	workspace := t.TempDir()
	sess, err := store.Start("sess-http", "HTTP test session", workspace, []string{"pass tests"}, false)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if _, err := store.RecordObservation(sess.ID, "step-1", "shell_exec", `{"command":"echo ok"}`, "ok", false, true); err != nil {
		t.Fatalf("record obs: %v", err)
	}

	// List sessions.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/agentic/sessions", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/agentic/sessions: got %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Sessions []*session.Session `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 1 || listResp.Sessions[0].ID != "sess-http" {
		t.Fatalf("unexpected sessions list: %+v", listResp.Sessions)
	}

	// Get ledger.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/agentic/sessions/ledger?session_id=sess-http", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/agentic/sessions/ledger: got %d: %s", rec.Code, rec.Body.String())
	}
	var ledger session.CompactLedger
	if err := json.Unmarshal(rec.Body.Bytes(), &ledger); err != nil {
		t.Fatal(err)
	}
	if ledger.SessionID != "sess-http" {
		t.Fatalf("expected ledger for sess-http, got %q", ledger.SessionID)
	}

	// Ledger missing session_id -> 400.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/agentic/sessions/ledger", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing session_id, got %d", rec.Code)
	}

	// Ledger unknown session_id -> 404.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/agentic/sessions/ledger?session_id=missing-sess", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown session_id, got %d", rec.Code)
	}

	// Inject message.
	body, _ := json.Marshal(map[string]string{
		"session_id": "sess-http",
		"message":    "focus on unit tests first",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/agentic/sessions/inject", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/agentic/sessions/inject: got %d: %s", rec.Code, rec.Body.String())
	}
	var updated session.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.PendingMessages) != 1 || updated.PendingMessages[0] != "focus on unit tests first" {
		t.Fatalf("expected injected message, got %+v", updated.PendingMessages)
	}

	// Inject empty message -> 400.
	body, _ = json.Marshal(map[string]string{
		"session_id": "sess-http",
		"message":    "   ",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/agentic/sessions/inject", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty message, got %d", rec.Code)
	}

	// Inject unknown session -> 404.
	body, _ = json.Marshal(map[string]string{
		"session_id": "missing-sess",
		"message":    "hello",
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/agentic/sessions/inject", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown session inject, got %d", rec.Code)
	}
}

func TestAgenticHTTPSecurityMiddlewareAndBroadcaster(t *testing.T) {
	s, mux := newTestAgenticServer(t)

	// Untrusted Host rejected with 403.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example.com/api/approvals", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted host, got %d", rec.Code)
	}

	// Wrong HTTP method rejected with 405.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/agentic/sessions", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for wrong method, got %d", rec.Code)
	}

	// Verify approval broadcaster pushes live notification onto hub.
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	sub := &clientSubscription{
		conn:     serverConn,
		sendCh:   make(chan string, 8),
		done:     make(chan struct{}),
		watchAll: true,
	}
	s.hub.mu.Lock()
	s.hub.clients[serverConn] = sub
	s.hub.mu.Unlock()
	go sub.writeLoop()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.clients, serverConn)
		s.hub.mu.Unlock()
		sub.close()
	}()

	p, err := s.registry.ApprovalBroker().Propose("sess-bcast", "execute_command", []byte(`{"command":"sudo ls"}`), []byte(`{}`), "sudo")
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(clientConn).ReadString('\n')
	if err != nil {
		t.Fatalf("read broadcast: %v", err)
	}
	var ev SessionEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("unmarshal broadcast event: %v", err)
	}
	if ev.PID != 0 || ev.Command != "approval" || ev.Stream != "approval_requested" {
		t.Fatalf("unexpected broadcast event: %+v", ev)
	}
	var payload approval.Proposal
	if err := json.Unmarshal([]byte(ev.Text), &payload); err != nil {
		t.Fatalf("unmarshal proposal text: %v", err)
	}
	if payload.RequestID != p.RequestID {
		t.Fatalf("expected request_id %s in broadcast, got %s", p.RequestID, payload.RequestID)
	}
}

func TestAgenticHTTPRequiresAuthWhenEnabled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("A2M_SESSIONS_DIR", filepath.Join(tmp, "sessions"))
	t.Setenv("A2M_APPROVALS_DIR", filepath.Join(tmp, "approvals"))
	t.Setenv("A2M_AUTH_DIR", filepath.Join(tmp, "auth"))

	sup := process.NewSupervisor()
	hub := NewMultiplexHub(sup, "")
	reg := mcp.NewRegistry(sup, nil, nil, nil)
	const token = "dc_sec_test_auth_token_12345"
	authMgr := auth.NewAuthenticator(token, auth.RoleAdmin, true)
	s := NewServer(reg, sup, hub, authMgr)

	mux := http.NewServeMux()
	s.registerAgenticRoutes(mux)

	workspace := t.TempDir()
	sess, err := s.registry.SessionStore().Start("sess-auth", "Auth test", workspace, []string{"r1"}, false)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	prop, err := s.registry.ApprovalBroker().Propose(sess.ID, "execute_command", []byte(`{"command":"sudo id"}`), []byte(`{}`), "sudo")
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/approvals", ""},
		{http.MethodPost, "/api/approvals/respond", `{"request_id":"` + prop.RequestID + `","decision":"approve"}`},
		{http.MethodGet, "/api/agentic/sessions", ""},
		{http.MethodGet, "/api/agentic/sessions/ledger?session_id=" + sess.ID, ""},
		{http.MethodPost, "/api/agentic/sessions/inject", `{"session_id":"` + sess.ID + `","message":"hi"}`},
	}

	// Without token -> 401 on all 5 routes.
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, "http://127.0.0.1"+rt.path, bytes.NewBufferString(rt.body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: expected 401, got %d: %s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}

	// With valid Bearer token -> 200 on all 5 routes.
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, "http://127.0.0.1"+rt.path, bytes.NewBufferString(rt.body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s with token: expected 200, got %d: %s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}
}
