package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

func (s *Server) handleCalls(w http.ResponseWriter, r *http.Request, config store.Device, physicalID string) bool {
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	transport := s.callTransport(config.ID)
	if transport == "vowifi" {
		controller, ok := s.vowifi.(VoWiFiCallController)
		if !ok {
			writeError(w, http.StatusNotImplemented, "vowifi_voice_unavailable", "the active VoWiFi IMS session does not expose voice-call signalling")
			return true
		}
		calls, err := controller.Calls(config.ID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "vowifi_call_failed", err.Error())
			return true
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
			"device_id": config.ID, "transport": transport, "calls": calls,
		}})
		return true
	}
	// Firmware without a call-list implementation answers AT+CLCC with a
	// vendor "command not recognized" error. Surface an explicit capability
	// answer instead of spending a control-channel round trip per request.
	if !s.supportsCLCC(r.Context(), physicalID) {
		writeError(w, http.StatusNotImplemented, "clcc_unsupported",
			"this modem firmware does not implement the call list query (AT+CLCC)")
		return true
	}
	response, err := s.cellularCallList(r.Context(), physicalID)
	if err != nil {
		s.writeDeviceError(w, err)
		return true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"device_id": config.ID,
			"transport": transport,
			"calls":     parseCLCC(response),
			"raw":       response.Text(),
		},
	})
	return true
}

func (s *Server) handleCallAction(w http.ResponseWriter, r *http.Request, config store.Device, physicalID, action string) bool {
	if !requireMethod(w, r, http.MethodPost) {
		return true
	}
	callID := ""
	switch action {
	case "dial":
		writeOutboundVoiceDisabled(w)
		return true
	case "answer":
		var request struct {
			CallID string `json:"call_id"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
	case "hangup":
		var request struct {
			CallID string `json:"call_id"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
	default:
		writeError(w, http.StatusNotFound, "not_found", "call action not found")
		return true
	}

	transport := s.callTransport(config.ID)
	if transport == "vowifi" {
		controller, ok := s.vowifi.(VoWiFiCallController)
		if !ok {
			writeError(w, http.StatusNotImplemented, "vowifi_voice_unavailable", "the active VoWiFi IMS session does not expose voice-call signalling")
			return true
		}
		var result any
		var err error
		switch action {
		case "answer":
			callID, err = resolveVoWiFiCallID(controller, config.ID, callID, "ringing")
			if err == nil {
				result, err = controller.AnswerCall(r.Context(), config.ID, callID)
			}
		case "hangup":
			callID, err = resolveVoWiFiCallID(controller, config.ID, callID, "")
			if err == nil {
				err = controller.HangupCall(r.Context(), config.ID, callID)
			}
		}
		if err != nil {
			s.logger.Warn("VoWiFi call operation failed",
				"category", "call", "event", "call."+action,
				"device_id", config.ID, "call_id", callID,
				"transport", transport, "raw_error", err,
			)
			writeError(w, http.StatusBadGateway, "vowifi_call_failed", err.Error())
			return true
		}
		s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
		writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]any{
			"accepted": true, "action": action, "number": "", "call_id": callID,
			"duration_seconds": 0, "transport": transport, "call": result,
		}})
		return true
	}
	callIndex := 0
	if callID != "" {
		var err error
		callIndex, err = strconv.Atoi(callID)
		if err != nil || callIndex < 1 {
			writeError(w, http.StatusBadRequest, "invalid_call_id", "cellular call_id must be a positive call index")
			return true
		}
	}
	operationContext, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.applyManualCellularCallAction(operationContext, physicalID, callIndex, action == "answer"); err != nil {
		switch {
		case errors.Is(err, device.ErrCellularCallControlUnavailable):
			writeError(w, http.StatusNotImplemented, "clcc_unsupported", err.Error())
		case errors.Is(err, device.ErrCellularCallNotMatched):
			writeError(w, http.StatusConflict, "cellular_call_changed", err.Error())
		default:
			s.writeDeviceError(w, err)
		}
		return true
	}
	s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"data": map[string]any{
			"accepted": true, "action": action, "number": "",
			"duration_seconds": 0, "transport": transport,
		},
	})
	return true
}

// The modem manager verifies the live call and sends the action in one device operation.
func (s *Server) applyManualCellularCallAction(ctx context.Context, physicalID string, index int, answer bool) error {
	controller, ok := s.devices.(interface {
		ApplyManualCellularCallAction(context.Context, string, int, bool) error
	})
	if !ok {
		return device.ErrCellularCallControlUnavailable
	}
	return controller.ApplyManualCellularCallAction(ctx, physicalID, index, answer)
}

func resolveVoWiFiCallID(controller VoWiFiCallController, deviceID, id, requiredState string) (string, error) {
	if id != "" {
		return id, nil
	}
	calls, err := controller.Calls(deviceID)
	if err != nil {
		return "", err
	}
	for _, call := range calls {
		if call.State != "ended" && call.State != "failed" && (requiredState == "" || call.State == requiredState) {
			return call.ID, nil
		}
	}
	return "", errors.New("no matching active call")
}

func writeOutboundVoiceDisabled(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "outbound_voice_disabled", "voice calling is receive-only")
}

type nativeCallReader interface {
	NativeCellularCalls(context.Context, string) (modem.Response, error)
}

func (s *Server) cellularCallList(ctx context.Context, id string) (modem.Response, error) {
	if reader, ok := s.devices.(nativeCallReader); ok {
		entry, err := s.devices.Get(id)
		if err != nil {
			return modem.Response{}, err
		}
		if entry.Candidate.QMIControl != "" {
			return reader.NativeCellularCalls(ctx, id)
		}
	}
	return s.devices.ExecuteAT(ctx, id, "AT+CLCC")
}

// supportsCLCC reports whether the device firmware implements AT+CLCC.
// Managers that resolve the chipset profile answer from it; controllers
// without the capability (tests, SIM readers) keep the historical polling
// behavior for every device.
//
// A controller that cannot take its device lock in time reports the
// capability as available: the caller then performs the ordinary AT command
// and sees the modem's own answer, which is no worse than the previous
// unconditional query.
func (s *Server) supportsCLCC(ctx context.Context, deviceID string) bool {
	if capability, ok := s.devices.(interface {
		SupportsCLCC(context.Context, string) (bool, error)
	}); ok {
		supported, err := capability.SupportsCLCC(ctx, deviceID)
		if err != nil {
			return true
		}
		return supported
	}
	return true
}

func (s *Server) callTransport(deviceID string) string {
	if s.vowifi != nil {
		// Enabled is only the desired card policy. Calls can use IMS only after
		// registration has actually completed; otherwise keep using the modem's
		// circuit-switched call path instead of routing into an unavailable IMS
		// session.
		if state, err := s.vowifi.State(deviceID); err == nil && state.IMSReady {
			return "vowifi"
		}
	}
	return "cellular"
}

func validDialNumber(value string) bool {
	if len(value) < 2 || len(value) > 32 {
		return false
	}
	for index, character := range value {
		if character >= '0' && character <= '9' || (index == 0 && character == '+') || character == '*' || character == '#' {
			continue
		}
		return false
	}
	return true
}

func parseCLCC(response modem.Response) []map[string]any {
	result := make([]map[string]any, 0)
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		const prefix = "+CLCC:"
		if !strings.HasPrefix(strings.ToUpper(line), prefix) {
			continue
		}
		fields := strings.Split(strings.TrimSpace(line[len(prefix):]), ",")
		if len(fields) < 5 {
			continue
		}
		var values [5]int
		valid := true
		for index := range values {
			value, err := strconv.Atoi(strings.TrimSpace(fields[index]))
			if err != nil || value < 0 {
				valid = false
				break
			}
			values[index] = value
		}
		if !valid || values[0] == 0 || values[1] > 1 || values[4] > 1 {
			continue
		}
		call := map[string]any{
			"index": values[0], "direction": values[1], "state": values[2],
			"mode": values[3], "multiparty": values[4], "raw": line,
		}
		if len(fields) > 5 {
			call["number"] = strings.Trim(strings.TrimSpace(fields[5]), `"`)
		}
		result = append(result, call)
	}
	return result
}
