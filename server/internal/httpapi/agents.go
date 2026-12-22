package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/server/internal/config"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func agentAuthorized(cl Client, targetAgentID string) bool {
	if targetAgentID == "" {
		return false
	}
	if cl.AgentID != "" {
		return cl.AgentID == targetAgentID
	}
	return cl.ID == "agent:"+targetAgentID
}

// Agent-facing endpoints.
//
// Topology (D2): the server and the packing PCs share a LAN and the server pulls, so an
// agent (a) listens per printer for the server to connect to, and (b) sends these three
// messages. Nothing here can dispatch a job or read business data: an agent token is
// scoped to the agent routes only.

func (s *Server) agentRegister(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent support is not enabled")
		return
	}
	var p agentapi.RegisterRequest
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(p.AgentID) == "" {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "agent_id is required")
		return
	}
	cl := ClientFrom(r.Context())
	if !agentAuthorized(cl, p.AgentID) {
		writeErr(w, http.StatusForbidden, "forbidden", "agent token is not authorized for agent_id "+p.AgentID)
		return
	}

	// Atomically spend a one-time bootstrap token before registering or issuing a durable
	// credential so concurrent replays cannot mint multiple agent tokens.
	exchangeBootstrap := cl.Kind == token.KindAgentBootstrap && s.tokens != nil && cl.TokenID != ""
	if exchangeBootstrap {
		if _, err := s.tokens.Consume(r.Context(), cl.TokenID); err != nil {
			if errors.Is(err, token.ErrRevoked) {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "bootstrap token has already been used")
				return
			}
			writeErr(w, http.StatusInternalServerError, "token_failed", "could not spend bootstrap token: "+err.Error())
			return
		}
	}

	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	out := map[string]any{
		"printers": len(p.Printers),
		"note":     "your printers are now dispatchable; the server will connect to agent_addr",
	}

	if exchangeBootstrap {
		ttl := s.agentTTL
		if ttl <= 0 {
			ttl = 365 * 24 * time.Hour
		}
		t, secret, err := s.tokens.Issue(r.Context(), token.IssueRequest{
			ClientID: "agent:" + p.AgentID, Role: token.RoleClient, Kind: token.KindAgent,
			AgentID: p.AgentID, TTL: ttl, Note: "agent credential",
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "token_failed", err.Error())
			return
		}
		credential = secret
		out["token"] = secret
		out["token_id"] = t.ID
		out["expires"] = t.ExpiresAt
		s.log.Info("agent credential exchanged", "agent_id", p.AgentID, "token_id", t.ID)
	}
	agent, err := s.agents.Register(p, strings.TrimSpace(credential))
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	// Newly registered printers need live drivers; Sync is idempotent for existing ones.
	if err := s.mgr.Sync(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, "sync_failed", err.Error())
		return
	}

	out["agent"] = agent
	for _, pr := range p.Printers {
		if pr.LocalQueue {
			out["note"] = "Agent pulls queued documents over authenticated HTTP"
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) agentHeartbeat(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent support is not enabled")
		return
	}
	var p agentapi.HeartbeatRequest
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if !agentAuthorized(ClientFrom(r.Context()), p.AgentID) {
		writeErr(w, http.StatusForbidden, "forbidden", "agent token is not authorized for agent_id "+p.AgentID)
		return
	}
	if err := s.agents.Heartbeat(p); err != nil {
		writeErr(w, http.StatusNotFound, "agent_not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "at": time.Now().UTC()})
}

// agentTokenRefresh mints a fresh durable agent credential for the authenticated agent.
// The caller's current token is intentionally left active until the agent persists the new
// one and calls agentTokenAck, so a dropped response can never brick a remote device.
func (s *Server) agentTokenRefresh(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil || s.tokens == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent token refresh is not enabled")
		return
	}
	cl := ClientFrom(r.Context())
	if cl.Kind != token.KindAgent || cl.AgentID == "" {
		writeErr(w, http.StatusForbidden, "forbidden", "token refresh requires a durable agent credential")
		return
	}
	ttl := s.agentTTL
	if ttl <= 0 {
		ttl = 365 * 24 * time.Hour
	}
	t, secret, err := s.tokens.Issue(r.Context(), token.IssueRequest{
		ClientID: "agent:" + cl.AgentID,
		Role:     token.RoleClient,
		Kind:     token.KindAgent,
		AgentID:  cl.AgentID,
		TTL:      ttl,
		Note:     "agent credential (auto-refreshed)",
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "token_failed", "could not issue refreshed agent token: "+err.Error())
		return
	}
	s.log.Info("agent credential refreshed", "agent_id", cl.AgentID, "old_token_id", cl.TokenID, "new_token_id", t.ID)
	writeJSON(w, http.StatusOK, agentapi.TokenRefreshResponse{
		Token:      secret,
		TokenID:    t.ID,
		OldTokenID: cl.TokenID,
		ExpiresAt:  t.ExpiresAt,
	})
}

// agentTokenAck retires the previous agent token after the agent has safely saved and
// switched to its new credential.
func (s *Server) agentTokenAck(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil || s.tokens == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent token refresh is not enabled")
		return
	}
	cl := ClientFrom(r.Context())
	if cl.Kind != token.KindAgent || cl.AgentID == "" {
		writeErr(w, http.StatusForbidden, "forbidden", "token ack requires a durable agent credential")
		return
	}
	var req agentapi.TokenAckRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	oldID := strings.TrimSpace(req.OldTokenID)
	if oldID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "old_token_id is required")
		return
	}
	if oldID == cl.TokenID {
		writeErr(w, http.StatusConflict, "invalid_request", "cannot retire the currently active token")
		return
	}
	oldTok, err := s.tokens.Get(r.Context(), oldID)
	if err != nil {
		writeTokenErr(w, err)
		return
	}
	if oldTok.Kind != token.KindAgent || oldTok.AgentID != cl.AgentID {
		writeErr(w, http.StatusForbidden, "forbidden", "token does not belong to this agent")
		return
	}
	if _, err := s.tokens.Revoke(r.Context(), oldID); err != nil && !errors.Is(err, token.ErrRevoked) {
		writeTokenErr(w, err)
		return
	}
	s.log.Info("agent old credential retired", "agent_id", cl.AgentID, "old_token_id", oldID, "active_token_id", cl.TokenID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked_token_id": oldID})
}

func (s *Server) agentPrinterStatus(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent support is not enabled")
		return
	}
	targetAgentID := r.PathValue("agent_id")
	if !agentAuthorized(ClientFrom(r.Context()), targetAgentID) {
		writeErr(w, http.StatusForbidden, "forbidden", "agent token is not authorized for agent_id "+targetAgentID)
		return
	}
	var st agentapi.Status
	if err := decodeJSON(r, &st); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if err := s.agents.Status(targetAgentID, r.PathValue("printer_id"), st); err != nil {
		writeErr(w, http.StatusNotFound, "agent_not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent support is not enabled")
		return
	}
	items := s.agents.List()
	secs, _ := strconv.Atoi(r.URL.Query().Get("healthy_within_seconds"))
	ttl := 60 * time.Second
	if secs > 0 {
		ttl = time.Duration(secs) * time.Second
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":   items,
		"count":   len(items),
		"healthy": s.agents.Healthy(ttl),
	})
}

func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "agent support is not enabled")
		return
	}
	id := r.PathValue("agent_id")
	gone := s.agents.Deregister(id)
	// Sync first so no new jobs can be submitted to the removed printers while we fail
	// the existing queued ones, and stop workers for removed printers.
	_ = s.mgr.Sync(r.Context())
	for _, pid := range gone {
		s.jobs.StopPrinter(pid)
	}
	// Anything queued for that agent's printers will never print: fail it loudly instead
	// of leaving it to look like work in progress.
	failed := s.jobs.FailOnAgentLost(r.Context(), gone, "agent "+id+" was deregistered")
	// Revoke all issued credentials for this agent so it cannot immediately re-register.
	if s.tokens != nil {
		if toks, err := s.tokens.List(r.Context(), "agent:"+id); err == nil {
			for _, tok := range toks {
				if tok.RevokedAt == nil {
					_, _ = s.tokens.Revoke(r.Context(), tok.ID)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":            id,
		"printers_removed": gone,
		"jobs_failed":      failed,
	})
}

// enrollAgent mints a one-time bootstrap token for a new edge agent. A stolen bootstrap
// token is worthless after a single use, which is what makes it safe to paste into an
// install script.
func (s *Server) enrollAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentID  string `json:"agent_id"`
		Site     string `json:"site"`
		Hostname string `json:"hostname"`
		OS       string `json:"os"`
		TTL      string `json:"ttl"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if s.tokens == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "token service unavailable")
		return
	}
	agentID := strings.TrimSpace(body.AgentID)
	if agentID == "" {
		agentID = strings.TrimSpace(body.Hostname)
	}
	cl := ClientFrom(r.Context())
	clientID := "agent:" + agentID
	if agentID == "" {
		// Only an operator can issue an invitation without an identity.
		// The installing agent must supply one before spending it.
		if !cl.IsAdmin() {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request",
				"agent_id or hostname is required to redeem an enrollment token")
			return
		}
		clientID = "agent-enrollment"
	}
	req := token.IssueRequest{
		ClientID: clientID,
		Role:     token.RoleClient,
		Kind:     token.KindAgentBootstrap,
		Note:     strings.TrimSpace(strings.Join([]string{body.Site, body.OS}, " ")),
		AgentID:  agentID,
	}
	if body.TTL != "" {
		d, err := config.ParseDuration(body.TTL)
		if err != nil {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
			return
		}
		req.TTL = d
	} else if s.agentEnrollTTL > 0 {
		req.TTL = s.agentEnrollTTL
	} else {
		req.TTL = 24 * time.Hour
	}
	// cps-agent -enroll calls this with the operator's bootstrap token and registers with
	// the replacement. Atomically spend the caller's token before issuing the replacement so
	// concurrent replays cannot mint multiple tokens.
	if cl.Kind == token.KindAgentBootstrap && cl.TokenID != "" {
		if _, err := s.tokens.Consume(r.Context(), cl.TokenID); err != nil {
			if errors.Is(err, token.ErrRevoked) {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "enrollment token has already been used")
				return
			}
			writeErr(w, http.StatusInternalServerError, "token_failed", "could not spend the enrollment token: "+err.Error())
			return
		}
	}
	t, secret, err := s.tokens.Issue(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	s.log.Info("agent credential issued", "agent_id", agentID, "site", body.Site, "token_id", t.ID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":    secret,
		"agent_id": agentID,
		"prefix":   token.Display(t),
		"expires":  t.ExpiresAt,
		"enroll":   "cps-agent -enroll " + secret,
		"warning":  "one-time token: it stops working as soon as the agent enrolls",
	})
}
