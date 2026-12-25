package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"vocat/internal/developer"
	"vocat/internal/device"
	"vocat/internal/smsdecode"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

type imsSMSController interface {
	SendSMS(context.Context, string, vowifi.SMSSubmitRequest) (vowifi.SMSSubmitResult, error)
}

func (s *Server) smsSettingsPayload(ctx context.Context) map[string]any {
	payload := map[string]any{"auto_clear_modem_storage": developer.AutoClearModemStorage(ctx, s.store)}
	otpCfg, err := developer.AutoDeleteOTP(ctx, s.store)
	if err != nil {
		s.logger.Warn("failed to read SMS OTP retention settings", "error", err)
		return payload
	}
	payload["auto_delete_otp_enabled"] = otpCfg.Enabled
	payload["auto_delete_otp_ttl_minutes"] = otpCfg.TTLMinutes
	return payload
}

func (s *Server) applySMSOtpRetention(ctx context.Context) error {
	s.smsOtpRetentionMu.Lock()
	defer s.smsOtpRetentionMu.Unlock()
	if s.store == nil {
		return nil
	}
	cfg, err := developer.AutoDeleteOTP(ctx, s.store)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(cfg.TTLMinutes) * time.Minute)
	deleted, err := s.store.PruneExpiredVerificationSMS(ctx, cutoff, smsdecode.IsVerificationCodeSMS)
	if err != nil {
		return err
	}
	if deleted > 0 {
		s.logger.Info("expired verification SMS pruned", "count", deleted, "ttl_minutes", cfg.TTLMinutes)
	}
	return nil
}

// StartSMSOtpRetentionLoop prunes expired inbound verification SMS once at
// startup (when enabled) and periodically on interval until ctx is cancelled.
func (s *Server) StartSMSOtpRetentionLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	if err := s.applySMSOtpRetention(ctx); err != nil {
		s.logger.Warn("apply SMS OTP retention failed", "error", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.applySMSOtpRetention(ctx); err != nil {
				s.logger.Warn("apply SMS OTP retention failed", "error", err)
			}
		}
	}
}

func (s *Server) handleSMSSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"data": s.smsSettingsPayload(r.Context())})
	case http.MethodPut:
		var patch developer.SMSSettingsPatch
		if err := s.decodeJSON(w, r, &patch); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if patch.AutoClearModemStorage == nil && !patch.UpdatesOTP() {
			writeError(w, http.StatusBadRequest, "invalid_request", "at least one SMS setting field is required")
			return
		}
		if err := s.updateSMSSettings(r.Context(), patch); err != nil {
			if errors.Is(err, developer.ErrInvalidAutoDeleteOTPTTL) {
				writeError(w, http.StatusBadRequest, "invalid_otp_retention", err.Error())
			} else {
				s.writeStoreError(w, err)
			}
			return
		}
		if patch.AutoClearModemStorage != nil {
			s.recordAudit(r.Context(), "admin", "settings.sms.auto_clear_modem_storage", "settings", "sms", "success", "modem SMS auto-clear updated")
		}
		if patch.UpdatesOTP() {
			s.recordAudit(r.Context(), "admin", "settings.sms.auto_delete_otp", "settings", "sms", "success", "SMS OTP auto-cleanup updated")
			if err := s.applySMSOtpRetention(r.Context()); err != nil {
				s.logger.Warn("apply SMS OTP retention failed", "error", err)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": s.smsSettingsPayload(r.Context())})
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (s *Server) updateSMSSettings(ctx context.Context, patch developer.SMSSettingsPatch) error {
	if patch.UpdatesOTP() {
		s.smsOtpRetentionMu.Lock()
		defer s.smsOtpRetentionMu.Unlock()
	}
	return developer.UpdateSMSSettings(ctx, s.store, patch)
}

func (s *Server) routeSMSAPI(w http.ResponseWriter, r *http.Request, cleanPath string) bool {
	switch cleanPath {
	case "sms/diagnostics":
		s.handleSMSDiagnostics(w, r)
	case "sms/export":
		s.handleSMSExport(w, r)
	case "sms/contacts":
		s.handleSMSContacts(w, r)
	case "sms/thread":
		s.handleSMSThread(w, r)
	case "sms/send":
		s.handleSMSSend(w, r)
	default:
		segments := splitAPIPath(cleanPath)
		if len(segments) == 3 && segments[0] == "sms" && segments[1] == "messages" {
			s.handleSMSMessage(w, r, segments[2])
			return true
		}
		return false
	}
	return true
}

func (s *Server) handleSMSContacts(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	deviceID := normalizeSMSDeviceFilter(r.URL.Query().Get("device_id"))
	filter := s.smsStoreFilter(r.Context(), deviceID, "")
	filter.Limit = queryLimit(r, 100)
	contacts, err := s.store.ListSMSContacts(r.Context(), filter)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	result := make([]map[string]any, 0, len(contacts))
	for _, contact := range contacts {
		result = append(result, map[string]any{
			"device_id":      contact.DeviceID,
			"device_name":    contact.DeviceName,
			"modem_imei":     contact.ModemIMEI,
			"iccid":          contact.ICCID,
			"imsi":           contact.IMSI,
			"local_phone":    contact.LocalPhone,
			"peer":           contact.Peer,
			"display_name":   contact.DisplayName,
			"last_message":   smsdecode.Preview(contact.LastMessage),
			"last_content":   smsdecode.Preview(contact.LastMessage),
			"last_timestamp": contact.LastTimestamp,
			"direction":      contact.Direction,
			"last_type":      "sms",
			"last_sms_id":    contact.LastSMSID,
			"unread_count":   contact.UnreadCount,
			"message_count":  contact.MessageCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
}

func (s *Server) handleSMSThread(w http.ResponseWriter, r *http.Request) {
	deviceID := normalizeSMSDeviceFilter(r.URL.Query().Get("device_id"))
	modemIMEI := strings.TrimSpace(r.URL.Query().Get("modem_imei"))
	iccid := strings.TrimSpace(r.URL.Query().Get("iccid"))
	imsi := strings.TrimSpace(r.URL.Query().Get("imsi"))
	peer := strings.TrimSpace(r.URL.Query().Get("peer"))
	if peer == "" {
		writeError(w, http.StatusBadRequest, "invalid_peer", "SMS peer is required")
		return
	}
	switch r.Method {
	case http.MethodGet:
		filter := s.smsStoreFilter(r.Context(), deviceID, modemIMEI)
		filter.ICCID = iccid
		filter.IMSI = imsi
		filter.Peer = peer
		filter.Limit = queryLimit(r, 100)
		if beforeID, parseErr := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("before_id")), 10, 64); parseErr == nil && beforeID > 0 {
			filter.BeforeID = beforeID
		}
		messages, err := s.store.ListSMSMessages(r.Context(), filter)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		unreadIDs := make([]int64, 0, len(messages))
		for i := range messages {
			if !messages[i].Read && (messages[i].Direction == "inbound" || messages[i].Direction == "received") {
				messages[i].Read = true
				unreadIDs = append(unreadIDs, messages[i].ID)
			}
		}
		if len(unreadIDs) > 0 {
			if markErr := s.store.MarkSMSMessagesRead(r.Context(), unreadIDs); markErr != nil {
				s.logger.Warn("mark SMS messages read failed", "error", markErr)
			}
		}
		reverseSMS(messages)
		result := make([]map[string]any, 0, len(messages))
		for _, message := range messages {
			result = append(result, storedSMSResponse(message))
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
	case http.MethodDelete:
		filter := s.smsStoreFilter(r.Context(), deviceID, modemIMEI)
		filter.ICCID = iccid
		filter.IMSI = imsi
		filter.Peer = peer
		filter.Limit = 1000
		messages, err := s.store.ListSMSMessages(r.Context(), filter)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if len(messages) == 0 {
			writeError(w, http.StatusNotFound, "not_found", "SMS thread was not found")
			return
		}
		if err := s.deleteSMSMessages(r.Context(), messages); err != nil {
			s.writeDeviceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": map[string]any{"deleted": len(messages)},
		})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func normalizeSMSDeviceFilter(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "all") {
		return ""
	}
	return value
}

// smsStoreFilter resolves a mutable configured device ID to the modem's stable
// IMEI. The ID is still used to address the live modem, but persisted history
// remains attached to the same hardware after the user renames that ID.
func (s *Server) smsStoreFilter(ctx context.Context, deviceID, requestedIMEI string) store.SMSFilter {
	filter := store.SMSFilter{ModemIMEI: strings.TrimSpace(requestedIMEI)}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return filter
	}
	filter.ModemIMEI = ""
	filter.DeviceID = deviceID
	config, err := s.store.Device(ctx, deviceID)
	if err != nil {
		return filter
	}
	imei := strings.TrimSpace(config.ModemIMEI)
	if entry, _, present := s.physicalForConfig(config); present {
		imei = firstNonEmpty(
			snapshotString(entry.Snapshot, func(snapshot *device.Snapshot) string { return snapshot.IMEI }),
			imei,
		)
	}
	if imei != "" {
		filter.DeviceID = ""
		filter.ModemIMEI = imei
	}
	return filter
}

func (s *Server) handleSMSSend(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.devices == nil {
		writeError(w, http.StatusServiceUnavailable, "device_manager_unavailable", "device manager is unavailable")
		return
	}
	var request struct {
		Phone    string `json:"phone"`
		Message  string `json:"message"`
		DeviceID string `json:"device_id"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	request.DeviceID = strings.TrimSpace(request.DeviceID)
	if request.DeviceID == "" {
		writeError(w, http.StatusBadRequest, "device_required", "a sending device is required")
		return
	}
	if blocked, reason := device.BlockedSMSDestination(request.Phone); blocked {
		writeError(w, http.StatusBadRequest, "blocked_destination", reason)
		return
	}
	// Validate the logical message before consuming a global send slot. Both
	// cellular AT and VoWiFi IMS use this same encoder/validator.
	if _, err := device.PrepareSMSSubmitTPDUs(request.Phone, request.Message); err != nil {
		s.writeDeviceError(w, err)
		return
	}
	config, err := s.store.Device(r.Context(), request.DeviceID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	entry, physicalID, present := s.physicalForConfig(config)
	if !s.requirePhysicalDevice(w, present) {
		return
	}
	limit := developer.SMSHourlyLimit(r.Context(), s.store)
	reservation, err := s.store.ReserveSMSSend(r.Context(), request.DeviceID, limit, time.Now().UTC())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !reservation.Allowed {
		retryAfter := time.Until(reservation.ResetAt)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		w.Header().Set("Retry-After", strconv.FormatInt(int64((retryAfter+time.Second-1)/time.Second), 10))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": apiError{
				Code:    "sms_rate_limited",
				Message: fmt.Sprintf("Global SMS limit reached: at most %d messages may be submitted in a rolling one-hour window.", reservation.Limit),
			},
			"data": map[string]any{
				"limit":       reservation.Limit,
				"used":        reservation.Used,
				"remaining":   reservation.Remaining,
				"reset_at":    reservation.ResetAt,
				"retry_after": int64((retryAfter + time.Second - 1) / time.Second),
			},
		})
		return
	}
	if config.VoWiFiEnabled && s.vowifi != nil {
		state, stateErr := s.vowifi.State(request.DeviceID)
		sender, canSendIMS := s.vowifi.(imsSMSController)
		if stateErr == nil && state.IMSReady && state.SMSReady && canSendIMS {
			result, sendErr := sender.SendSMS(r.Context(), request.DeviceID, vowifi.SMSSubmitRequest{
				Recipient: request.Phone,
				Text:      request.Message,
			})
			if sendErr == nil || result.PartsAttempted > 0 || !errors.Is(sendErr, vowifi.ErrSMSNotReady) {
				s.writeIMSSMSSendResult(w, r, request.DeviceID, request.Message, entry, result, sendErr)
				return
			}
		}
	}
	// Prefer VoWiFi IMS when it is ready. If IMS is unavailable, including on a
	// native OpenStick 410 registered on a roaming cellular network, use the
	// modem's discovered auxiliary AT port and the existing AT+CMGS path.
	result, sendErr := s.devices.SendSMS(
		r.Context(),
		physicalID,
		request.Phone,
		request.Message,
	)
	if sendErr != nil && result.PartsAttempted == 0 {
		s.writeDeviceError(w, sendErr)
		return
	}
	identity := smsIdentityFromSnapshot(entry.Snapshot)
	modemIMEI := firstNonEmpty(
		snapshotString(entry.Snapshot, func(snapshot *device.Snapshot) string { return snapshot.IMEI }),
		config.ModemIMEI,
	)
	extra, _ := json.Marshal(map[string]any{
		"encoding":             result.Encoding,
		"message_reference":    result.MessageReference,
		"reference_known":      result.ReferenceKnown,
		"accepted_by_modem":    result.AcceptedByModem,
		"delivery_confirmed":   result.DeliveryConfirmed,
		"submission_status":    result.SubmissionStatus,
		"modem_final":          result.ModemFinal,
		"modem_evidence_count": len(result.ModemEvidence),
		"parts_total":          result.PartsTotal,
		"parts_attempted":      result.PartsAttempted,
		"parts_accepted":       result.PartsAccepted,
		"all_parts_accepted":   result.AllPartsAccepted,
		"concat_reference":     result.ConcatReference,
		"part_results":         result.PartResults,
	})
	messageID := fmt.Sprintf(
		"at-submit:%s:%d:%d",
		firstNonEmpty(modemIMEI, request.DeviceID),
		result.MessageReference,
		result.SubmittedAt.UnixNano(),
	)
	saved, err := s.store.SaveSMSMessage(r.Context(), store.SMSMessage{
		MessageID:     messageID,
		DeviceID:      request.DeviceID,
		ModemIMEI:     modemIMEI,
		ICCID:         identity.ICCID,
		IMSI:          identity.IMSI,
		LocalPhone:    s.smsLocalPhone(r.Context(), request.DeviceID, identity, entry.Snapshot),
		Peer:          result.To,
		Direction:     "outbound",
		Body:          request.Message,
		Timestamp:     result.SubmittedAt,
		Status:        result.SubmissionStatus,
		Source:        "cellular_at",
		PartsTotal:    result.PartsTotal,
		DeliveryState: result.DeliveryStatus,
		Read:          true,
		Extra:         extra,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	data := map[string]any{
		"message_id":          saved.MessageID,
		"id":                  saved.ID,
		"parts_total":         saved.PartsTotal,
		"parts_attempted":     result.PartsAttempted,
		"parts_accepted":      result.PartsAccepted,
		"all_parts_accepted":  result.AllPartsAccepted,
		"concat_reference":    result.ConcatReference,
		"part_results":        result.PartResults,
		"delivery_state":      saved.DeliveryState,
		"submission_state":    saved.Status,
		"message_reference":   result.MessageReference,
		"reference_known":     result.ReferenceKnown,
		"submission_accepted": result.AllPartsAccepted,
		"delivery_confirmed":  result.DeliveryConfirmed,
		"outcome":             smsSendOutcome(result.AllPartsAccepted, result.PartsAccepted, result.PartsTotal, result.DeliveryConfirmed),
		"transport":           "cellular_at",
	}
	if sendErr != nil {
		data["retry_safe"] = false
		if result.PartsAccepted > 0 {
			s.logger.Warn("multipart SMS was only partially accepted",
				"category", "sms", "event", "sms.submission",
				"device_id", request.DeviceID, "peer", request.Phone,
				"transport", "cellular_at", "parts_attempted", result.PartsAttempted,
				"parts_accepted", result.PartsAccepted, "raw_error", sendErr,
			)
			data["warning"] = "Only part of the multipart SMS was accepted by the modem. Do not retry the whole message."
			writeJSON(w, http.StatusAccepted, map[string]any{"data": data})
			return
		}
		s.logger.Warn(
			"SMS submission failed after modem interaction",
			"category", "sms",
			"event", "sms.submission",
			"device_id", request.DeviceID,
			"peer", request.Phone,
			"transport", "cellular_at",
			"parts_attempted", result.PartsAttempted,
			"parts_accepted", result.PartsAccepted,
			"raw_error", sendErr,
		)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": apiError{
				Code:    "sms_submission_failed",
				Message: "The modem did not provide complete proof that the SMS was accepted. Inspect part_results before retrying.",
			},
			"data": data,
		})
		return
	}
	if !result.AllPartsAccepted {
		s.logger.Warn("SMS submission was not confirmed",
			"category", "sms", "event", "sms.submission",
			"device_id", request.DeviceID, "peer", request.Phone,
			"transport", "cellular_at", "modem_final", result.ModemFinal,
			"parts_attempted", result.PartsAttempted, "parts_accepted", result.PartsAccepted,
		)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": apiError{
				Code:    "sms_submission_unconfirmed",
				Message: "The modem did not confirm acceptance of every SMS part.",
			},
			"data": data,
		})
		return
	}
	s.logger.Info("SMS submission accepted",
		"category", "sms", "event", "sms.submission",
		"device_id", request.DeviceID, "peer", request.Phone,
		"transport", "cellular_at", "parts", result.PartsAccepted,
	)
	writeJSON(w, http.StatusAccepted, map[string]any{"data": data})
}

func (s *Server) writeIMSSMSSendResult(
	w http.ResponseWriter,
	r *http.Request,
	deviceID string,
	body string,
	entry device.Device,
	result vowifi.SMSSubmitResult,
	sendErr error,
) {
	if sendErr != nil && result.PartsAttempted == 0 {
		if errors.Is(sendErr, device.ErrSMSInvalidRecipient) ||
			errors.Is(sendErr, device.ErrSMSEmpty) ||
			errors.Is(sendErr, device.ErrSMSTooLong) {
			s.writeDeviceError(w, sendErr)
			return
		}
		writeError(w, http.StatusBadGateway, "ims_sms_submission_failed", sendErr.Error())
		return
	}
	extra, _ := json.Marshal(map[string]any{
		"transport":          "ims",
		"encoding":           result.Encoding,
		"parts_total":        result.PartsTotal,
		"parts_attempted":    result.PartsAttempted,
		"parts_accepted":     result.PartsAccepted,
		"all_parts_accepted": result.AllPartsAccepted,
		"concat_reference":   result.ConcatReference,
		"part_results":       result.PartResults,
		"delivery_confirmed": result.DeliveryConfirmed,
		"submission_status":  result.SubmissionStatus,
	})
	identity := smsIdentityFromSnapshot(entry.Snapshot)
	if s.vowifi != nil {
		if state, stateErr := s.vowifi.State(deviceID); stateErr == nil {
			identity.ICCID = strings.TrimSpace(state.ICCID)
			identity.IMSI = strings.TrimSpace(state.IMSI)
		}
	}
	modemIMEI := snapshotString(entry.Snapshot, func(snapshot *device.Snapshot) string { return snapshot.IMEI })
	if config, configErr := s.store.Device(r.Context(), deviceID); configErr == nil {
		modemIMEI = firstNonEmpty(modemIMEI, config.ModemIMEI)
	}
	saved, err := s.store.SaveSMSMessage(r.Context(), store.SMSMessage{
		MessageID:     fmt.Sprintf("ims-submit:%s:%d", firstNonEmpty(modemIMEI, deviceID), result.SubmittedAt.UnixNano()),
		DeviceID:      deviceID,
		ModemIMEI:     modemIMEI,
		ICCID:         identity.ICCID,
		IMSI:          identity.IMSI,
		LocalPhone:    s.smsLocalPhone(r.Context(), deviceID, identity, entry.Snapshot),
		Peer:          result.To,
		Direction:     "outbound",
		Body:          body,
		Timestamp:     result.SubmittedAt,
		Status:        result.SubmissionStatus,
		Source:        "ims",
		PartsTotal:    result.PartsTotal,
		DeliveryState: imsSMSDeliveryState(result),
		Read:          true,
		Extra:         extra,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	data := map[string]any{
		"message_id":          saved.MessageID,
		"id":                  saved.ID,
		"parts_total":         result.PartsTotal,
		"parts_attempted":     result.PartsAttempted,
		"parts_accepted":      result.PartsAccepted,
		"all_parts_accepted":  result.AllPartsAccepted,
		"concat_reference":    result.ConcatReference,
		"part_results":        result.PartResults,
		"delivery_state":      saved.DeliveryState,
		"submission_state":    saved.Status,
		"transport":           "ims",
		"submission_accepted": result.AllPartsAccepted,
		"delivery_confirmed":  result.DeliveryConfirmed,
		"outcome":             smsSendOutcome(result.AllPartsAccepted, result.PartsAccepted, result.PartsTotal, result.DeliveryConfirmed),
	}
	if sendErr != nil {
		s.logger.Warn("IMS SMS submission failed",
			"category", "sms", "event", "sms.submission",
			"device_id", deviceID, "peer", result.To, "transport", "ims",
			"parts_attempted", result.PartsAttempted, "parts_accepted", result.PartsAccepted,
			"raw_error", sendErr,
		)
		data["retry_safe"] = false
		data["warning"] = sendErr.Error()
		if result.PartsAccepted == 0 {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": apiError{
					Code:    "ims_sms_submission_failed",
					Message: "IMS did not accept the SMS submission.",
				},
				"data": data,
			})
			return
		}
	}
	if !result.AllPartsAccepted && result.PartsAccepted == 0 {
		s.logger.Warn("IMS SMS submission was not confirmed",
			"category", "sms", "event", "sms.submission",
			"device_id", deviceID, "peer", result.To, "transport", "ims",
			"parts_attempted", result.PartsAttempted, "parts_accepted", result.PartsAccepted,
		)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": apiError{
				Code:    "ims_sms_submission_unconfirmed",
				Message: "IMS did not confirm acceptance of every SMS part.",
			},
			"data": data,
		})
		return
	}
	if result.AllPartsAccepted {
		s.logger.Info("IMS SMS submission accepted",
			"category", "sms", "event", "sms.submission",
			"device_id", deviceID, "peer", result.To, "transport", "ims",
			"parts", result.PartsAccepted,
		)
	} else {
		s.logger.Warn("multipart IMS SMS was only partially accepted",
			"category", "sms", "event", "sms.submission",
			"device_id", deviceID, "peer", result.To, "transport", "ims",
			"parts_attempted", result.PartsAttempted, "parts_accepted", result.PartsAccepted,
		)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": data})
}

func smsSendOutcome(allAccepted bool, partsAccepted, partsTotal int, deliveryConfirmed bool) string {
	switch {
	case deliveryConfirmed:
		return "delivered"
	case allAccepted && partsTotal > 0 && partsAccepted == partsTotal:
		return "accepted_unconfirmed"
	case partsAccepted > 0:
		return "partial"
	default:
		return "failed"
	}
}

func imsSMSDeliveryState(result vowifi.SMSSubmitResult) string {
	switch smsSendOutcome(result.AllPartsAccepted, result.PartsAccepted, result.PartsTotal, result.DeliveryConfirmed) {
	case "delivered":
		return "delivered"
	case "accepted_unconfirmed":
		return "accepted_by_ims"
	case "partial":
		return "partial"
	default:
		return "failed"
	}
}

func (s *Server) handleSMSMessage(w http.ResponseWriter, r *http.Request, idText string) {
	if !requireMethod(w, r, http.MethodDelete) {
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "invalid_sms_id", "SMS message ID must be a positive integer")
		return
	}
	message, err := s.store.SMSMessage(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if err := s.deleteSMSMessages(r.Context(), []store.SMSMessage{message}); err != nil {
		s.writeDeviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"deleted": true}})
}

func (s *Server) syncModemSMS(ctx context.Context, onlyDevice string) {
	s.smsSyncMu.Lock()
	defer s.smsSyncMu.Unlock()
	if s.devices == nil {
		return
	}
	configs, err := s.store.ListDevices(ctx)
	if err != nil {
		s.logger.Warn("list devices for SMS synchronization failed", "error", err)
		return
	}
	for _, config := range configs {
		if onlyDevice != "" && config.ID != onlyDevice {
			continue
		}
		// A PC/SC USB reader has no modem storage or AT command channel. Its
		// messages are delivered by the active VoWiFi IMS session, so attempting
		// an AT+CMGL catch-up scan would only poison the reader's health state
		// with ErrNoATPort.
		if !supportsModemSMSStorage(config) {
			continue
		}
		// Do not queue CMGL traffic on the same serial actor while VoWiFi is
		// reading the SIM or running AKA. Once the session is stable, resume the
		// SM/ME scan as a catch-up path: an SMS submitted while the card was
		// offline may be delivered to modem storage when it comes back, even
		// though subsequent live SMS is delivered by SIP MESSAGE.
		if s.vowifi != nil {
			state, stateErr := s.vowifi.State(config.ID)
			deferSync := shouldDeferModemSMSSync(state, stateErr)
			if !deferSync && stateErr == nil && state.Enabled && state.Phase == vowifi.PhaseFailed {
				if controller, ok := s.vowifi.(VoWiFiSMSSyncController); ok {
					deferSync = controller.ModemSMSSyncBlocked(config.ID)
				}
			}
			if deferSync {
				s.logger.Debug("modem SMS synchronization deferred during VoWiFi setup",
					"category", "sms", "device_id", config.ID, "phase", state.Phase)
				continue
			}
		}
		entry, physicalID, present := s.physicalForConfig(config)
		if !present {
			continue
		}
		identityBefore := smsIdentityFromSnapshot(entry.Snapshot)
		// Store new SMS and announce them with +CMTI. Re-applied every scan:
		// firmware (e.g. OpenStick 410) can reset CNMI after a profile switch.
		setupContext, cancelSetup := context.WithTimeout(ctx, 5*time.Second)
		_, setupErr := s.devices.ExecuteAT(setupContext, physicalID, `AT+CNMI=2,1,0,0,0`)
		cancelSetup()
		if setupErr != nil {
			s.logger.Debug("cellular SMS notification setup skipped", "device_id", config.ID, "error", setupErr)
		}
		listContext, cancelList := context.WithTimeout(ctx, 30*time.Second)
		listing, err := s.devices.ListSMS(listContext, physicalID)
		cancelList()
		if err != nil {
			s.logger.Debug("modem SMS synchronization skipped", "device_id", config.ID, "error", err)
			continue
		}
		s.rememberSMSStorage(config.ID, listing.Storage)
		messages := listing.Messages
		currentEntry, currentErr := s.devices.Get(physicalID)
		if currentErr != nil || !currentEntry.Discovered {
			s.logger.Debug("modem SMS synchronization lost device identity", "device_id", config.ID, "error", currentErr)
			continue
		}
		identityAfter := smsIdentityFromSnapshot(currentEntry.Snapshot)
		if identityBefore != identityAfter {
			s.logger.Info(
				"modem SMS synchronization deferred after subscription identity changed",
				"category", "sms", "device_id", config.ID,
				"previous_iccid", identityBefore.ICCID, "current_iccid", identityAfter.ICCID,
			)
			continue
		}
		localPhone := s.smsLocalPhone(ctx, config.ID, identityAfter, currentEntry.Snapshot)
		modemIMEI := firstNonEmpty(
			snapshotString(currentEntry.Snapshot, func(snapshot *device.Snapshot) string { return snapshot.IMEI }),
			config.ModemIMEI,
		)
		concatSources := modemSMSConcatSources(messages)
		timestampProfile := modemSMSTimestampProfile(currentEntry.Snapshot)
		autoClear := developer.AutoClearModemStorage(ctx, s.store)
		var clearSlots []modemSMSSlot
		// Multipart IDs derive from the first segment's slot in this scan, so
		// keep segments in storage until complete or modemSMSIncompleteHoldLimit.
		concatSlots := make(map[string][]modemSMSSlot)
		concatComplete := make(map[string]bool)
		concatFirstSeen := make(map[string]time.Time)
		concatSafeToClear := make(map[string]bool)
		for _, message := range messages {
			if message.Direction != device.SMSDirectionStatusReport && firstNonEmpty(message.From, message.To) == "" {
				message.DecodeError = firstNonEmpty(message.DecodeError, "SMS sender address is empty")
			}
			// Archive before sender parsing, delivery-report matching, or inbox
			// persistence. None of those operations may discard the only PDU.
			archiveErr := s.store.SaveSMSRawRecord(ctx, store.SMSRawRecord{
				DeviceID: config.ID, ModemIMEI: modemIMEI, ICCID: identityAfter.ICCID,
				IMSI: identityAfter.IMSI, Storage: message.Storage, Slot: message.Index,
				RawPDU: message.RawPDU, RawUserData: message.RawUserData,
				Encoding: string(message.Encoding), DecodeError: message.DecodeError,
			})
			if archiveErr != nil {
				s.logger.Warn("archive modem SMS failed; keeping modem copy", "category", "sms",
					"device_id", config.ID, "storage", message.Storage, "index", message.Index, "error", archiveErr)
			}
			if message.Direction == device.SMSDirectionStatusReport &&
				message.MessageReference != nil && message.StatusCode != nil {
				_, applyErr := s.store.ApplySMSDeliveryReport(ctx, store.SMSDeliveryReport{
					DeviceID:          config.ID,
					ModemIMEI:         modemIMEI,
					IMSI:              identityAfter.IMSI,
					Peer:              message.To,
					Source:            "cellular_at",
					MessageReference:  *message.MessageReference,
					StatusCode:        *message.StatusCode,
					DeliveryState:     message.DeliveryStatus,
					ServiceCenterTime: message.ServiceCenterTimestamp,
					DischargeTime:     message.DischargeTimestamp,
					ReceivedAt:        time.Now().UTC(),
				})
				if applyErr != nil {
					if !errors.Is(applyErr, store.ErrNotFound) {
						s.logger.Warn("apply modem SMS delivery report failed", "device_id", config.ID, "error", applyErr)
					}
					continue
				}
				if autoClear && archiveErr == nil && message.DecodeError == "" {
					clearSlots = appendModemSMSSlot(clearSlots, message)
				}
				continue
			}
			peer := firstNonEmpty(message.From, message.To, "未知发送方")
			timestamp := time.Now().UTC()
			serviceCenterTimestamp, timestampCorrection := timestampProfile.NormalizeSMSTimestamp(message.ServiceCenterTimestamp)
			if serviceCenterTimestamp != nil {
				timestamp = serviceCenterTimestamp.UTC()
			} else if message.DischargeTimestamp != nil {
				timestamp = message.DischargeTimestamp.UTC()
			}
			direction := "inbound"
			if message.Direction == device.SMSDirectionSubmitted {
				direction = "outbound"
			}
			messageID := modemSMSMessageID(message, modemIMEI, config.ID, peer, concatSources[modemSMSStorageKey(message)])
			modemRecordID := ""
			if strings.TrimSpace(message.RawPDU) != "" {
				modemRecordID = modemSMSRecordID(message)
			}
			metadata := map[string]any{
				"modem_index":        message.Index,
				"storage":            message.Storage,
				"storage_status":     message.StorageStatus,
				"encoding":           message.Encoding,
				"concat":             message.Concat,
				"decode_error":       message.DecodeError,
				"status_code":        message.StatusCode,
				"message_reference":  message.MessageReference,
				"delivery_status":    message.DeliveryStatus,
				"data_coding_scheme": message.DataCodingScheme,
				// Every AT modem periodically rescans persistent SMS storage. Keep a
				// completed multipart row's cursor stable when a decoder presents a
				// segment differently on a later pass, otherwise notification
				// providers can treat the old message as newly inserted.
				"keep_durable_id_on_rescan": true,
			}
			if timestampCorrection != nil {
				metadata["service_center_timestamp"] = serviceCenterTimestamp.UTC()
				metadata["service_center_timestamp_correction"] = timestampCorrection
			}
			if message.Concat != nil && message.Concat.Total > 1 && modemRecordID != "" {
				metadata["modem_record_id"] = modemRecordID
			}
			extra, _ := json.Marshal(metadata)
			saveResult, saveErr := s.store.SaveModemSMSMessage(ctx, store.SMSMessage{
				MessageID:     messageID,
				DeviceID:      config.ID,
				ModemIMEI:     modemIMEI,
				ICCID:         identityAfter.ICCID,
				IMSI:          identityAfter.IMSI,
				LocalPhone:    localPhone,
				Peer:          peer,
				Direction:     direction,
				Body:          message.Text,
				Timestamp:     timestamp,
				Status:        string(message.StorageStatus),
				Source:        "cellular_at",
				PartsTotal:    concatTotal(message.Concat),
				DeliveryState: message.DeliveryStatus,
				Read:          message.StorageStatus == device.SMSStatusReceivedRead,
				Extra:         extra,
			}, modemRecordID)
			if saveErr != nil {
				if message.Concat != nil && message.Concat.Total > 1 {
					concatSafeToClear[messageID] = false
				}
				s.logger.Warn("persist modem SMS failed", "category", "sms", "device_id", config.ID, "raw_error", saveErr)
				continue
			}
			safeToClear := archiveErr == nil && message.DecodeError == "" && strings.TrimSpace(message.Text) != ""
			if saveResult.Deferred {
				continue
			}
			if saveResult.Suppressed {
				if autoClear && safeToClear {
					clearSlots = appendModemSMSSlot(clearSlots, message)
				}
				continue
			}
			if message.Concat != nil && message.Concat.Total > 1 {
				// A segment saved in an earlier scan, before its first segment arrived,
				// sits in a pending-id row. Once this row holds it, that copy is
				// redundant; its creation time is the group's first sighting.
				firstSeen, err := s.store.SupersedePendingConcatSMS(ctx, saveResult.Message)
				if err != nil {
					s.logger.Warn("supersede pending multipart SMS failed", "category", "sms",
						"device_id", config.ID, "error", err)
				} else {
					saveResult.Message.CreatedAt = firstSeen
				}
			}
			if autoClear {
				if message.Concat != nil && message.Concat.Total > 1 {
					if _, seen := concatSafeToClear[messageID]; !seen {
						concatSafeToClear[messageID] = true
					}
					concatSafeToClear[messageID] = concatSafeToClear[messageID] && safeToClear && store.SMSDecodeError(saveResult.Message.Extra) == ""
					concatSlots[messageID] = appendModemSMSSlot(concatSlots[messageID], message)
					concatComplete[messageID] = store.ConcatSMSReadyToNotify(saveResult.Message.MessageID, saveResult.Message.Extra)
					// Kept across merges and rescans; unlike SCTS never missing or skewed.
					concatFirstSeen[messageID] = saveResult.Message.CreatedAt
				} else if safeToClear {
					clearSlots = appendModemSMSSlot(clearSlots, message)
				}
			}
			if saved := saveResult.Message; saveResult.Inserted && saved.Direction == "inbound" && smsMessageReadyToNotify(saved) {
				s.logger.Info("cellular SMS received",
					"category", "sms", "event", "sms.received", "sms_id", saved.ID,
					"device_id", config.ID, "peer", saved.Peer,
					"transport", "cellular_at", "encoding", message.Encoding,
					"parts", saved.PartsTotal,
				)
			}
		}
		if autoClear {
			for messageID, slots := range concatSlots {
				if !concatSafeToClear[messageID] {
					continue
				}
				if concatComplete[messageID] {
					clearSlots = append(clearSlots, slots...)
				} else if time.Since(concatFirstSeen[messageID]) > modemSMSIncompleteHoldLimit {
					s.logger.Info("clearing incomplete multipart SMS from modem storage",
						"category", "sms", "device_id", config.ID, "segments", len(slots),
						"first_seen", concatFirstSeen[messageID])
					clearSlots = append(clearSlots, slots...)
				}
			}
			s.clearPersistedModemSMS(ctx, physicalID, config.ID, clearSlots)
		}
	}
}

type modemSMSSlot struct {
	storage string
	index   int
	rawPDU  string
}

func appendModemSMSSlot(slots []modemSMSSlot, message device.SMSMessage) []modemSMSSlot {
	storage := strings.ToUpper(strings.TrimSpace(message.Storage))
	if (storage != "SM" && storage != "ME") || message.Index < 0 {
		return slots
	}
	for _, existing := range slots {
		if existing.storage == storage && existing.index == message.Index {
			return slots
		}
	}
	return append(slots, modemSMSSlot{storage: storage, index: message.Index, rawPDU: message.RawPDU})
}

func sortModemSMSSlotsDescending(slots []modemSMSSlot) {
	sort.SliceStable(slots, func(i, j int) bool {
		if slots[i].storage != slots[j].storage {
			return slots[i].storage > slots[j].storage
		}
		return slots[i].index > slots[j].index
	})
}

func (s *Server) clearPersistedModemSMS(ctx context.Context, physicalID, configID string, slots []modemSMSSlot) {
	if len(slots) == 0 || s.devices == nil {
		return
	}
	sortModemSMSSlotsDescending(slots)
	for _, slot := range slots {
		deleteContext, cancelDelete := context.WithTimeout(ctx, 10*time.Second)
		err := s.devices.DeleteSMSFromStorageIfMatches(deleteContext, physicalID, slot.storage, slot.index, slot.rawPDU)
		cancelDelete()
		if err != nil {
			if s.logger != nil {
				s.logger.Warn(
					"clear persisted modem SMS failed",
					"category", "sms", "device_id", configID,
					"storage", slot.storage, "index", slot.index, "error", err,
				)
			}
			continue
		}
		s.noteSMSStorageFreed(configID, slot.storage)
	}
}

func modemSMSRecordID(message device.SMSMessage) string {
	digest := sha256.Sum256([]byte(message.RawPDU))
	return fmt.Sprintf(
		"modem:%s:%d:%s",
		message.Storage,
		message.Index,
		hex.EncodeToString(digest[:8]),
	)
}

func modemSMSMessageID(message device.SMSMessage, modemIMEI, deviceID, peer, concatSource string) string {
	if message.Concat != nil && message.Concat.Total > 1 {
		// A segment of a carrier-split long SMS. Address the whole message
		// with a storage-generation id so SaveSMSMessage folds every segment
		// into one row without colliding with an older message that reused the
		// same UDH reference. SM and ME can expose duplicate copies of the same
		// slots, so the generation uses the first segment index, not storage.
		source := firstNonEmpty(concatSource, "cellular_at")
		return store.StableConcatMessageID(
			source, modemIMEI, deviceID, peer,
			message.Concat.Reference, message.Concat.Total,
		)
	}
	return modemSMSRecordID(message)
}

type smsSubscriptionIdentity struct {
	ICCID string
	IMSI  string
}

func modemSMSTimestampProfile(snapshot *device.Snapshot) vowifi.CarrierProfile {
	if snapshot == nil {
		return vowifi.ResolveCarrierProfile(vowifi.SIMIdentity{})
	}
	identity := vowifi.SIMIdentity{
		ICCID: snapshot.ICCID, IMSI: snapshot.IMSI, SPN: snapshot.SPN,
		GID1: snapshot.GID1, GID2: snapshot.GID2,
	}
	// Use the SIM's home network, never the visited registration operator or
	// the host's location. CarrierForSIM also handles DITO sponsor identities.
	if (snapshot.MNCLength == 2 || snapshot.MNCLength == 3) && len(snapshot.IMSI) >= 3+snapshot.MNCLength {
		identity.HomeMCC, identity.HomeMNC = snapshot.IMSI[:3], snapshot.IMSI[3:3+snapshot.MNCLength]
	} else if plmn, _, _, ok := device.CarrierForSIM(device.CarrierIdentity{
		ICCID: snapshot.ICCID, IMSI: snapshot.IMSI, SPN: snapshot.SPN,
		GID1: snapshot.GID1, GID2: snapshot.GID2, MNCLength: snapshot.MNCLength,
	}); ok && len(plmn) >= 5 {
		identity.HomeMCC, identity.HomeMNC = plmn[:3], plmn[3:]
	}
	return vowifi.ResolveCarrierProfile(identity)
}

func smsIdentityFromSnapshot(snapshot *device.Snapshot) smsSubscriptionIdentity {
	if snapshot == nil {
		return smsSubscriptionIdentity{}
	}
	return smsSubscriptionIdentity{
		ICCID: strings.TrimSpace(snapshot.ICCID),
		IMSI:  strings.TrimSpace(snapshot.IMSI),
	}
}

func (s *Server) smsLocalPhone(
	ctx context.Context,
	deviceID string,
	identity smsSubscriptionIdentity,
	snapshot *device.Snapshot,
) string {
	if identity.ICCID != "" {
		if number, err := s.store.PhoneNumberForICCID(ctx, identity.ICCID); err == nil {
			return number
		} else if !errors.Is(err, store.ErrNotFound) {
			s.logger.Debug("read SMS phone association failed", "iccid", identity.ICCID, "error", err)
		}
	}
	if s.vowifi != nil {
		if state, err := s.vowifi.State(strings.TrimSpace(deviceID)); err == nil &&
			strings.TrimSpace(state.ICCID) == identity.ICCID {
			if number := strings.TrimSpace(state.PhoneNumber); number != "" {
				return number
			}
		}
	}
	if snapshot != nil && strings.TrimSpace(snapshot.ICCID) == identity.ICCID {
		return strings.TrimSpace(snapshot.Phone.Number)
	}
	return ""
}

// modemSMSConcatSources identifies every multipart group by the storage slot of
// its first segment. Carrier and modem storage can interleave unrelated SMS
// between segments, so deriving that slot through index arithmetic separates a
// single long SMS into several rows. The real first-segment slot also keeps
// messages that reuse the same UDH reference in distinct groups.
func modemSMSConcatSources(messages []device.SMSMessage) map[string]string {
	firsts := make(map[string][]device.SMSMessage)
	for _, message := range messages {
		if message.Concat == nil || message.Concat.Total <= 1 || message.Concat.Sequence != 1 {
			continue
		}
		peer := firstNonEmpty(message.From, message.To)
		if peer == "" {
			continue
		}
		key := modemSMSConcatKey(message, peer)
		firsts[key] = append(firsts[key], message)
	}
	for key := range firsts {
		sort.Slice(firsts[key], func(i, j int) bool { return firsts[key][i].Index < firsts[key][j].Index })
	}

	result := make(map[string]string)
	for _, message := range messages {
		if message.Concat == nil || message.Concat.Total <= 1 {
			continue
		}
		peer := firstNonEmpty(message.From, message.To)
		if peer == "" {
			continue
		}
		source := ""
		candidates := firsts[modemSMSConcatKey(message, peer)]
		for _, first := range candidates {
			if first.Index > message.Index {
				break
			}
			source = fmt.Sprintf("cellular_at:%d", first.Index)
		}
		if source == "" {
			// A later segment can sit below its first segment (out-of-order arrival
			// into a freed slot). Join it only to a first segment the service center
			// stamped at the same time, so a leftover segment of an older message that
			// reused the reference stays apart.
			if first, ok := sameSubmissionFirstSegment(message, candidates); ok {
				source = fmt.Sprintf("cellular_at:%d", first.Index)
			}
		}
		if source == "" {
			source = fmt.Sprintf("cellular_at:pending:%d", message.Index)
		}
		result[modemSMSStorageKey(message)] = source
	}
	return result
}

// modemSMSSameSubmissionWindow bounds the service-center timestamp difference
// between segments of one multipart SMS; the carrier stamps them together.
const modemSMSSameSubmissionWindow = 5 * time.Minute

// sameSubmissionFirstSegment returns the first segment whose service-center
// timestamp is closest to the segment's, within modemSMSSameSubmissionWindow.
// Without timestamps on both, the match is unproven and none is returned.
func sameSubmissionFirstSegment(segment device.SMSMessage, firsts []device.SMSMessage) (device.SMSMessage, bool) {
	var best device.SMSMessage
	found := false
	if segment.ServiceCenterTimestamp == nil {
		return best, false
	}
	bestGap := modemSMSSameSubmissionWindow
	for _, first := range firsts {
		if first.ServiceCenterTimestamp == nil {
			continue
		}
		gap := first.ServiceCenterTimestamp.Sub(*segment.ServiceCenterTimestamp).Abs()
		if gap <= bestGap {
			best, bestGap, found = first, gap, true
		}
	}
	return best, found
}

func modemSMSConcatKey(message device.SMSMessage, peer string) string {
	return peer + ":" + strconv.Itoa(message.Concat.Reference) + ":" + strconv.Itoa(message.Concat.Total)
}

func modemSMSStorageKey(message device.SMSMessage) string {
	return message.Storage + ":" + strconv.Itoa(message.Index)
}

func (s *Server) deleteSMSMessages(ctx context.Context, messages []store.SMSMessage) error {
	s.smsSyncMu.Lock()
	defer s.smsSyncMu.Unlock()
	for _, message := range messages {
		if err := s.deleteModemSMS(ctx, message); err != nil {
			return err
		}
	}
	for _, message := range messages {
		if err := s.store.DeleteSMSMessage(ctx, message.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) deleteModemSMS(ctx context.Context, stored store.SMSMessage) error {
	if stored.Source != "cellular_at" ||
		(!strings.HasPrefix(stored.MessageID, "modem:") && !strings.HasPrefix(stored.MessageID, store.ConcatMessageIDPrefix)) {
		return nil
	}
	if s.devices == nil {
		return errors.New("device manager is unavailable for modem SMS deletion")
	}
	configs, err := s.store.ListDevices(ctx)
	if err != nil {
		return fmt.Errorf("list devices for modem SMS deletion: %w", err)
	}
	var config store.Device
	found := false
	for _, candidate := range configs {
		if stored.ModemIMEI != "" && candidate.ModemIMEI == stored.ModemIMEI {
			config, found = candidate, true
			break
		}
	}
	if !found {
		for _, candidate := range configs {
			if candidate.ID == stored.DeviceID {
				config, found = candidate, true
				break
			}
		}
	}
	if !found {
		// Removed devices leave SMS history that can be deleted locally.
		return nil
	}
	_, physicalID, present := s.physicalForConfig(config)
	if !present {
		return device.ErrNotFound
	}
	listContext, cancelList := context.WithTimeout(ctx, 30*time.Second)
	listing, err := s.devices.ListSMS(listContext, physicalID)
	cancelList()
	if err != nil {
		return fmt.Errorf("list modem SMS before deletion: %w", err)
	}
	s.rememberSMSStorage(config.ID, listing.Storage)
	modemMessages := listing.Messages
	concatSources := modemSMSConcatSources(modemMessages)
	locations := make(map[string]device.SMSMessage)
	for _, message := range modemMessages {
		peer := firstNonEmpty(message.From, message.To)
		if peer == "" || modemSMSMessageID(message, stored.ModemIMEI, config.ID, peer, concatSources[modemSMSStorageKey(message)]) != stored.MessageID {
			continue
		}
		locations[modemSMSStorageKey(message)] = message
	}
	for _, message := range locations {
		deleteContext, cancelDelete := context.WithTimeout(ctx, 10*time.Second)
		err := s.devices.DeleteSMSFromStorage(deleteContext, physicalID, message.Storage, message.Index)
		cancelDelete()
		if err != nil {
			return fmt.Errorf("delete modem SMS from %s index %d: %w", message.Storage, message.Index, err)
		}
	}
	return nil
}

func supportsModemSMSStorage(config store.Device) bool {
	deviceType := store.NormalizeDeviceType(config.DeviceType)
	if deviceType == store.DeviceTypeUSBSIMReader {
		return false
	}
	if deviceType == store.DeviceTypeWiFi410 {
		return strings.TrimSpace(config.ATPort) != ""
	}
	return true
}

func shouldDeferModemSMSSync(state vowifi.State, stateErr error) bool {
	if stateErr != nil || !state.Enabled {
		return false
	}
	// Setup phases own the UICC/AT path. Once IMS SMS is stable, allow the modem
	// storage catch-up scan. A failed phase is also eligible unless the runtime's
	// separate busy/retry signal says an automatic recovery currently owns AT.
	switch state.Phase {
	case vowifi.PhaseSMSReady, vowifi.PhaseFailed:
		return false
	default:
		return true
	}
}

// modemSMSIncompleteHoldLimit bounds how long segments of an incomplete
// multipart SMS occupy modem storage after VoCat first stored them, so a
// segment the carrier lost cannot fill the limited slots forever.
const modemSMSIncompleteHoldLimit = 24 * time.Hour

type cellularSMSArrivalSource interface {
	SMSArrivals() <-chan struct{}
}

// StartSMSSyncLoop persists inbound cellular SMS even when no client has the
// SMS page open. A +CMTI from any modem triggers an immediate scan; the
// periodic tick is the safety net. The first tick is delayed so startup
// SIM/AKA work gets exclusive use of the modem. Stable VoWiFi sessions still
// scan SM and ME as a catch-up path for messages delivered while offline.
func (s *Server) StartSMSSyncLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	var arrivals <-chan struct{}
	if source, ok := s.devices.(cellularSMSArrivalSource); ok {
		arrivals = source.SMSArrivals()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.syncModemSMS(ctx, "")
		case <-arrivals:
			// One arriving during the scan stays buffered for another pass.
			started := time.Now()
			s.syncModemSMS(ctx, "")
			s.logger.Debug("modem SMS scan after +CMTI finished",
				"category", "sms", "duration", time.Since(started))
		}
	}
}

func storedSMSResponse(message store.SMSMessage) map[string]any {
	body := smsdecode.Preview(message.Body)
	decodeError := store.SMSDecodeError(message.Extra)
	decodeStatus := "decoded"
	if decodeError != "" {
		decodeStatus = "failed"
	} else if strings.TrimSpace(body) == "" {
		decodeStatus = "empty"
	}
	return map[string]any{
		"id":             message.ID,
		"message_id":     message.MessageID,
		"device_id":      message.DeviceID,
		"modem_imei":     message.ModemIMEI,
		"iccid":          message.ICCID,
		"imsi":           message.IMSI,
		"local_phone":    message.LocalPhone,
		"peer":           message.Peer,
		"direction":      message.Direction,
		"body":           body,
		"content":        body,
		"decode_status":  decodeStatus,
		"decode_error":   decodeError,
		"sender":         ternaryString(message.Direction == "outbound", "", message.Peer),
		"recipient":      ternaryString(message.Direction == "outbound", message.Peer, ""),
		"type":           "sms",
		"timestamp":      message.Timestamp,
		"status":         message.Status,
		"source":         message.Source,
		"parts_total":    message.PartsTotal,
		"delivery_state": message.DeliveryState,
	}
}

func reverseSMS(messages []store.SMSMessage) {
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
}

func concatTotal(value *device.SMSConcatInfo) int {
	if value == nil || value.Total < 1 {
		return 1
	}
	return value.Total
}

func ternaryString(condition bool, yes string, no string) string {
	if condition {
		return yes
	}
	return no
}

func queryLimit(r *http.Request, fallback int) int {
	value, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || value < 1 {
		return fallback
	}
	if value > 1000 {
		return 1000
	}
	return value
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "the requested record was not found")
		return
	}
	s.logger.Error("database operation failed", "category", "system", "event", "store.operation_failed", "raw_error", err)
	writeError(w, http.StatusInternalServerError, "database_error", "the database operation failed")
}

func (s *Server) rememberSMSStorage(configID string, usage device.SMSStorageUsage) {
	if s == nil || !usage.Known() {
		return
	}
	s.smsStorageMu.Lock()
	defer s.smsStorageMu.Unlock()
	if s.smsStorage == nil {
		s.smsStorage = make(map[string]device.SMSStorageUsage)
	}
	s.smsStorage[configID] = usage
}

func (s *Server) smsStorageUsage(configID string) (device.SMSStorageUsage, bool) {
	if s == nil {
		return device.SMSStorageUsage{}, false
	}
	s.smsStorageMu.Lock()
	defer s.smsStorageMu.Unlock()
	usage, ok := s.smsStorage[configID]
	return usage, ok && usage.Known()
}

func (s *Server) noteSMSStorageFreed(configID, storage string) {
	if s == nil {
		return
	}
	s.smsStorageMu.Lock()
	defer s.smsStorageMu.Unlock()
	usage, ok := s.smsStorage[configID]
	if !ok {
		return
	}
	switch strings.ToUpper(strings.TrimSpace(storage)) {
	case "SM":
		if usage.SM.Used > 0 {
			usage.SM.Used--
		}
	case "ME":
		if usage.ME.Used > 0 {
			usage.ME.Used--
		}
	default:
		return
	}
	s.smsStorage[configID] = usage
}
