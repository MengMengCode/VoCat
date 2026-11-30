package ims

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"vocat/internal/vowifi"
)

var (
	ErrCallNotFound = errors.New("ims: call not found")
	ErrCallState    = errors.New("ims: call is not in the required state")
)

const terminalCallRetention = 30 * time.Second

const (
	mmtelServiceURN = "urn:urn-7:3gpp-service.ims.icsi.mmtel"
	mmtelFeatureTag = "urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel"
)

type imsCall struct {
	public         vowifi.Call
	callID         string
	target         string
	from           string
	to             string
	branch         string
	cseq           uint32
	inviteTarget   string
	invite         *sipRequest
	respond        func([]byte) error
	responses      chan *sipResponse
	remoteTag      string
	routes         []string
	terminated     bool
	media             *rtpMedia
	mediaRouteCleanup func()
	pracked           map[string]bool
	pendingRSeq       string
	prackAcked        chan struct{}
	sessionExpires int
	sessionCancel  context.CancelFunc
}

func (session *Session) Calls() []vowifi.Call {
	session.callMu.Lock()
	defer session.callMu.Unlock()
	now := time.Now().UTC()
	calls := make([]vowifi.Call, 0, len(session.calls))
	for id, call := range session.calls {
		if call.public.EndedAt != nil && now.Sub(*call.public.EndedAt) > terminalCallRetention {
			delete(session.calls, id)
			continue
		}
		calls = append(calls, call.public)
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].StartedAt.Before(calls[j].StartedAt) })
	return calls
}

func (session *Session) DialCall(ctx context.Context, number string) (vowifi.Call, error) {
	number = strings.TrimSpace(number)
	if !validCallNumber(number) {
		return vowifi.Call{}, errors.New("ims: invalid dial number")
	}
	callToken, err := randomHex(18)
	if err != nil {
		return vowifi.Call{}, err
	}
	branch, err := randomHex(12)
	if err != nil {
		return vowifi.Call{}, err
	}
	callID := callToken + "@" + addressHost(session.conn.LocalAddr())
	carrierProfile := vowifi.ResolveCarrierProfile(session.request.Identity)
	target := callTargetURI(number, session.identity.domain, carrierProfile)
	session.mu.Lock()
	cseq := session.cseq
	session.cseq++
	routes := append([]string(nil), session.evidence.ServiceRoute...)
	securityHeaders := runtimeSecurityHeaders(session.securityActive, session.securityAgreement.verifyValue)
	fromIdentity, preferredIdentity, identitySource := session.callOriginatingIdentitiesLocked(carrierProfile)
	session.mu.Unlock()
	media, err := newRTPMedia(session.localMediaIP())
	if err != nil {
		return vowifi.Call{}, err
	}
	body := media.offerSDP(session.localMediaIP())
	transportUpper := strings.ToUpper(session.transport)
	from := "<" + fromIdentity + ">;tag=" + session.fromTag
	to := "<" + target + ">"
	lines := []string{
		"INVITE " + target + " SIP/2.0",
		fmt.Sprintf("Via: SIP/2.0/%s %s;branch=z9hG4bK%s;rport", transportUpper, session.conn.LocalAddr().String(), branch),
		"Max-Forwards: 70",
	}
	lines = append(lines, securityHeaders...)
	if len(routes) == 0 {
		lines = append(lines, "Route: <sip:"+session.endpoint.address()+";transport="+session.transport+";lr>")
	} else {
		for _, route := range routes {
			lines = append(lines, "Route: "+route)
		}
	}
	lines = append(lines,
		"From: "+from,
		"To: "+to,
		"Call-ID: "+callID,
		fmt.Sprintf("CSeq: %d INVITE", cseq),
		session.dialogContactHeader(),
		"P-Preferred-Identity: <"+preferredIdentity+">",
		"P-Preferred-Service: "+mmtelServiceURN,
		`Accept-Contact: *;+g.3gpp.icsi-ref="`+mmtelFeatureTag+`"`,
	)
	lines = session.appendPAccessNetworkInfoHeader(lines)
	lines = append(lines,
		"User-Agent: "+session.imsUserAgent(),
		"Allow: INVITE, ACK, CANCEL, BYE, OPTIONS, MESSAGE, PRACK, UPDATE, INFO",
		"Supported: 100rel, timer, replaces",
		"Session-Expires: 1800;refresher=uac",
		"Min-SE: 90",
		"Accept: application/sdp",
		"Content-Type: application/sdp",
		"Content-Length: "+strconv.Itoa(len(body)), "", "",
	)
	request := append([]byte(strings.Join(lines, "\r\n")), body...)
	responses := make(chan *sipResponse, 8)
	key := sipTransactionKey{callID: callID, cseq: cseq, method: "INVITE"}
	session.transactionsMu.Lock()
	if _, duplicate := session.transactions[key]; duplicate {
		session.transactionsMu.Unlock()
		_ = media.Close()
		return vowifi.Call{}, errors.New("ims: duplicate call transaction")
	}
	session.transactions[key] = responses
	session.transactionsMu.Unlock()
	call := &imsCall{
		public: vowifi.Call{ID: callID, Number: number, Direction: "outgoing", State: "dialing", StartedAt: time.Now().UTC()},
		callID: callID, target: target, inviteTarget: target, from: from, to: to, branch: branch, cseq: cseq, responses: responses,
		routes: routes, media: media, pracked: make(map[string]bool),
	}
	session.callMu.Lock()
	session.calls[callID] = call
	session.callMu.Unlock()
	if session.provider != nil && session.provider.config.Logger != nil {
		session.provider.config.Logger.Info("IMS call started",
			"category", "call",
			"device_id", session.request.DeviceID,
			"direction", "outgoing",
			"identity_source", identitySource,
			"target_scheme", strings.ToLower(strings.TrimSuffix(strings.SplitN(target, ":", 2)[0], ":")),
		)
	}
	session.writeMu.Lock()
	_, err = session.conn.Write(request)
	session.writeMu.Unlock()
	if err != nil {
		_ = media.Close()
		session.transactionsMu.Lock()
		delete(session.transactions, key)
		session.transactionsMu.Unlock()
		session.callMu.Lock()
		delete(session.calls, callID)
		session.callMu.Unlock()
		return vowifi.Call{}, fmt.Errorf("ims: send SIP INVITE: %w", err)
	}
	go session.watchOutgoingCall(call, key)
	return call.public, nil
}

func (session *Session) watchOutgoingCall(call *imsCall, key sipTransactionKey) {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	defer func() {
		session.transactionsMu.Lock()
		delete(session.transactions, key)
		session.transactionsMu.Unlock()
	}()
	for {
		select {
		case <-session.refreshContext.Done():
			return
		case <-timer.C:
			if session.callWasTerminated(call.callID) {
				session.finishCall(call.callID, "ended", 0, "")
				return
			}
			session.finishCall(call.callID, "failed", 0, "SIP INVITE transaction timed out")
			return
		case response := <-call.responses:
			if response == nil {
				continue
			}
			diagnostic := callResponseDiagnostic(response)
			session.logCallResponse(response, diagnostic)
			if response.StatusCode < 200 {
				session.setCallDiagnostic(call.callID, response.StatusCode, diagnostic)
				session.updateCallDialogFromResponse(call, response)
				if len(response.Body) > 0 {
					if mediaErr := call.media.configureRemote(response.Body); mediaErr == nil {
						session.ensureCallMediaRoute(call)
						session.setCallMediaReady(call.callID)
						session.setCallState(call.callID, "early_media")
					}
				} else if response.StatusCode >= 180 {
					session.setCallState(call.callID, "ringing")
				}
				if reliableProvisional(response) {
					go session.sendPRACK(call, response)
				}
				continue
			}
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				session.updateCallDialogFromResponse(call, response)
				var mediaErr error
				if len(response.Body) > 0 {
					mediaErr = call.media.configureRemote(response.Body)
				} else if !call.media.ready() {
					mediaErr = errors.New("ims: remote SDP has no usable audio endpoint")
				}
				_ = session.sendACK(call)
				if mediaErr != nil {
					session.finishCall(call.callID, "failed", response.StatusCode, mediaErr.Error())
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_ = session.sendDialogRequest(ctx, call, "BYE")
					}()
					return
				}
				session.ensureCallMediaRoute(call)
				session.setCallMediaReady(call.callID)
				session.setCallState(call.callID, "active")
				session.startSessionTimer(call, response.value("Session-Expires"))
			} else {
				if ackErr := session.sendRejectedInviteACK(call, response); ackErr != nil && session.provider != nil && session.provider.config.Logger != nil {
					session.provider.config.Logger.Warn("IMS rejected INVITE ACK failed",
						"category", "call",
						"device_id", session.request.DeviceID,
						"carrier_profile", vowifi.ResolveCarrierProfile(session.request.Identity).ID,
						"sip_status", response.StatusCode,
						"error", safeSIPDiagnostic(ackErr.Error()),
					)
				}
				if session.callWasTerminated(call.callID) {
					// CANCEL normally causes the pending INVITE transaction to finish
					// with 487 Request Terminated.  It is the expected response to our
					// local hang-up, not a new network rejection.
					session.finishCall(call.callID, "ended", response.StatusCode, diagnostic)
				} else {
					session.finishCall(call.callID, "failed", response.StatusCode, diagnostic)
				}
			}
			return
		}
	}
}

func (session *Session) AnswerCall(ctx context.Context, id string) (vowifi.Call, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	session.callMu.Lock()
	call := session.calls[id]
	if call == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallNotFound
	}
	if call.public.Direction != "incoming" || call.public.State != "ringing" || call.invite == nil || call.respond == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallState
	}
	prackWait := call.prackAcked
	session.callMu.Unlock()
	if prackWait != nil {
		select {
		case <-prackWait:
		case <-ctx.Done():
			return vowifi.Call{}, ctx.Err()
		}
	}
	session.callMu.Lock()
	call = session.calls[id]
	if call == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallNotFound
	}
	if call.terminated || call.public.Direction != "incoming" || call.public.State != "ringing" || call.invite == nil || call.respond == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallState
	}
	request, respond := call.invite, call.respond
	session.callMu.Unlock()
	sdpBody := call.media.answerSDP(session.localMediaIP())
	extraHeaders := []string{
		session.dialogContactHeader(),
		"Allow: INVITE, ACK, CANCEL, BYE, PRACK, UPDATE, OPTIONS",
	}
	if pani := session.pAccessNetworkInfo(); pani != "" {
		extraHeaders = append(extraHeaders, "P-Access-Network-Info: "+pani)
	}
	response, err := buildSIPResponseWithBody(
		request,
		200,
		session.fromTag,
		sdpBody,
		extraHeaders...,
	)
	if err != nil {
		return vowifi.Call{}, err
	}
	if err := respond(response); err != nil {
		return vowifi.Call{}, err
	}
	session.setCallState(id, "active")
	session.startSessionTimer(call, request.value("Session-Expires"))
	if call.media.ready() {
		session.ensureCallMediaRoute(call)
		session.setCallMediaReady(id)
	}
	if session.provider != nil && session.provider.config.Logger != nil {
		session.provider.config.Logger.Info("IMS incoming call answered",
			"category", "call",
			"device_id", session.request.DeviceID,
			"call_id", id,
			"codec", call.media.Codec(),
			"media_ready", call.media.ready(),
			"sdp_bytes", len(sdpBody),
			"record_routes", len(request.values("Record-Route")),
		)
	}
	session.callMu.Lock()
	result := call.public
	session.callMu.Unlock()
	return result, nil
}

func (session *Session) HangupCall(ctx context.Context, id string) error {
	session.callMu.Lock()
	call := session.calls[id]
	if call == nil {
		session.callMu.Unlock()
		return ErrCallNotFound
	}
	state := call.public.State
	direction := call.public.Direction
	request, respond := call.invite, call.respond
	call.terminated = true
	session.callMu.Unlock()
	if direction == "incoming" && state == "ringing" && request != nil && respond != nil {
		response, err := buildSIPResponseWithBody(request, 486, session.fromTag, nil)
		if err != nil {
			return err
		}
		if err := respond(response); err != nil {
			return err
		}
		session.finishCall(id, "ended", 0, "")
		return nil
	}
	method := "BYE"
	if direction == "outgoing" && (state == "dialing" || state == "ringing" || state == "early_media") {
		method = "CANCEL"
	}
	err := session.sendDialogRequest(ctx, call, method)
	// A remote endpoint may already have removed the dialog and answer BYE with
	// 481. The local call must still leave the active list after a hang-up.
	session.finishCall(id, "ended", 0, "")
	return err
}

func (session *Session) callWasTerminated(id string) bool {
	session.callMu.Lock()
	defer session.callMu.Unlock()
	call := session.calls[id]
	return call != nil && call.terminated
}

func (session *Session) handleCallRequest(request *sipRequest, respond func([]byte) error) bool {
	switch request.Method {
	case "INVITE":
		callID := strings.TrimSpace(request.value("Call-ID"))
		if callID == "" {
			return true
		}
		session.callMu.Lock()
		existing := session.calls[callID]
		session.callMu.Unlock()
		if existing != nil {
			if existing.public.State == "active" {
				return session.handleDialogOffer(request, respond, existing)
			}
			if existing.public.State == "ringing" {
				session.sendIncoming180(existing, request, respond)
				return true
			}
		}
		number := identityNumber(request.value("From"))
		target := headerURI(request.value("Contact"))
		if target == "" {
			target = request.URI
		}
		media, err := newRTPMedia(session.localMediaIP())
		if err != nil {
			if response, buildErr := buildSIPResponseWithBody(request, 488, session.fromTag, nil); buildErr == nil {
				_ = respond(response)
			}
			return true
		}
		if len(request.Body) > 0 {
			if err := media.configureRemote(request.Body); err != nil {
				_ = media.Close()
				if response, buildErr := buildSIPResponseWithBody(request, 488, session.fromTag, nil); buildErr == nil {
					_ = respond(response)
				}
				return true
			}
		}
		call := &imsCall{
			public: vowifi.Call{ID: callID, Number: number, Direction: "incoming", State: "ringing", StartedAt: time.Now().UTC()},
			callID: callID, target: target, inviteTarget: request.URI, from: request.value("To") + ";tag=" + session.fromTag,
			to: request.value("From"), invite: request, respond: respond, routes: request.values("Record-Route"), media: media,
			pracked: make(map[string]bool),
		}
		session.callMu.Lock()
		session.calls[callID] = call
		session.callMu.Unlock()
		if session.provider != nil && session.provider.config.Logger != nil {
			session.provider.config.Logger.Info("IMS incoming call received",
				"category", "call",
				"device_id", session.request.DeviceID,
				"caller", call.public.Number,
				"call_id", call.public.ID,
				"sdp_bytes", len(request.Body),
				"require", safeSIPDiagnostic(request.value("Require")),
				"supported", safeSIPDiagnostic(request.value("Supported")),
				"record_routes", len(request.values("Record-Route")),
				"codec", media.Codec(),
				"media_ready", media.ready(),
			)
		}
		if session.provider != nil && session.provider.config.OnIncomingCall != nil {
			calledNumber := identityNumber(request.value("To"))
			if calledNumber == "" {
				calledNumber = session.identity.public
			}
			receivedCall := ReceivedCall{
				DeviceID:  session.request.DeviceID,
				IMSI:      session.request.Identity.IMSI,
				CallID:    callID,
				Caller:    number,
				Called:    calledNumber,
				Timestamp: time.Now().UTC(),
			}
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = session.provider.config.OnIncomingCall(ctx, receivedCall)
			}()
		}
		session.sendIncoming180(call, request, respond)
		return true
	case "PRACK":
		response, err := buildSIPResponseWithBody(request, 200, session.fromTag, nil)
		if err == nil {
			_ = respond(response)
		}
		callID := strings.TrimSpace(request.value("Call-ID"))
		rackFields := strings.Fields(request.value("RAck"))
		session.callMu.Lock()
		if call := session.calls[callID]; call != nil && call.pendingRSeq != "" && call.prackAcked != nil && len(rackFields) >= 3 {
			inviteCSeq := ""
			if call.invite != nil {
				inviteCSeq = strings.TrimSpace(call.invite.value("CSeq"))
			}
			rackCSeq := rackFields[1] + " " + rackFields[2]
			if rackFields[0] == call.pendingRSeq && (inviteCSeq == "" || strings.EqualFold(rackCSeq, inviteCSeq)) {
				call.pendingRSeq = ""
				close(call.prackAcked)
				call.prackAcked = nil
			}
		}
		session.callMu.Unlock()
		return true
	case "UPDATE":
		callID := strings.TrimSpace(request.value("Call-ID"))
		session.callMu.Lock()
		call := session.calls[callID]
		session.callMu.Unlock()
		if call == nil {
			return false
		}
		return session.handleDialogOffer(request, respond, call)
	case "ACK":
		callID := strings.TrimSpace(request.value("Call-ID"))
		session.callMu.Lock()
		call := session.calls[callID]
		session.callMu.Unlock()
		if call != nil && call.media != nil && !call.media.ready() && len(request.Body) > 0 {
			if err := call.media.configureRemote(request.Body); err != nil {
				session.finishCall(callID, "failed", 0, err.Error())
			} else {
				session.ensureCallMediaRoute(call)
				session.setCallMediaReady(callID)
			}
		}
		if session.provider != nil && session.provider.config.Logger != nil {
			mediaReady := call != nil && call.media != nil && call.media.ready()
			session.provider.config.Logger.Info("IMS incoming ACK received",
				"category", "call",
				"device_id", session.request.DeviceID,
				"call_id", callID,
				"sdp_bytes", len(request.Body),
				"media_ready", mediaReady,
			)
		}
		return true
	case "CANCEL", "BYE":
		callID := strings.TrimSpace(request.value("Call-ID"))
		session.callMu.Lock()
		call := session.calls[callID]
		session.callMu.Unlock()
		if call == nil {
			return false
		}
		response, err := buildSIPResponseWithBody(request, 200, session.fromTag, nil)
		if err == nil {
			_ = respond(response)
		}
		if request.Method == "CANCEL" {
			if call.invite != nil && call.respond != nil {
				if terminated, buildErr := buildSIPResponseWithBody(call.invite, 487, session.fromTag, nil); buildErr == nil {
					_ = call.respond(terminated)
				}
			}
		}
		session.finishCall(callID, "ended", 0, "")
		return true
	default:
		return false
	}
}

func (session *Session) sendACK(call *imsCall) error {
	request := session.buildDialogRequest(call, "ACK", call.cseq)
	session.writeMu.Lock()
	_, err := session.conn.Write(request)
	session.writeMu.Unlock()
	return err
}

// sendRejectedInviteACK acknowledges a non-2xx final response using the
// original INVITE transaction branch and request URI. Unlike a 2xx ACK this is
// part of the INVITE transaction; sending a dialog-style ACK with a new branch
// leaves the P-CSCF retransmitting the rejection and leaking transaction state.
func (session *Session) sendRejectedInviteACK(call *imsCall, response *sipResponse) error {
	if call == nil || response == nil || response.StatusCode < 300 {
		return nil
	}
	if session == nil || session.conn == nil {
		return errors.New("ims: SIP connection unavailable for rejected INVITE ACK")
	}
	target := call.inviteTarget
	if target == "" {
		target = call.target
	}
	to := strings.TrimSpace(response.value("To"))
	if to == "" {
		to = call.to
	}
	lines := []string{
		"ACK " + target + " SIP/2.0",
		fmt.Sprintf("Via: SIP/2.0/%s %s;branch=z9hG4bK%s;rport", strings.ToUpper(session.transport), session.conn.LocalAddr().String(), call.branch),
		"Max-Forwards: 70",
	}
	session.mu.Lock()
	securityHeaders := runtimeSecurityHeaders(session.securityActive, session.securityAgreement.verifyValue)
	session.mu.Unlock()
	lines = append(lines, securityHeaders...)
	for _, route := range call.routes {
		lines = append(lines, "Route: "+route)
	}
	lines = append(lines,
		"From: "+call.from,
		"To: "+to,
		"Call-ID: "+call.callID,
		fmt.Sprintf("CSeq: %d ACK", call.cseq),
	)
	lines = session.appendPAccessNetworkInfoHeader(lines)
	lines = append(lines,
		"User-Agent: "+session.imsUserAgent(),
		"Content-Length: 0", "", "",
	)
	session.writeMu.Lock()
	_, err := session.conn.Write([]byte(strings.Join(lines, "\r\n")))
	session.writeMu.Unlock()
	return err
}

func reliableProvisional(response *sipResponse) bool {
	if response == nil || strings.TrimSpace(response.value("RSeq")) == "" {
		return false
	}
	for _, token := range strings.Split(strings.ToLower(response.value("Require")), ",") {
		if strings.TrimSpace(token) == "100rel" {
			return true
		}
	}
	return false
}

func (session *Session) updateCallDialogFromResponse(call *imsCall, response *sipResponse) {
	if call == nil || response == nil {
		return
	}
	session.callMu.Lock()
	defer session.callMu.Unlock()
	call.to = response.value("To")
	call.remoteTag = headerParameter(call.to, "tag")
	if contact := headerURI(response.value("Contact")); contact != "" {
		call.target = contact
	}
	if recordRoutes := response.values("Record-Route"); len(recordRoutes) > 0 {
		call.routes = reverseStrings(recordRoutes)
	}
}

func (session *Session) sendPRACK(call *imsCall, response *sipResponse) {
	rseq := strings.TrimSpace(response.value("RSeq"))
	inviteCSeq := strings.TrimSpace(response.value("CSeq"))
	if rseq == "" || inviteCSeq == "" {
		return
	}
	key := rseq + "|" + inviteCSeq
	session.callMu.Lock()
	if call.pracked == nil {
		call.pracked = make(map[string]bool)
	}
	if call.pracked[key] || call.public.EndedAt != nil {
		session.callMu.Unlock()
		return
	}
	call.pracked[key] = true
	target, to, from := call.target, call.to, call.from
	routes := append([]string(nil), call.routes...)
	session.callMu.Unlock()

	session.mu.Lock()
	cseq := session.cseq
	session.cseq++
	session.mu.Unlock()
	branch, _ := randomHex(12)
	lines := []string{
		"PRACK " + target + " SIP/2.0",
		fmt.Sprintf("Via: SIP/2.0/%s %s;branch=z9hG4bK%s;rport", strings.ToUpper(session.transport), session.conn.LocalAddr().String(), branch),
		"Max-Forwards: 70",
	}
	session.mu.Lock()
	securityHeaders := runtimeSecurityHeaders(session.securityActive, session.securityAgreement.verifyValue)
	session.mu.Unlock()
	lines = append(lines, securityHeaders...)
	for _, route := range routes {
		lines = append(lines, "Route: "+route)
	}
	lines = append(lines,
		"From: "+from, "To: "+to, "Call-ID: "+call.callID,
		fmt.Sprintf("CSeq: %d PRACK", cseq), "RAck: "+rseq+" "+inviteCSeq,
	)
	lines = session.appendPAccessNetworkInfoHeader(lines)
	lines = append(lines,
		"User-Agent: "+session.imsUserAgent(),
		"Content-Length: 0", "", "",
	)
	ctx, cancel := context.WithTimeout(session.refreshContext, 10*time.Second)
	defer cancel()
	result, err := session.exchangeRuntime(ctx, []byte(strings.Join(lines, "\r\n")), sipTransactionKey{callID: call.callID, cseq: cseq, method: "PRACK"})
	if err != nil || result.StatusCode < 200 || result.StatusCode >= 300 {
		reason := "reliable provisional response could not be acknowledged"
		if err != nil {
			reason = err.Error()
		}
		session.finishCall(call.callID, "failed", 0, reason)
	}
}

func (session *Session) handleDialogOffer(request *sipRequest, respond func([]byte) error, call *imsCall) bool {
	var body []byte
	if len(request.Body) > 0 {
		if err := call.media.configureRemote(request.Body); err != nil {
			if response, buildErr := buildSIPResponseWithBody(request, 488, session.fromTag, nil); buildErr == nil {
				_ = respond(response)
			}
			return true
		}
		body = call.media.answerSDP(session.localMediaIP())
		session.ensureCallMediaRoute(call)
		session.setCallMediaReady(call.callID)
	}
	extraHeaders := []string(nil)
	if request.Method == "INVITE" {
		extraHeaders = append(extraHeaders, session.dialogContactHeader())
	}
	response, err := buildSIPResponseWithBody(request, 200, session.fromTag, body, extraHeaders...)
	if err == nil {
		_ = respond(response)
		session.startSessionTimer(call, request.value("Session-Expires"))
	}
	return true
}

func (session *Session) startSessionTimer(call *imsCall, header string) {
	value := strings.TrimSpace(strings.Split(header, ";")[0])
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < 90 || seconds > 86400 || call == nil {
		return
	}
	ctx, cancel := context.WithCancel(session.refreshContext)
	session.callMu.Lock()
	if call.sessionCancel != nil {
		call.sessionCancel()
	}
	call.sessionExpires = seconds
	call.sessionCancel = cancel
	session.callMu.Unlock()
	go func() {
		interval := time.Duration(seconds) * time.Second / 2
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				refreshContext, cancelRefresh := context.WithTimeout(ctx, 15*time.Second)
				refreshErr := session.sendDialogRequest(refreshContext, call, "UPDATE")
				cancelRefresh()
				if refreshErr != nil {
					session.finishCall(call.callID, "failed", 0, "SIP session refresh failed")
					return
				}
				timer.Reset(interval)
			}
		}
	}()
}

func (session *Session) sendDialogRequest(ctx context.Context, call *imsCall, method string) error {
	cseq := call.cseq
	if method == "BYE" || method == "UPDATE" {
		session.mu.Lock()
		cseq = session.cseq
		session.cseq++
		session.mu.Unlock()
	}
	request := session.buildDialogRequest(call, method, cseq)
	if method == "ACK" {
		session.writeMu.Lock()
		_, err := session.conn.Write(request)
		session.writeMu.Unlock()
		return err
	}
	response, err := session.exchangeRuntime(ctx, request, sipTransactionKey{callID: call.callID, cseq: cseq, method: method})
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("ims: SIP %s rejected with %d", method, response.StatusCode)
	}
	return nil
}

func (session *Session) buildDialogRequest(call *imsCall, method string, cseq uint32) []byte {
	branch, _ := randomHex(12)
	if method == "CANCEL" {
		branch = call.branch
	}
	target := call.target
	if method == "CANCEL" && call.inviteTarget != "" {
		target = call.inviteTarget
	}
	to := call.to
	if to == "" {
		to = "<" + call.target + ">"
	}
	lines := []string{
		method + " " + target + " SIP/2.0",
		fmt.Sprintf("Via: SIP/2.0/%s %s;branch=z9hG4bK%s;rport", strings.ToUpper(session.transport), session.conn.LocalAddr().String(), branch),
		"Max-Forwards: 70",
	}
	session.mu.Lock()
	securityHeaders := runtimeSecurityHeaders(session.securityActive, session.securityAgreement.verifyValue)
	session.mu.Unlock()
	lines = append(lines, securityHeaders...)
	for _, route := range call.routes {
		lines = append(lines, "Route: "+route)
	}
	lines = append(lines,
		"From: "+call.from,
		"To: "+to,
		"Call-ID: "+call.callID,
		fmt.Sprintf("CSeq: %d %s", cseq, method),
		"Supported: 100rel, timer",
		"User-Agent: "+session.imsUserAgent(),
	)
	if method != "CANCEL" {
		lines = session.appendPAccessNetworkInfoHeader(lines)
	}
	if method == "UPDATE" {
		lines = append(lines, session.dialogContactHeader())
	}
	lines = append(lines, "Content-Length: 0", "", "")
	if method == "UPDATE" && call.sessionExpires > 0 {
		lines = append(lines[:len(lines)-3], fmt.Sprintf("Session-Expires: %d;refresher=uac", call.sessionExpires), "Content-Length: 0", "", "")
	}
	return []byte(strings.Join(lines, "\r\n"))
}

func (session *Session) localMediaIP() net.IP {
	var localAddress net.Addr
	if session.conn != nil {
		localAddress = session.conn.LocalAddr()
	}
	return addressIP(localAddress)
}

func (session *Session) sendIncoming180(call *imsCall, request *sipRequest, respond func([]byte) error) {
	if request == nil || respond == nil {
		return
	}
	extraHeaders := []string{
		session.dialogContactHeader(),
		"Allow: INVITE, ACK, CANCEL, BYE, PRACK, UPDATE, OPTIONS",
	}
	if pani := session.pAccessNetworkInfo(); pani != "" {
		extraHeaders = append(extraHeaders, "P-Access-Network-Info: "+pani)
	}
	var body []byte
	if strings.Contains(strings.ToLower(request.value("Require")), "100rel") {
		extraHeaders = append(extraHeaders, "Require: 100rel", "RSeq: 1")
		if call != nil && call.media != nil && len(request.Body) > 0 {
			body = call.media.answerSDP(session.localMediaIP())
			session.callMu.Lock()
			if call.pendingRSeq == "" && call.prackAcked == nil {
				call.pendingRSeq = "1"
				call.prackAcked = make(chan struct{})
			}
			session.callMu.Unlock()
		}
	}
	response, err := buildSIPResponseWithBody(request, 180, session.fromTag, body, extraHeaders...)
	if err == nil {
		_ = respond(response)
	}
}

func buildSIPResponseWithBody(request *sipRequest, status int, tag string, body []byte, extraHeaders ...string) ([]byte, error) {
	reasons := map[int]string{180: "Ringing", 200: "OK", 486: "Busy Here", 487: "Request Terminated", 488: "Not Acceptable Here"}
	reason := reasons[status]
	if reason == "" {
		return nil, errors.New("ims: unsupported call response status")
	}
	via := request.values("Via")
	from, to := request.value("From"), request.value("To")
	callID, cseq := request.value("Call-ID"), request.value("CSeq")
	if len(via) == 0 || from == "" || to == "" || callID == "" || cseq == "" {
		return nil, errors.New("ims: call request omitted a mandatory response header")
	}
	if !strings.Contains(strings.ToLower(to), ";tag=") {
		to += ";tag=" + tag
	}
	lines := []string{fmt.Sprintf("SIP/2.0 %d %s", status, reason)}
	for _, value := range via {
		lines = append(lines, "Via: "+value)
	}
	lines = append(lines, "From: "+from, "To: "+to, "Call-ID: "+callID, "CSeq: "+cseq)
	if request.Method == "INVITE" && status >= 101 && status < 300 {
		for _, rr := range request.values("Record-Route") {
			lines = append(lines, "Record-Route: "+rr)
		}
	}
	for _, header := range extraHeaders {
		if strings.TrimSpace(header) != "" {
			lines = append(lines, header)
		}
	}
	if value := strings.TrimSpace(request.value("Session-Expires")); value != "" && status >= 200 && status < 300 && (request.Method == "INVITE" || request.Method == "UPDATE") {
		lines = append(lines, "Supported: timer", "Session-Expires: "+value)
	}
	if len(body) > 0 {
		lines = append(lines, "Content-Type: application/sdp")
	}
	lines = append(lines, "Content-Length: "+strconv.Itoa(len(body)), "", "")
	return append([]byte(strings.Join(lines, "\r\n")), body...), nil
}

func (session *Session) dialogContactHeader() string {
	if session == nil || session.conn == nil || strings.TrimSpace(session.identity.user) == "" {
		return ""
	}
	if session.imsRegisterOptions().ContactFormat == vowifi.IMSContactFormatGSMA {
		contact := "Contact: <sip:" + session.contactAddress() + `>;+g.3gpp.icsi-ref="` + mmtelFeatureTag + `"`
		if strings.TrimSpace(session.instanceID) != "" {
			contact += `;+sip.instance="<` + session.instanceID + `>"`
		}
		return contact
	}
	contact := "Contact: <sip:" + session.identity.user + "@" + session.contactAddress() + ";transport=" + session.transport + ">"
	if strings.TrimSpace(session.instanceID) != "" {
		contact += `;+sip.instance="<` + session.instanceID + `>"`
	}
	return contact + `;audio;+g.3gpp.icsi-ref="` + mmtelFeatureTag + `"`
}

func callTargetURI(number, domain string, profile vowifi.CarrierProfile) string {
	domain = strings.TrimSpace(domain)
	if profile.IMSDialURIScheme == "sip" {
		target := "sip:" + number + "@" + domain
		if profile.IMSUserEqPhone {
			target += ";user=phone"
		}
		return target
	}
	if strings.HasPrefix(number, "+") {
		return "tel:" + number
	}
	return "tel:" + number + ";phone-context=" + domain
}

// callOriginatingIdentitiesLocked selects only a number that IMS explicitly
// associated with this registration. 3GPP originating sessions use that
// public identity in both From and P-Preferred-Identity; some TAS deployments
// accept an IMSI IMPU at the P-CSCF and then terminate the session immediately.
// The fallback deliberately remains the registered IMPU and never derives a
// telephone number from IMSI digits.
func (session *Session) callOriginatingIdentitiesLocked(profile vowifi.CarrierProfile) (from, preferred, source string) {
	if number, numberSource, ok := vowifi.ExtractAssociatedMSISDN(session.evidence); ok {
		from = "sip:" + number + "@" + session.identity.domain
		if profile.IMSUserEqPhone {
			from += ";user=phone"
		}
		return from, "tel:" + number, numberSource
	}
	return session.identity.public, session.identity.public, "registered_impu"
}

func (session *Session) pAccessNetworkInfo() string {
	if session == nil {
		return ""
	}
	if session.paniResolved {
		return session.pani
	}
	return resolveSessionPAccessNetworkInfo(session.request.Identity, session.imsLogger())
}

func (session *Session) appendPAccessNetworkInfoHeader(lines []string) []string {
	if pani := session.pAccessNetworkInfo(); pani != "" {
		return append(lines, "P-Access-Network-Info: "+pani)
	}
	return lines
}

func callResponseDiagnostic(response *sipResponse) string {
	if response == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	if reason := safeSIPDiagnostic(response.Reason); reason != "" {
		parts = append(parts, reason)
	}
	for _, name := range []string{"Reason", "Warning"} {
		for _, value := range response.values(name) {
			if value = safeSIPDiagnostic(value); value != "" {
				parts = append(parts, name+": "+value)
			}
		}
	}
	return safeSIPDiagnostic(strings.Join(parts, "; "))
}

func (session *Session) logCallResponse(response *sipResponse, diagnostic string) {
	if session == nil || session.provider == nil || session.provider.config.Logger == nil || response == nil {
		return
	}
	session.provider.config.Logger.Info("IMS call response",
		"category", "call",
		"device_id", session.request.DeviceID,
		"carrier_profile", vowifi.ResolveCarrierProfile(session.request.Identity).ID,
		"sip_status", response.StatusCode,
		"diagnostic", diagnostic,
		"content_type", safeSIPDiagnostic(response.value("Content-Type")),
		"body_bytes", len(response.Body),
	)
}

func (session *Session) setCallState(id, state string) {
	session.callMu.Lock()
	if call := session.calls[id]; call != nil {
		call.public.State = state
		if state == "active" && call.public.AnsweredAt == nil {
			now := time.Now().UTC()
			call.public.AnsweredAt = &now
		}
		if state != "ended" && state != "failed" {
			call.public.EndedAt = nil
		}
	}
	session.callMu.Unlock()
}

func (session *Session) setCallDiagnostic(id string, code int, reason string) {
	session.callMu.Lock()
	if call := session.calls[id]; call != nil {
		call.public.SIPCode = code
		call.public.Reason = safeSIPDiagnostic(reason)
	}
	session.callMu.Unlock()
}

func (session *Session) ensureCallMediaRoute(call *imsCall) {
	if call == nil || call.media == nil {
		return
	}
	remoteIP := call.media.remoteIP()
	if remoteIP == nil {
		return
	}
	if router, ok := session.request.Tunnel.(vowifi.TunnelPeerRouter); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cleanup, err := router.AllowMediaPeer(ctx, remoteIP)
		if err != nil {
			if session.provider != nil && session.provider.config.Logger != nil {
				session.provider.config.Logger.Warn("IMS call media route failed",
					"category", "call",
					"device_id", session.request.DeviceID,
					"media_ip", remoteIP.String(),
					"codec", call.media.Codec(),
					"error", err,
				)
			}
		} else {
			session.callMu.Lock()
			if call.public.EndedAt != nil {
				session.callMu.Unlock()
				cleanup()
				return
			}
			prev := call.mediaRouteCleanup
			call.mediaRouteCleanup = cleanup
			session.callMu.Unlock()
			if prev != nil {
				prev()
			}
			if session.provider != nil && session.provider.config.Logger != nil {
				session.provider.config.Logger.Info("IMS call media ready",
					"category", "call",
					"device_id", session.request.DeviceID,
					"media_ip", remoteIP.String(),
					"codec", call.media.Codec(),
				)
			}
		}
	}
	call.media.ensureKeepalive()
}

func (session *Session) setCallMediaReady(id string) {
	session.callMu.Lock()
	if call := session.calls[id]; call != nil && call.media != nil {
		call.public.MediaReady = call.media.ready()
		call.public.Codec = call.media.Codec()
	}
	session.callMu.Unlock()
}

func (session *Session) CallMedia(_ context.Context, id string) (vowifi.CallMedia, error) {
	session.callMu.Lock()
	defer session.callMu.Unlock()
	call := session.calls[id]
	if call == nil {
		return nil, ErrCallNotFound
	}
	if call.terminated || call.media == nil || !call.media.ready() {
		return nil, ErrCallState
	}
	return call.media, nil
}

func (session *Session) SendDTMF(ctx context.Context, id, digits string) error {
	digits = strings.TrimSpace(digits)
	if digits == "" || len(digits) > 32 {
		return errors.New("ims: DTMF digits must contain 1 to 32 characters")
	}
	for _, digit := range digits {
		if _, ok := dtmfEventCode(digit); !ok {
			return fmt.Errorf("ims: unsupported DTMF digit %q", digit)
		}
	}
	session.callMu.Lock()
	call := session.calls[strings.TrimSpace(id)]
	if call == nil {
		session.callMu.Unlock()
		return ErrCallNotFound
	}
	if call.public.State != "active" || call.media == nil || !call.media.ready() {
		session.callMu.Unlock()
		return ErrCallState
	}
	media := call.media
	session.callMu.Unlock()

	for index, digit := range digits {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := media.SendDTMF(digit); err != nil {
			return err
		}
		if index+1 < len(digits) {
			timer := time.NewTimer(60 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

func (session *Session) finishCall(id, state string, code int, reason string) {
	now := time.Now().UTC()
	var media *rtpMedia
	var routeCleanup func()
	session.callMu.Lock()
	if call := session.calls[id]; call != nil {
		media = call.media
		routeCleanup = call.mediaRouteCleanup
		call.mediaRouteCleanup = nil
		if call.prackAcked != nil {
			call.pendingRSeq = ""
			close(call.prackAcked)
			call.prackAcked = nil
		}
		call.public.State = state
		if code != 0 {
			call.public.SIPCode = code
		}
		if reason = safeSIPDiagnostic(reason); reason != "" {
			call.public.Reason = reason
		}
		call.public.EndedAt = &now
		if call.sessionCancel != nil {
			call.sessionCancel()
			call.sessionCancel = nil
		}
	}
	session.callMu.Unlock()
	if media != nil {
		_ = media.Close()
	}
	if routeCleanup != nil {
		routeCleanup()
	}
}

func validCallNumber(value string) bool {
	if len(value) < 2 || len(value) > 32 {
		return false
	}
	for index, character := range value {
		if character >= '0' && character <= '9' || index == 0 && character == '+' || character == '*' || character == '#' {
			continue
		}
		return false
	}
	return true
}

func identityNumber(value string) string {
	value = strings.TrimSpace(value)
	if start := strings.Index(value, "<"); start >= 0 {
		if end := strings.Index(value[start:], ">"); end > 0 {
			value = value[start+1 : start+end]
		}
	}
	value = strings.TrimPrefix(value, "sip:")
	value = strings.TrimPrefix(value, "tel:")
	if at := strings.Index(value, "@"); at >= 0 {
		value = value[:at]
	}
	return strings.TrimSpace(value)
}

func headerParameter(value, name string) string {
	needle := ";" + strings.ToLower(name) + "="
	lower := strings.ToLower(value)
	index := strings.Index(lower, needle)
	if index < 0 {
		return ""
	}
	value = value[index+len(needle):]
	if end := strings.IndexAny(value, ";,> \t"); end >= 0 {
		value = value[:end]
	}
	return strings.Trim(value, `"`)
}

func headerURI(value string) string {
	value = strings.TrimSpace(value)
	if start := strings.Index(value, "<"); start >= 0 {
		if end := strings.Index(value[start+1:], ">"); end >= 0 {
			return strings.TrimSpace(value[start+1 : start+1+end])
		}
	}
	if end := strings.Index(value, ";"); end >= 0 {
		value = value[:end]
	}
	if strings.HasPrefix(strings.ToLower(value), "sip:") || strings.HasPrefix(strings.ToLower(value), "tel:") {
		return strings.TrimSpace(value)
	}
	return ""
}

func reverseStrings(values []string) []string {
	result := append([]string(nil), values...)
	for left, right := 0, len(result)-1; left < right; left, right = left+1, right-1 {
		result[left], result[right] = result[right], result[left]
	}
	return result
}

var _ vowifi.CallController = (*Session)(nil)
var _ vowifi.CallMediaController = (*Session)(nil)
