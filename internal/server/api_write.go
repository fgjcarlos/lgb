package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/plcstore"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
	"github.com/fgjcarlos/lgb/internal/tagvalue"
	"github.com/fgjcarlos/lgb/internal/writeguard"
)

// plcstoreTagReader adapts *plcstore.Store to writeguard.TagReadable.
// It reads Writable, DCMDEnabled and OPCUAEnabled from the plc_tags table.
// DCMDEnabled was added in PR3-pre (PCS-CFG-5.2) and OPCUAEnabled in the
// OPC UA write surface (PCS-CFG-5.3); both default to false on existing rows
// via the idempotent ALTER TABLE migrations.
type plcstoreTagReader struct {
	store *plcstore.Store
}

// NewPLCStoreTagReader adapts a *plcstore.Store to writeguard.TagReadable.
//
// It is exported so cmd/lgb/cmd can build the single shared write guard for
// the HTTP, DCMD and OPC UA surfaces without duplicating the adapter.
//
// (PCS-CFG-5.2, PCS-CFG-5.3, T6)
func NewPLCStoreTagReader(store *plcstore.Store) writeguard.TagReadable {
	return &plcstoreTagReader{store: store}
}

func (r *plcstoreTagReader) TagMeta(ctx context.Context, plcName, tagName string) (writeguard.TagMeta, bool) {
	p, err := r.store.Get(ctx, plcName)
	if err != nil {
		return writeguard.TagMeta{}, false
	}
	for _, t := range p.Tags {
		if t.Name == tagName {
			return writeguard.TagMeta{
				Writable:     t.Writable,
				DCMDEnabled:  t.DCMDEnabled,
				OPCUAEnabled: t.OPCUAEnabled,
			}, true
		}
	}
	return writeguard.TagMeta{}, false
}

// writeTagRequest is the JSON body for POST .../write.
//
// Value is decoded with UseNumber, so numbers arrive as json.Number and keep
// full Int64/UInt64 precision until tagvalue.Coerce converts them to the
// tag's declared type.
type writeTagRequest struct {
	Value any `json:"value"`
}

// registerWriteRoutes wires the write endpoint onto mux.
// It is only registered when both plcStore and writeGuard are non-nil.
// All roles may attempt a write; the Guard decides the outcome.
// (TWA-HTTP-3.1)
func (s *Server) registerWriteRoutes(mux *http.ServeMux) {
	if s.plcStore == nil || s.writeGuard == nil {
		return
	}
	if s.authTokens != nil {
		mws := []func(http.Handler) http.Handler{
			authMiddleware(s.authTokens),
			auth.RequireRole(auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin),
		}
		mux.Handle("POST /api/plcs/{plc}/tags/{tag}/write",
			withMiddleware(http.HandlerFunc(s.handleWriteTag), mws...))
	} else {
		mux.HandleFunc("POST /api/plcs/{plc}/tags/{tag}/write", s.handleWriteTag)
	}
}

// handleWriteTag serves POST /api/plcs/{plc}/tags/{tag}/write.
//
// Flow:
//  1. Decode body → extract value; 400 on malformed.
//  2. Look up tag in plcStore; 404 tag_not_found if absent.
//  3. Extract Claims → actor; coerce value to the tag's declared type (on
//     failure emit audit deny "invalid value", return 400 invalid_value —
//     issue #61); call guard.AuthorizeHTTP.
//  4. On deny: emit audit deny event, return 403 write_denied.
//  5. On allow: call plcMgr.WriteTag; emit audit allow event, return 200.
//
// Audit MUST be emitted BEFORE the handler returns on both allow and deny.
// (TWA-HTTP-3.1, TWA-AUDIT-4.1)
func (s *Server) handleWriteTag(w http.ResponseWriter, r *http.Request) {
	plcName := r.PathValue("plc")
	tagName := r.PathValue("tag")

	// Step 1 — decode body.
	var req writeTagRequest
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}

	// Step 2 — verify tag exists in plcStore. (TWA-ENFORCE-2.3)
	plc, err := s.plcStore.Get(r.Context(), plcName)
	if err != nil {
		if errors.Is(err, plcstore.ErrPLCNotFound) {
			writeAPIError(w, http.StatusNotFound, "tag_not_found", "PLC or tag not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "could not look up PLC")
		return
	}
	tagFound := false
	declaredType := ""
	for _, t := range plc.Tags {
		if t.Name == tagName {
			tagFound = true
			declaredType = t.Type
			break
		}
	}
	if !tagFound {
		writeAPIError(w, http.StatusNotFound, "tag_not_found", "tag not found")
		return
	}

	// Step 3 — extract actor from JWT claims.
	actor := writeguard.Actor{}
	if claims, ok := auth.ClaimsFromContext(r.Context()); ok {
		actor.Username = claims.Username
		actor.Role = claims.Role
	}

	// Coerce the value to the tag's declared Sparkplug type before it reaches
	// the guard or the driver: the driver picks the on-wire CIP type from the
	// Go type, so a raw JSON number would always be written as LREAL. Strict
	// JSON — strings are never parsed as numbers or booleans. (issue #61)
	val, err := tagvalue.Coerce(req.Value, declaredType)
	if err != nil {
		s.emitWriteAudit(r, plcName, tagName, req.Value, "deny", "invalid value", "http", actor.Username)
		writeAPIError(w, http.StatusBadRequest, "invalid_value", tagvalue.Message(err))
		return
	}
	req.Value = val

	// Authorize — gate 1 (master switch) + gate 2 (ACL).
	decision := s.writeGuard.AuthorizeHTTP(r.Context(), actor, plcName, tagName, req.Value)

	if !decision.Allowed {
		// Step 4 — deny path: audit THEN respond.
		s.emitWriteAudit(r, plcName, tagName, req.Value, "deny", decision.Reason, "http", actor.Username)
		writeAPIError(w, http.StatusForbidden, "write_denied", "write not permitted")
		return
	}

	// Step 5 — allow path: write then audit then respond.
	if s.plcMgr != nil {
		if err := s.plcMgr.WriteTag(plcName, tagName, req.Value); err != nil {
			s.emitWriteAudit(r, plcName, tagName, req.Value, "deny", fmt.Sprintf("write error: %v", err), "http", actor.Username)
			writeAPIError(w, http.StatusInternalServerError, "write_error", "write failed")
			return
		}
	}
	s.emitWriteAudit(r, plcName, tagName, req.Value, "allow", "", "http", actor.Username)
	w.WriteHeader(http.StatusOK)
}

// emitWriteAuditDetail emits a tag.write audit event with all fields supplied
// directly. It is nil-safe — if auditLog is nil, the call is a no-op.
// This is the canonical implementation; both the HTTP and DCMD paths use it.
// The DCMD path has no network-level request object, so it passes the
// dcmdAuditIP source marker instead of a client address. (TWA-AUDIT-4.1)
func (s *Server) emitWriteAuditDetail(plcName, tagName string, value any, outcome, reason, source, username, ip string) {
	if s.auditLog == nil {
		return
	}
	detail := fmt.Sprintf("plc=%s tag=%s value=%v outcome=%s source=%s", plcName, tagName, value, outcome, source)
	if reason != "" {
		detail += fmt.Sprintf(" reason=%s", reason)
	}
	_ = s.auditLog.Log(auth.AuditEvent{
		Action:   "tag.write",
		Username: username,
		Detail:   detail,
		IP:       ip,
	})
}

// dcmdAuditIP marks DCMD-sourced writes in the audit IP field: the command
// arrives through the MQTT broker, so no client address is available.
const dcmdAuditIP = "<mqtt-dcmd>"

// emitWriteAudit is the HTTP-path wrapper around emitWriteAuditDetail.
// It exists to preserve the existing call sites in handleWriteTag.
// (TWA-AUDIT-4.1)
func (s *Server) emitWriteAudit(r *http.Request, plcName, tagName string, value any, outcome, reason, source, username string) {
	s.emitWriteAuditDetail(plcName, tagName, value, outcome, reason, source, username, s.clientAddr(r))
}

// declaredTagType returns the declared Sparkplug type of plcName/tag; ok is
// false when the store is absent, the lookup fails or the tag is not declared.
func (s *Server) declaredTagType(ctx context.Context, plcName, tag string) (typ string, ok bool) {
	if s.plcStore == nil {
		return "", false
	}
	plc, err := s.plcStore.Get(ctx, plcName)
	if err != nil {
		return "", false
	}
	for _, t := range plc.Tags {
		if t.Name == tag {
			return t.Type, true
		}
	}
	return "", false
}

// SparkplugCommandHandler returns a sparkplug.CommandHandler closure that
// enforces the DCMD write gate and audits every attempt (allow AND deny).
//
// Returns nil when either the writeGuard or the plcMgr is absent — callers
// MUST check for nil before wiring onto the EdgeNode.
//
// The closure maps deviceID → PLC name directly (deviceID IS the PLC name in
// this system: see sparkplug.DevicesFromConfig, which sets DeviceID = p.Name).
// It calls Guard.AuthorizeDCMD (never AuthorizeHTTP, never aclStore.CanWrite).
// The DCMD path has no actor: Username is always "".
// (TWA-DCMD-3.2, TWA-AUDIT-4.1)
func (s *Server) SparkplugCommandHandler() sparkplug.CommandHandler {
	if s.writeGuard == nil || s.plcMgr == nil {
		return nil
	}
	return func(deviceID, tag string, value any) {
		ctx := context.Background()
		plcName := deviceID // deviceID IS the PLC name in this system
		decision := s.writeGuard.AuthorizeDCMD(ctx, plcName, tag)
		if !decision.Allowed {
			s.emitWriteAuditDetail(plcName, tag, value, "deny", decision.Reason, "dcmd", "", dcmdAuditIP)
			return
		}
		// The decoded value carries the sender's metric type; the driver picks
		// the on-wire CIP type from the Go type, so coerce to the tag's declared
		// type. Without a declared type, fail closed.
		declaredType, ok := s.declaredTagType(ctx, plcName, tag)
		if !ok {
			s.emitWriteAuditDetail(plcName, tag, value, "deny", "tag lookup failed", "dcmd", "", dcmdAuditIP)
			return
		}
		val, err := tagvalue.Coerce(value, declaredType)
		if err != nil {
			s.emitWriteAuditDetail(plcName, tag, value, "deny", "invalid value", "dcmd", "", dcmdAuditIP)
			return
		}
		// Allow path: write then audit.
		if err := s.plcMgr.WriteTag(plcName, tag, val); err != nil {
			s.emitWriteAuditDetail(plcName, tag, val, "deny", fmt.Sprintf("write error: %v", err), "dcmd", "", dcmdAuditIP)
			return
		}
		s.emitWriteAuditDetail(plcName, tag, val, "allow", "", "dcmd", "", dcmdAuditIP)
	}
}
