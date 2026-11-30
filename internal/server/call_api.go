package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
	"vocat/internal/vowifi/ims"
)

const maxCallDuration = 10 * time.Minute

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
	response, err := s.devices.ExecuteAT(r.Context(), physicalID, "AT+CLCC")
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
	command := ""
	duration := time.Duration(0)
	number := ""
	callID := ""
	switch action {
	case "dial":
		var request struct {
			Number          string `json:"number"`
			DurationSeconds int    `json:"duration_seconds"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		number = strings.TrimSpace(request.Number)
		if !validDialNumber(number) {
			writeError(w, http.StatusBadRequest, "invalid_number", "phone number is invalid")
			return true
		}
		duration = time.Duration(request.DurationSeconds) * time.Second
		if duration < 0 || duration > maxCallDuration {
			writeError(w, http.StatusBadRequest, "invalid_duration", "duration_seconds must be 0 (no automatic hang-up) or between 1 and 600")
			return true
		}
		command = "ATD" + number + ";"
	case "answer":
		var request struct {
			CallID string `json:"call_id"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
		command = "ATA"
	case "hangup":
		var request struct {
			CallID string `json:"call_id"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
		command = "ATH"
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
		case "dial":
			result, err = controller.DialCall(r.Context(), config.ID, number)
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
				"device_id", config.ID, "number", number, "call_id", callID,
				"transport", transport, "raw_error", err,
			)
			writeError(w, http.StatusBadGateway, "vowifi_call_failed", err.Error())
			return true
		}
		if action == "dial" {
			if call, ok := result.(vowifi.Call); ok {
				callID = call.ID
			}
			if duration > 0 {
				go s.hangupVoWiFiAfter(config.ID, callID, duration)
			}
		}
		s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
		writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]any{
			"accepted": true, "action": action, "number": number, "call_id": callID,
			"duration_seconds": int(duration / time.Second), "transport": transport, "call": result,
		}})
		return true
	}
	operationContext, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	response, err := s.devices.ExecuteAT(operationContext, physicalID, command)
	cancel()
	if err != nil {
		s.writeDeviceError(w, err)
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(response.Final), "OK") {
		s.logger.Warn("cellular call operation rejected",
			"category", "call", "event", "call."+action,
			"device_id", config.ID, "number", number, "transport", transport,
			"modem_final", response.Final, "raw_response", response.Text(),
		)
		writeError(w, http.StatusBadGateway, "call_rejected", "modem did not accept the call action")
		return true
	}
	if action == "dial" {
		if duration > 0 {
			go s.hangupAfter(config.ID, physicalID, duration)
		}
	}
	s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"data": map[string]any{
			"accepted": true, "action": action, "number": number,
			"duration_seconds": int(duration / time.Second), "transport": transport,
		},
	})
	return true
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

func (s *Server) hangupVoWiFiAfter(deviceID, callID string, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	<-timer.C
	controller, ok := s.vowifi.(VoWiFiCallController)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := controller.HangupCall(ctx, deviceID, callID); err != nil {
		s.logger.Warn("automatic VoWiFi call hangup failed", "device_id", deviceID, "call_id", callID, "error", err)
	}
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

func (s *Server) hangupAfter(deviceID, physicalID string, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	<-timer.C
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := s.devices.ExecuteAT(ctx, physicalID, "ATH"); err != nil {
		s.logger.Warn("automatic call hangup failed", "device_id", deviceID, "error", err)
	}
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
		if !strings.HasPrefix(strings.ToUpper(line), "+CLCC:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(strings.TrimPrefix(line, "+CLCC:")), ",")
		if len(fields) < 5 {
			continue
		}
		integer := func(index int) int {
			value, _ := strconv.Atoi(strings.TrimSpace(fields[index]))
			return value
		}
		call := map[string]any{
			"index": integer(0), "direction": integer(1), "state": integer(2),
			"mode": integer(3), "multiparty": integer(4), "raw": line,
		}
		if len(fields) > 5 {
			call["number"] = strings.Trim(strings.TrimSpace(fields[5]), `"`)
		}
		result = append(result, call)
	}
	return result
}


func validDTMFDigits(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for _, digit := range value {
		if !((digit >= '0' && digit <= '9') || digit == '*' || digit == '#' || (digit >= 'A' && digit <= 'D') || (digit >= 'a' && digit <= 'd')) {
			return false
		}
	}
	return true
}

func (s *Server) handleCallDTMF(w http.ResponseWriter, r *http.Request, config store.Device) bool {
	if !requireMethod(w, r, http.MethodPost) {
		return true
	}
	var request struct {
		CallID string `json:"call_id"`
		Digits string `json:"digits"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return true
	}
	digits := strings.ToUpper(strings.TrimSpace(request.Digits))
	if !validDTMFDigits(digits) {
		writeError(w, http.StatusBadRequest, "invalid_dtmf", "digits must contain 1 to 32 valid DTMF characters (0-9, *, #, A-D)")
		return true
	}
	transport := s.callTransport(config.ID)
	if transport != "vowifi" {
		writeError(w, http.StatusNotImplemented, "vowifi_dtmf_unavailable", "DTMF over RTP is only available for an active VoWiFi IMS call")
		return true
	}
	callController, ok := s.vowifi.(VoWiFiCallController)
	if !ok {
		writeError(w, http.StatusNotImplemented, "vowifi_voice_unavailable", "the active VoWiFi IMS session does not expose voice-call signalling")
		return true
	}
	dtmfController, ok := s.vowifi.(VoWiFiCallDTMFController)
	if !ok {
		writeError(w, http.StatusNotImplemented, "vowifi_dtmf_unavailable", "the active VoWiFi IMS session does not support DTMF")
		return true
	}
	callID, err := resolveVoWiFiCallID(callController, config.ID, strings.TrimSpace(request.CallID), "active")
	if err != nil {
		writeError(w, http.StatusConflict, "vowifi_call_failed", err.Error())
		return true
	}
	if err := dtmfController.SendDTMF(r.Context(), config.ID, callID, digits); err != nil {
		switch {
		case errors.Is(err, ims.ErrCallNotFound):
			writeError(w, http.StatusNotFound, "vowifi_call_not_found", err.Error())
		case errors.Is(err, ims.ErrCallState), errors.Is(err, ims.ErrDTMFUnsupported):
			writeError(w, http.StatusConflict, "vowifi_dtmf_unavailable", err.Error())
		default:
			writeError(w, http.StatusBadGateway, "vowifi_dtmf_failed", err.Error())
		}
		return true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"accepted": true, "call_id": callID, "digits": digits, "transport": transport,
		},
	})
	return true
}

func (s *Server) handleCallEvents(w http.ResponseWriter, r *http.Request, config store.Device) bool {
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	const callEventsWriteTimeout = 10 * time.Second
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		s.logger.Debug("call events write deadline is controlled by the HTTP server", "error", err)
	}
	withWriteDeadline := func(writeFn func() error) error {
		_ = controller.SetWriteDeadline(time.Now().Add(callEventsWriteTimeout))
		err := writeFn()
		_ = controller.SetWriteDeadline(time.Time{})
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	snapshotPayload := func() []byte {
		transport := s.callTransport(config.ID)
		calls := []vowifi.Call{}
		if transport == "vowifi" {
			if vc, ok := s.vowifi.(VoWiFiCallController); ok {
				if list, err := vc.Calls(config.ID); err == nil && list != nil {
					calls = list
				}
			}
		}
		encoded, _ := json.Marshal(map[string]any{
			"device_id": config.ID,
			"transport": transport,
			"calls":     calls,
		})
		return encoded
	}

	sendSnapshot := func(payload []byte) error {
		return withWriteDeadline(func() error {
			if _, err := w.Write([]byte("event: calls\ndata: ")); err != nil {
				return err
			}
			if _, err := w.Write(payload); err != nil {
				return err
			}
			if _, err := w.Write([]byte("\n\n")); err != nil {
				return err
			}
			return controller.Flush()
		})
	}

	last := snapshotPayload()
	if err := sendSnapshot(last); err != nil {
		return true
	}

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return true
		case <-heartbeat.C:
			if err := withWriteDeadline(func() error {
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
					return err
				}
				return controller.Flush()
			}); err != nil {
				return true
			}
		case <-ticker.C:
			current := snapshotPayload()
			if string(current) != string(last) {
				last = current
				if err := sendSnapshot(current); err != nil {
					return true
				}
			}
		}
	}
}
