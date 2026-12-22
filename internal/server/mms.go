package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/exportproxy"
	"vocat/internal/mms"
	"vocat/internal/netguard"
	"vocat/internal/smsdecode"
	"vocat/internal/store"
)

const (
	mmsScanInterval    = time.Minute
	mmsDownloadTimeout = 4 * time.Minute
	// maxMMSTunnelAPNs bounds the ePDG sign-ins one attempt may cost the SIM.
	maxMMSTunnelAPNs = 3
)

// Reasons shown beside an MMS that has not been retrieved.
const (
	mmsReasonDataOff     = "data_off"
	mmsReasonVoWiFiWait  = "vowifi_not_ready"
	mmsReasonSIMChanged  = "sim_changed"
	mmsReasonUnreachable = "download_failed"
	mmsReasonGone        = "gone"
	mmsReasonInvalid     = "invalid"
)

// mmsRetryDelays spaces automatic attempts. Each one uses the subscriber's
// data or an ePDG sign-in, so the download is given up after the last.
var mmsRetryDelays = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 8 * time.Hour}

// MMSTunnel is a short-lived ePDG connection to a carrier data APN.
type MMSTunnel interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	Close(context.Context) error
}

// MMSTunnelOpener signs the device's SIM in to an APN over its ePDG.
type MMSTunnelOpener func(ctx context.Context, deviceID, apn string) (MMSTunnel, error)

// mmsRoute is one network path on which an MMSC may be reachable.
type mmsRoute struct {
	name     string
	settings []mms.Settings
	open     func(context.Context) (mms.Dial, func(), error)
}

// StartMMSLoop retrieves announced multimedia messages until ctx is cancelled.
func (s *Server) StartMMSLoop(ctx context.Context) {
	for {
		inserted := s.store.SMSInserted()
		if err := s.trackMMSNotifications(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("scan MMS notifications failed", "category", "sms", "error", err)
		}
		if err := s.downloadDueMMS(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("read MMS queue failed", "category", "sms", "error", err)
		}
		timer := time.NewTimer(mmsScanInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-inserted:
		case <-s.mmsWake:
		}
		timer.Stop()
	}
}

func (s *Server) wakeMMSLoop() {
	select {
	case s.mmsWake <- struct{}{}:
	default:
	}
}

func (s *Server) trackMMSNotifications(ctx context.Context) error {
	var afterID int64
	for {
		messages, err := s.store.UntrackedWAPPushSMS(ctx, afterID, 200)
		if err != nil || len(messages) == 0 {
			return err
		}
		for _, message := range messages {
			afterID = message.ID
			if !store.ConcatSMSReadyToNotify(message.MessageID, message.Extra) {
				continue
			}
			notification, ok := mmsNotificationFromSMS(message)
			if !ok {
				continue
			}
			tracked := store.MMSMessage{
				SMSID: message.ID, Status: store.MMSPending,
				ContentLocation: notification.ContentLocation, TransactionID: notification.TransactionID,
				Sender: notification.From, Subject: notification.Subject,
				Size: notification.Size, ExpiresAt: notification.ExpiresAt,
			}
			if _, err := mms.ParseLocation(notification.ContentLocation); err != nil {
				tracked.Status, tracked.Reason = store.MMSFailed, mmsReasonInvalid
			}
			if err := s.store.TrackMMS(ctx, tracked); err != nil {
				return err
			}
		}
	}
}

// mmsNotificationFromSMS recovers the notification bytes behind a stored WAP
// Push. The visible body holds only the subject.
func mmsNotificationFromSMS(message store.SMSMessage) (smsdecode.MMSNotification, bool) {
	var extra struct {
		UserData string            `json:"raw_user_data"`
		TPDU     string            `json:"raw_tpdu"`
		Parts    map[string]string `json:"concat_parts"`
	}
	if json.Unmarshal(message.Extra, &extra) != nil {
		return smsdecode.MMSNotification{}, false
	}
	payload := extra.UserData
	switch {
	case len(extra.Parts) > 0:
		payload = ""
		for sequence := 1; sequence <= len(extra.Parts); sequence++ {
			payload += extra.Parts[strconv.Itoa(sequence)]
		}
	case payload == "" && extra.TPDU != "":
		tpdu, err := hex.DecodeString(extra.TPDU)
		if err != nil {
			return smsdecode.MMSNotification{}, false
		}
		decoded, err := device.DecodeSMSDeliverTPDU(tpdu)
		if err != nil {
			return smsdecode.MMSNotification{}, false
		}
		payload = decoded.RawUserData
	}
	return smsdecode.ParseHexMMSNotification(payload, message.Timestamp)
}

func (s *Server) downloadDueMMS(ctx context.Context) error {
	due, err := s.store.DueMMS(ctx, time.Now(), 50)
	if err != nil {
		return err
	}
	for _, item := range due {
		if ctx.Err() != nil {
			return nil
		}
		s.downloadMMS(ctx, item)
	}
	return nil
}

func (s *Server) downloadMMS(ctx context.Context, item store.MMSMessage) {
	now := time.Now().UTC()
	if !item.ExpiresAt.IsZero() && now.After(item.ExpiresAt) && !item.Requested {
		item.Status, item.Reason, item.Error = store.MMSExpired, mmsReasonGone, ""
		s.saveMMSProgress(ctx, item)
		return
	}
	message, err := s.store.SMSMessage(ctx, item.SMSID)
	if err != nil {
		return // Deleted meanwhile; its record is gone with it.
	}
	logger := s.logger.With("category", "sms", "sms_id", item.SMSID, "device_id", message.DeviceID)

	ctx, cancel := context.WithTimeout(ctx, mmsDownloadTimeout)
	defer cancel()
	routes, reason := s.mmsCarrierRoutes(ctx, message)
	if reason != "" && !item.Requested {
		// Nothing was tried, so this does not count as an attempt.
		item.Reason, item.Error = reason, ""
		item.NextAttemptAt = now.Add(mmsScanInterval)
		s.saveMMSProgress(ctx, item)
		return
	}
	// Some carriers also serve content on the public internet.
	routes = append(routes, mmsPublicRoute(ctx, item.ContentLocation)...)

	content, routeName, err := fetchMMS(ctx, routes, item)
	if err == nil {
		parts := make([]store.MMSPart, 0, len(content.Parts))
		for _, part := range content.Parts {
			parts = append(parts, store.MMSPart{ContentType: part.ContentType, Name: part.Name, Text: part.Text, Data: part.Data})
		}
		if err := s.store.CompleteMMS(ctx, item.SMSID, content.From, content.Subject, parts); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				logger.Warn("save MMS content failed", "error", err)
			}
			return
		}
		logger.Info("MMS retrieved", "event", "mms.received", "route", routeName, "parts", len(parts))
		return
	}
	if reason == "" {
		reason = mmsReasonUnreachable
	}
	item.Reason, item.Error = reason, err.Error()
	item.Requested = false
	switch {
	case errors.Is(err, mms.ErrGone):
		item.Status, item.Reason = store.MMSExpired, mmsReasonGone
	case errors.Is(err, mms.ErrTooLarge) || item.Attempts >= len(mmsRetryDelays):
		item.Status = store.MMSFailed
	default:
		item.NextAttemptAt = now.Add(mmsRetryDelays[item.Attempts])
	}
	item.Attempts++
	logger.Warn("MMS retrieval failed", "attempt", item.Attempts, "status", item.Status, "error", err)
	s.saveMMSProgress(context.WithoutCancel(ctx), item)
}

func (s *Server) saveMMSProgress(ctx context.Context, item store.MMSMessage) {
	if err := s.store.UpdateMMSProgress(ctx, item); err != nil && ctx.Err() == nil {
		s.logger.Warn("save MMS state failed", "category", "sms", "sms_id", item.SMSID, "error", err)
	}
}

// mmsCarrierRoutes lists the paths into the carrier network of the SIM that
// received the message. It never enables data or VoWiFi by itself; reason says
// why there is no path.
func (s *Server) mmsCarrierRoutes(ctx context.Context, message store.SMSMessage) (routes []mmsRoute, reason string) {
	config, err := s.store.Device(ctx, message.DeviceID)
	if err != nil {
		return nil, mmsReasonDataOff
	}
	settings := mms.ForIMSI(message.IMSI)
	if config.VoWiFiEnabled {
		if s.vowifi == nil || s.openMMSTunnel == nil {
			return nil, mmsReasonVoWiFiWait
		}
		state, err := s.vowifi.State(config.ID)
		if err != nil || !state.IMSReady {
			return nil, mmsReasonVoWiFiWait
		}
		if !sameICCID(state.ICCID, message.ICCID) {
			return nil, mmsReasonSIMChanged
		}
		return s.mmsTunnelRoutes(config.ID, settings), ""
	}
	entry, _, present := s.physicalForConfig(config)
	if !present || !config.NetworkEnabled || strings.TrimSpace(config.Interface) == "" {
		return nil, mmsReasonDataOff
	}
	if entry.Snapshot == nil || !sameICCID(entry.Snapshot.ICCID, message.ICCID) {
		return nil, mmsReasonSIMChanged
	}
	networkInterface := strings.TrimSpace(config.Interface)
	return []mmsRoute{{
		name: "cellular", settings: settings,
		open: func(context.Context) (mms.Dial, func(), error) {
			return func(ctx context.Context, _, address string) (net.Conn, error) {
				return exportproxy.DialInterface(ctx, networkInterface, address)
			}, func() {}, nil
		},
	}}, ""
}

func (s *Server) mmsTunnelRoutes(deviceID string, settings []mms.Settings) []mmsRoute {
	if len(settings) == 0 {
		settings = []mms.Settings{{APN: "mms"}}
	}
	var routes []mmsRoute
	for _, item := range settings {
		// Carriers list one APN once per proxy; one sign-in serves them all.
		if index := slices.IndexFunc(routes, func(route mmsRoute) bool {
			return strings.EqualFold(route.settings[0].APN, item.APN)
		}); index >= 0 {
			routes[index].settings = append(routes[index].settings, item)
			continue
		}
		if len(routes) == maxMMSTunnelAPNs {
			continue
		}
		apn := item.APN
		routes = append(routes, mmsRoute{
			name: "vowifi " + apn, settings: []mms.Settings{item},
			open: func(ctx context.Context) (mms.Dial, func(), error) {
				tunnel, err := s.openMMSTunnel(ctx, deviceID, apn)
				if err != nil {
					return nil, nil, err
				}
				return tunnel.DialContext, func() {
					closeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					defer cancel()
					_ = tunnel.Close(closeContext)
				}, nil
			},
		})
	}
	return routes
}

func mmsPublicRoute(ctx context.Context, location string) []mmsRoute {
	if _, err := netguard.ValidatePublicURL(ctx, location, false); err != nil {
		return nil // Carrier-internal host.
	}
	return []mmsRoute{{
		name: "internet",
		open: func(context.Context) (mms.Dial, func(), error) {
			return netguard.PublicDialer(15 * time.Second), func() {}, nil
		},
	}}
}

// fetchMMS tries each route, through its MMS proxy and then directly.
func fetchMMS(ctx context.Context, routes []mmsRoute, item store.MMSMessage) (smsdecode.MMSMessage, string, error) {
	if len(routes) == 0 {
		return smsdecode.MMSMessage{}, "", errors.New("the MMSC is only reachable through the carrier network")
	}
	var failures []error
	for _, route := range routes {
		content, err := fetchMMSRoute(ctx, route, item)
		if err == nil {
			return content, route.name, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", route.name, withoutURL(err)))
		if ctx.Err() != nil {
			break
		}
	}
	return smsdecode.MMSMessage{}, "", errors.Join(failures...)
}

func fetchMMSRoute(ctx context.Context, route mmsRoute, item store.MMSMessage) (smsdecode.MMSMessage, error) {
	dial, release, err := route.open(ctx)
	if err != nil {
		return smsdecode.MMSMessage{}, err
	}
	defer release()
	proxies := make([]string, 0, len(route.settings)+1)
	for _, settings := range append(slices.Clone(route.settings), mms.Settings{}) {
		if !slices.Contains(proxies, settings.Proxy) {
			proxies = append(proxies, settings.Proxy)
		}
	}
	var lastErr error
	for _, proxy := range proxies {
		data, err := mms.Fetch(ctx, dial, proxy, item.ContentLocation)
		if err == nil {
			var content smsdecode.MMSMessage
			if content, err = smsdecode.ParseMMSMessage(data); err == nil {
				acknowledgeMMS(ctx, dial, route.settings, proxy, firstNonEmpty(content.TransactionID, item.TransactionID))
				return content, nil
			}
		}
		// The first proxy's error is the carrier's own; keep it over the
		// connection failures of the fallbacks.
		if lastErr == nil || errors.Is(err, mms.ErrGone) || errors.Is(err, mms.ErrTooLarge) {
			lastErr = err
		}
		if errors.Is(err, mms.ErrGone) || errors.Is(err, mms.ErrTooLarge) {
			break
		}
	}
	return smsdecode.MMSMessage{}, lastErr
}

// acknowledgeMMS is best effort: without it the MMSC may announce the message
// again, which costs a duplicate row but no content.
func acknowledgeMMS(ctx context.Context, dial mms.Dial, settings []mms.Settings, proxy, transactionID string) {
	index := slices.IndexFunc(settings, func(item mms.Settings) bool { return item.Proxy == proxy })
	if index < 0 || transactionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = mms.Acknowledge(ctx, dial, settings[index], smsdecode.EncodeMMSNotifyResponse(transactionID))
}

// withoutURL drops the request URL net/http adds to errors: an MMS content
// location is a bearer secret for the message.
func withoutURL(err error) error {
	var requestError *url.Error
	if errors.As(err, &requestError) {
		return requestError.Err
	}
	return err
}

func sameICCID(current, stored string) bool {
	current, stored = strings.TrimSpace(current), strings.TrimSpace(stored)
	return current != "" && strings.EqualFold(current, stored)
}

// attachMMS adds multimedia content to thread responses, in message order.
func (s *Server) attachMMS(ctx context.Context, messages []store.SMSMessage, responses []map[string]any) error {
	ids := make([]int64, len(messages))
	for index, message := range messages {
		ids[index] = message.ID
	}
	found, err := s.store.MMSForSMS(ctx, ids)
	if err != nil {
		return err
	}
	for index, message := range messages {
		if item, ok := found[message.ID]; ok {
			responses[index]["type"] = "mms"
			responses[index]["mms"] = mmsResponse(item)
		}
	}
	return nil
}

func mmsResponse(item store.MMSMessage) map[string]any {
	parts := make([]map[string]any, 0, len(item.Parts))
	for _, part := range item.Parts {
		parts = append(parts, map[string]any{
			"id": part.ID, "content_type": part.ContentType, "name": part.Name,
			"text": part.Text, "size": part.Size, "inline": mmsInlineType(part.ContentType),
		})
	}
	result := map[string]any{
		"status": item.Status, "sender": item.Sender, "subject": item.Subject, "size": item.Size,
		"reason": item.Reason, "error": item.Error, "parts": parts,
	}
	if !item.ExpiresAt.IsZero() {
		result["expires_at"] = item.ExpiresAt
	}
	return result
}

// mmsInlineType lists the formats served for display. Everything else a sender
// attaches, notably HTML and SVG, is only offered as a download.
func mmsInlineType(contentType string) bool {
	switch contentType {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/bmp",
		"audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg", "audio/wav", "audio/x-wav", "audio/amr", "audio/3gpp",
		"video/mp4", "video/3gpp", "video/3gpp2", "video/webm", "video/quicktime":
		return true
	}
	return false
}

func (s *Server) handleMMSPart(w http.ResponseWriter, r *http.Request, idText string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusNotFound, "not_found", "MMS part not found")
		return
	}
	part, err := s.store.MMSPart(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	contentType, disposition := "application/octet-stream", "attachment"
	if mmsInlineType(part.ContentType) {
		contentType = part.ContentType
		if r.URL.Query().Get("download") != "1" {
			disposition = "inline"
		}
	}
	name := part.Name
	if name == "" {
		name = fmt.Sprintf("mms-%d", id)
		if extensions, _ := mime.ExtensionsByType(part.ContentType); len(extensions) > 0 {
			name += extensions[len(extensions)-1]
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(part.Data))
}

func (s *Server) handleMMSDownload(w http.ResponseWriter, r *http.Request, idText string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "invalid_sms_id", "SMS message ID must be a positive integer")
		return
	}
	if err := s.store.RequestMMS(r.Context(), id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.wakeMMSLoop()
	writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]any{"queued": true}})
}
