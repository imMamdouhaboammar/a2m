package multiplex

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/approval"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/session"
)

func writeAgenticJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) registerAgenticRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/approvals", s.requireAuthMiddleware(s.handleApprovalsList, http.MethodGet))
	mux.HandleFunc("/api/approvals/respond", s.requireAuthMiddleware(s.handleApprovalRespond, http.MethodPost))
	mux.HandleFunc("/api/agentic/sessions", s.requireAuthMiddleware(s.handleAgenticSessionsList, http.MethodGet))
	mux.HandleFunc("/api/agentic/sessions/ledger", s.requireAuthMiddleware(s.handleAgenticSessionLedger, http.MethodGet))
	mux.HandleFunc("/api/agentic/sessions/inject", s.requireAuthMiddleware(s.handleAgenticSessionInject, http.MethodPost))
}

func (s *Server) attachApprovalBroadcaster() {
	if s.registry == nil || s.registry.ApprovalBroker() == nil || s.hub == nil {
		return
	}
	broker := s.registry.ApprovalBroker()
	broker.OnProposal = func(p *approval.Proposal) {
		if p == nil {
			return
		}
		data, err := json.Marshal(p)
		if err != nil {
			return
		}
		s.hub.Broadcast(SessionEvent{
			Source:    "approval",
			Type:      EventOutput,
			PID:       0,
			Command:   "approval",
			Stream:    "approval_requested",
			Text:      string(data),
			Timestamp: time.Now(),
		})
	}
}

func (s *Server) handleApprovalsList(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.registry.ApprovalBroker() == nil {
		writeAgenticJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval broker unavailable"})
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	pending := s.registry.ApprovalBroker().ListPending(sessionID)
	if pending == nil {
		pending = []*approval.Proposal{}
	}
	writeAgenticJSON(w, http.StatusOK, map[string]interface{}{
		"pending": pending,
	})
}

func (s *Server) handleApprovalRespond(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.registry.ApprovalBroker() == nil {
		writeAgenticJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval broker unavailable"})
		return
	}
	var req struct {
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.Decision = strings.TrimSpace(req.Decision)
	if req.RequestID == "" {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "request_id is required"})
		return
	}
	if req.Decision == "" {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "decision is required"})
		return
	}

	proposal, err := s.registry.ApprovalBroker().Respond(req.RequestID, req.Decision, req.Note)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, approval.ErrProposalNotFound) {
			status = http.StatusNotFound
		}
		writeAgenticJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeAgenticJSON(w, http.StatusOK, proposal)
}

func (s *Server) handleAgenticSessionsList(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.registry.SessionStore() == nil {
		writeAgenticJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session store unavailable"})
		return
	}
	sessions, err := s.registry.SessionStore().List()
	if err != nil {
		writeAgenticJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sessions == nil {
		sessions = []*session.Session{}
	}
	writeAgenticJSON(w, http.StatusOK, map[string]interface{}{
		"sessions": sessions,
	})
}

func (s *Server) handleAgenticSessionLedger(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.registry.SessionStore() == nil {
		writeAgenticJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session store unavailable"})
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
		return
	}
	ledger, err := s.registry.SessionStore().BuildLedger(sessionID, nil)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeAgenticJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeAgenticJSON(w, http.StatusOK, ledger)
}

func (s *Server) handleAgenticSessionInject(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.registry.SessionStore() == nil {
		writeAgenticJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session store unavailable"})
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Message   string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.Message = strings.TrimSpace(req.Message)
	if req.SessionID == "" {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
		return
	}
	if req.Message == "" {
		writeAgenticJSON(w, http.StatusBadRequest, map[string]string{"error": "message is required"})
		return
	}

	sess, err := s.registry.SessionStore().InjectMessage(req.SessionID, req.Message)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeAgenticJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeAgenticJSON(w, http.StatusOK, sess)
}
