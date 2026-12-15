package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vocat/internal/store"
	"vocat/internal/vowifi/ims"
)

func (s *Server) handleIncomingCallPolicy(w http.ResponseWriter, r *http.Request, iccid string) {
	iccid = strings.TrimSpace(iccid)
	if !validICCID(iccid) {
		writeError(w, http.StatusBadRequest, "invalid_iccid", "ICCID must contain between 10 and 32 decimal digits")
		return
	}
	var action store.IncomingCallAction
	switch r.Method {
	case http.MethodGet:
		var err error
		action, err = s.store.IncomingCallAction(r.Context(), iccid)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
	case http.MethodPut:
		var request struct {
			Action store.IncomingCallAction `json:"incoming_call_action"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		action = request.Action
		if !action.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_incoming_call_action", "Incoming call action must be ignore, reject, or record")
			return
		}
		if err := s.store.SetIncomingCallAction(r.Context(), iccid, action); err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.audit(r, "cards.incoming_call_policy.update", "card", "", "success")
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"iccid": iccid, "incoming_call_action": action,
	}})
}

func (s *Server) routeIncomingCallsAPI(w http.ResponseWriter, r *http.Request, path string) bool {
	if path == "calls/settings" {
		s.handleVoiceSettings(w, r)
		return true
	}
	if path == "calls" {
		if !requireMethod(w, r, http.MethodGet) {
			return true
		}
		params := r.URL.Query()
		filter := store.IncomingCallFilter{DeviceID: params.Get("device_id"), Query: params.Get("q")}
		filter.Limit, _ = strconv.Atoi(params.Get("limit"))
		filter.BeforeID, _ = strconv.ParseInt(params.Get("before_id"), 10, 64)
		switch status := store.IncomingCallStatus(params.Get("filter")); status {
		case "", "all":
		case store.IncomingCallRecorded, store.IncomingCallRejected:
			filter.Status = status
		default:
			writeError(w, http.StatusBadRequest, "invalid_call_filter", "Call filter must be all, recorded, or rejected")
			return true
		}
		calls, err := s.store.ListFilteredIncomingCalls(r.Context(), filter)
		if err != nil {
			s.writeStoreError(w, err)
			return true
		}
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, http.StatusOK, map[string]any{"items": calls})
		return true
	}
	parts := splitAPIPath(path)
	audioOnly := len(parts) == 3 && parts[2] == "audio"
	if (len(parts) != 2 && !audioOnly) || parts[0] != "calls" {
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != parts[1] {
		writeError(w, http.StatusNotFound, "not_found", "call not found")
		return true
	}
	if r.Method == http.MethodDelete {
		s.deleteIncomingCall(w, r, id, audioOnly)
		return true
	}
	if !audioOnly || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		allow := "DELETE"
		if audioOnly {
			allow = "GET, HEAD, DELETE"
		}
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return true
	}
	audio, format, err := s.store.IncomingCallAudio(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return true
	}
	name := fmt.Sprintf("call-%d.%s", id, format)
	contentType, disposition := "audio/wav", "inline"
	if format == "amr" {
		contentType, disposition = "audio/amr", "attachment"
	} else if format == "awb" {
		contentType, disposition = "audio/amr-wb", "attachment"
	}
	if r.URL.Query().Get("inline") == "1" {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition+`; filename="`+name+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(audio))
	return true
}

func (s *Server) deleteIncomingCall(w http.ResponseWriter, r *http.Request, id int64, audioOnly bool) {
	action, remove := "calls.delete", s.store.DeleteIncomingCall
	if audioOnly {
		action, remove = "calls.audio.delete", s.store.DeleteIncomingCallAudio
	}
	err := remove(r.Context(), id)
	if errors.Is(err, store.ErrIncomingCallInProgress) {
		writeError(w, http.StatusConflict, "incoming_call_in_progress", "wait until the call has finished processing")
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.stopVoiceUpload(id)
	s.audit(r, action, "incoming_call", strconv.FormatInt(id, 10), "success")
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]bool{"deleted": true}})
}

// IncomingIMSCallPolicy uses the SIM identity from the authenticated IMS session
// so a device or profile reassignment cannot apply a different card's choices.
func IncomingIMSCallPolicy(database *store.Store, logger *slog.Logger) func(context.Context, ims.ReceivedCall) ims.IncomingCallDecision {
	return func(ctx context.Context, event ims.ReceivedCall) ims.IncomingCallDecision {
		// A caller may hang up or the IMS transport may reset before the
		// asynchronous policy runs. The event is still part of call history.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		action, err := database.IncomingCallAction(saveCtx, event.ICCID)
		if err != nil {
			logger.Warn("read incoming call policy", "device_id", event.DeviceID, "error", err)
			action = store.IncomingCallIgnore
		}
		call := store.IncomingCall{
			DeviceID: event.DeviceID, ICCID: event.ICCID, Caller: event.Caller,
			ReceivedAt: event.Timestamp, Environment: "vowifi", Action: action, Status: store.IncomingCallReceived,
		}
		var decision ims.IncomingCallDecision
		switch action {
		case store.IncomingCallReject:
			decision.Action = ims.IncomingCallReject
		case store.IncomingCallRecord:
			decision.Action = ims.IncomingCallAnswerAndRecord
			call.Status = store.IncomingCallRecording
		}
		if ctx.Err() != nil && action != store.IncomingCallIgnore {
			call.Status = store.IncomingCallFailed
			decision = ims.IncomingCallDecision{}
		}
		id, err := database.CreateIncomingCall(saveCtx, call)
		if err != nil {
			logger.Warn("save incoming call", "device_id", event.DeviceID, "error", err)
			return ims.IncomingCallDecision{}
		}
		logger.Info("IMS incoming call saved", "category", "call", "device_id", event.DeviceID,
			"event_id", id, "action", action, "status", call.Status)
		if decision.Action != ims.IncomingCallIgnore {
			decision.Finish = func(ctx context.Context, result ims.IncomingCallResult) {
				status := store.IncomingCallFailed
				switch result.Status {
				case ims.IncomingCallRejected:
					status = store.IncomingCallRejected
				case ims.IncomingCallRecorded:
					status = store.IncomingCallRecorded
				case ims.IncomingCallUnsupported:
					status = store.IncomingCallUnsupported
				case ims.IncomingCallCanceled:
					status = store.IncomingCallCanceled
				}
				finishIncomingCall(ctx, database, logger, id, status, result.Audio)
			}
		}
		return decision
	}
}

func finishIncomingCall(ctx context.Context, database *store.Store, logger *slog.Logger, id int64, status store.IncomingCallStatus, audio []byte) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := database.CompleteIncomingCall(ctx, id, status, audio); err != nil {
		logger.Warn("finalize incoming call", "id", id, "error", err)
		if status == store.IncomingCallRecorded {
			_ = database.CompleteIncomingCall(ctx, id, store.IncomingCallFailed, nil)
		}
	}
}
