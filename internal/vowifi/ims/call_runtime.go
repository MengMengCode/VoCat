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

const terminalCallRetention = 64 * time.Second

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
	invite         *sipRequest
	respond        func([]byte) error
	routes         []string
	media          *rtpMedia
	incoming       *incomingInvite
	sessionExpires int
	sessionCancel  context.CancelFunc
}

func (session *Session) pruneEndedCallsLocked(now time.Time) {
	for id, call := range session.calls {
		if call.public.EndedAt != nil && now.Sub(*call.public.EndedAt) > terminalCallRetention {
			delete(session.calls, id)
		}
	}
}

func (session *Session) Calls() []vowifi.Call {
	session.callMu.Lock()
	defer session.callMu.Unlock()
	session.pruneEndedCallsLocked(time.Now())
	calls := make([]vowifi.Call, 0, len(session.calls))
	for _, call := range session.calls {
		calls = append(calls, call.public)
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].StartedAt.Before(calls[j].StartedAt) })
	return calls
}

func (session *Session) DialCall(context.Context, string) (vowifi.Call, error) {
	return vowifi.Call{}, vowifi.ErrOutboundVoiceDisabled
}

func (session *Session) AnswerCall(_ context.Context, id string) (vowifi.Call, error) {
	session.callMu.Lock()
	call := session.calls[id]
	if call == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallNotFound
	}
	if call.incoming == nil {
		session.callMu.Unlock()
		return vowifi.Call{}, ErrCallState
	}
	session.callMu.Unlock()
	call.incoming.mu.Lock()
	defer call.incoming.mu.Unlock()
	if err := session.answerIncomingCall(call, nil); err != nil {
		return vowifi.Call{}, err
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
	session.callMu.Unlock()
	return session.hangupIncomingCall(ctx, call)
}

func (session *Session) handleCallRequest(request *sipRequest, respond func([]byte) error) bool {
	if request.Method == "INVITE" {
		return session.receiveCallInvite(request, respond)
	}
	session.callMu.Lock()
	call := session.calls[strings.TrimSpace(request.value("Call-ID"))]
	session.callMu.Unlock()
	if call != nil {
		return session.handleIncomingDialogRequest(request, respond, call)
	}
	switch request.Method {
	case "ACK":
		return true
	case "BYE", "CANCEL", "PRACK", "UPDATE":
		replyToCallRequest(request, respond, session.fromTag, 481)
		return true
	default:
		return false
	}
}

// handleDialogOffer handles a re-INVITE or UPDATE in an established dialog.
func (session *Session) handleDialogOffer(request *sipRequest, respond func([]byte) error, call *imsCall) bool {
	// A re-INVITE with no offer requires a new exchange in its 2xx/ACK.
	// Keep the current media intact instead of accepting it with no SDP.
	if request.Method == "INVITE" && len(request.Body) == 0 {
		replyToCallRequest(request, respond, call.incoming.localTag, 488)
		return true
	}
	var body []byte
	recording := call.incoming.record
	if len(request.Body) > 0 {
		var err error
		if recording {
			if !supportsIncomingRecordingSDP(request) {
				err = errIncomingMediaUnsupported
			} else {
				err = call.media.configureRecordingRemote(request.Body, call.media.recording)
			}
		} else {
			err = call.media.configureRemote(request.Body)
		}
		if err != nil {
			if response, buildErr := buildSIPResponseWithBody(request, 488, call.incoming.localTag, nil); buildErr == nil {
				_ = respond(response)
			}
			return true
		}
		body = call.media.answerSDPDirection(session.localMediaIP(), recording)
		session.setCallMediaReady(call.callID)
	}
	extraHeaders := []string(nil)
	if request.Method == "INVITE" {
		extraHeaders = append(extraHeaders, session.dialogContactHeader())
	}
	response, err := buildSIPResponseWithBody(request, 200, call.incoming.localTag, body, extraHeaders...)
	if err == nil && respond(response) == nil {
		session.startSessionTimer(call, request.value("Session-Expires"))
	}
	return true
}

// On a received request we are the UAS. RFC 4028 §9 requires honoring
// the caller's choice of refresher. Volunteer locally when it is absent.
func incomingSessionTimer(header string) (seconds int, peerRefreshes bool) {
	fields := strings.Split(header, ";")
	seconds, err := strconv.Atoi(strings.TrimSpace(fields[0]))
	if err != nil || seconds < 90 || seconds > 86400 {
		return 0, false
	}
	for _, field := range fields[1:] {
		key, value, ok := strings.Cut(field, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "refresher") {
			return seconds, strings.EqualFold(strings.TrimSpace(value), "uac")
		}
	}
	return seconds, false
}

func (session *Session) startSessionTimer(call *imsCall, header string) {
	seconds, peerRefreshes := incomingSessionTimer(header)
	if seconds == 0 || call == nil {
		return
	}
	ctx, cancel := context.WithCancel(session.incomingContext())
	session.callMu.Lock()
	if call.public.EndedAt != nil {
		session.callMu.Unlock()
		cancel()
		return
	}
	if call.sessionCancel != nil {
		call.sessionCancel()
	}
	call.sessionExpires = seconds
	call.sessionCancel = cancel
	session.callMu.Unlock()
	go func() {
		interval := time.Duration(seconds) * time.Second
		if !peerRefreshes {
			interval /= 2
		}
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if peerRefreshes {
					session.failSessionTimer(ctx, call, "SIP session expired without a peer refresh")
					return
				}
				refreshContext, cancelRefresh := context.WithTimeout(ctx, 15*time.Second)
				refreshErr := session.sendDialogRequest(refreshContext, call, "UPDATE")
				cancelRefresh()
				if refreshErr != nil {
					session.failSessionTimer(ctx, call, "SIP session refresh failed")
					return
				}
				timer.Reset(interval)
			}
		}
	}()
}

func (session *Session) failSessionTimer(ctx context.Context, call *imsCall, reason string) {
	call.incoming.mu.Lock()
	defer call.incoming.mu.Unlock()
	// An overlapping UPDATE can replace the timer while a refresh is in flight.
	if ctx.Err() != nil || session.incomingEnded(call) {
		return
	}
	session.finishCall(call.callID, "failed", 0, reason)
	go session.endUnusableDialog(call)
}

func (session *Session) sendDialogRequest(ctx context.Context, call *imsCall, method string) error {
	session.mu.Lock()
	cseq := session.cseq
	session.cseq++
	session.mu.Unlock()
	request := session.buildDialogRequest(call, method, cseq)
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
	session.callMu.Lock()
	target := call.target
	to := call.to
	if to == "" {
		to = "<" + call.target + ">"
	}
	routes := append([]string(nil), call.routes...)
	from, expires := call.from, call.sessionExpires
	session.callMu.Unlock()
	lines := []string{
		method + " " + target + " SIP/2.0",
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
		"From: "+from,
		"To: "+to,
		"Call-ID: "+call.callID,
		fmt.Sprintf("CSeq: %d %s", cseq, method),
		"Supported: 100rel, timer",
		"User-Agent: "+session.imsUserAgent(),
	)
	lines = session.appendPAccessNetworkInfoHeader(lines)
	if method == "UPDATE" {
		lines = append(lines, session.dialogContactHeader())
	}
	lines = append(lines, "Content-Length: 0", "", "")
	if method == "UPDATE" && expires > 0 {
		lines = append(lines[:len(lines)-3], fmt.Sprintf("Session-Expires: %d;refresher=uac", expires), "Content-Length: 0", "", "")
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

func buildSIPResponseWithBody(request *sipRequest, status int, tag string, body []byte, extraHeaders ...string) ([]byte, error) {
	reasons := map[int]string{
		180: "Ringing", 200: "OK", 481: "Call/Transaction Does Not Exist", 482: "Loop Detected",
		486: "Busy Here", 487: "Request Terminated", 488: "Not Acceptable Here", 491: "Request Pending",
		500: "Server Internal Error", 504: "Server Time-out",
	}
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
	if headerParameter(to, "tag") == "" {
		to += ";tag=" + tag
	}
	lines := []string{fmt.Sprintf("SIP/2.0 %d %s", status, reason)}
	for _, value := range via {
		lines = append(lines, "Via: "+value)
	}
	lines = append(lines, "From: "+from, "To: "+to, "Call-ID: "+callID, "CSeq: "+cseq)
	for _, header := range extraHeaders {
		if strings.TrimSpace(header) != "" {
			lines = append(lines, header)
		}
	}
	if seconds, peer := incomingSessionTimer(request.value("Session-Expires")); seconds != 0 && status == 200 && (request.Method == "INVITE" || request.Method == "UPDATE") {
		role := "uas"
		if peer {
			role = "uac"
		}
		lines = append(lines, "Supported: timer", fmt.Sprintf("Session-Expires: %d;refresher=%s", seconds, role))
		requireTimer := peer
		for _, field := range request.values("Supported") {
			for _, token := range strings.Split(field, ",") {
				requireTimer = requireTimer || strings.EqualFold(strings.TrimSpace(token), "timer")
			}
		}
		if requireTimer {
			lines = append(lines, "Require: timer")
		}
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
	if call.public.State != "active" || call.media == nil || !call.media.ready() {
		return nil, ErrCallState
	}
	return call.media, nil
}

func (session *Session) finishCall(id, state string, code int, reason string) {
	now := time.Now().UTC()
	var media *rtpMedia
	session.callMu.Lock()
	if call := session.calls[id]; call != nil {
		media = call.media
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
	// Via can carry several hops. The branch belongs to the first one.
	first := splitHeaderValue(value, ',')[0]
	for _, parameter := range splitHeaderValue(first, ';')[1:] {
		key, token, ok := strings.Cut(parameter, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), name) {
			token = strings.TrimSpace(token)
			// The dialog tag and transaction branch are unquoted tokens.
			if !strings.ContainsAny(token, "\r\n\t \"<>") {
				return token
			}
			return ""
		}
	}
	return ""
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
