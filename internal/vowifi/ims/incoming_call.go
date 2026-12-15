package ims

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"vocat/internal/vowifi"
)

type IncomingCallAction uint8

const (
	IncomingCallIgnore IncomingCallAction = iota
	IncomingCallReject
	IncomingCallAnswerAndRecord
)

type IncomingCallStatus string

const (
	IncomingCallRejected    IncomingCallStatus = "rejected"
	IncomingCallRecorded    IncomingCallStatus = "recorded"
	IncomingCallUnsupported IncomingCallStatus = "unsupported"
	IncomingCallCanceled    IncomingCallStatus = "canceled"
	IncomingCallFailed      IncomingCallStatus = "failed"
)

type IncomingCallDecision struct {
	Action IncomingCallAction
	Finish func(context.Context, IncomingCallResult)
}

type IncomingCallResult struct {
	Status IncomingCallStatus
	Audio  []byte // WAV, AMR, or AMR-WB, identified by its file header
}

const (
	incomingRingTimeout = 3 * time.Minute
	inviteACKTimeout    = 32 * time.Second
)

// incomingInvite serializes signaling for one UAS transaction. Calls() and
// ordinary call state remain protected separately by Session.callMu.
type incomingInvite struct {
	mu       sync.Mutex
	number   uint32
	via      string
	branch   string
	localTag string
	peerTag  string
	response []byte
	final    int
	acked    bool
	ackDone  chan struct{}
	ringDone chan struct{}
	rseq     uint32
	prack    *sipRequest
	bye      *sipRequest
	record   bool

	lastOffer    *sipRequest
	lastOfferACK []byte
}

func (session *Session) receiveCallInvite(request *sipRequest, respond func([]byte) error) bool {
	callID := strings.TrimSpace(request.value("Call-ID"))
	cseq, method, err := cseqNumber(request.value("CSeq"))
	via, branch := inviteVia(request)
	peerTag := headerParameter(request.value("From"), "tag")
	if callID == "" || err != nil || method != "INVITE" || via == "" || branch == "" || peerTag == "" || request.value("To") == "" {
		session.imsLogger().Warn("IMS INVITE missing transaction fields", "category", "call", "device_id", session.request.DeviceID,
			"call_id_present", callID != "", "valid_cseq", err == nil && method == "INVITE",
			"via_present", via != "", "branch_present", branch != "", "from_tag_present", peerTag != "",
			"to_present", request.value("To") != "")
		return true
	}
	toTag := headerParameter(request.value("To"), "tag")
	session.callMu.Lock()
	// Headless voicemail users may never query Calls(). Reap old dialogs
	// on subsequent INVITEs too, even when the peer always uses new IDs.
	session.pruneEndedCallsLocked(time.Now())
	existing := session.calls[callID]
	if existing != nil {
		session.callMu.Unlock()
		incoming := existing.incoming
		incoming.mu.Lock()
		defer incoming.mu.Unlock()
		switch {
		case incoming.matchesTransaction(request, cseq) && request.URI == existing.invite.URI &&
			request.value("To") == existing.invite.value("To"):
			_ = respond(incoming.response)
		case toTag == "" && peerTag == incoming.peerTag:
			replyToCallRequest(request, respond, session.fromTag, 482)
		case !session.matchesIncomingDialog(request, incoming):
			replyToCallRequest(request, respond, session.fromTag, 481)
		default:
			session.handleIncomingDialogOffer(request, respond, existing)
		}
		return true
	}
	if toTag != "" {
		session.callMu.Unlock()
		session.imsLogger().Warn("IMS re-INVITE without a matching dialog", "category", "call", "device_id", session.request.DeviceID)
		replyToCallRequest(request, respond, session.fromTag, 481)
		return true
	}

	localTag, err := randomHex(8)
	if err != nil {
		session.callMu.Unlock()
		return true
	}
	routes := request.values("Record-Route")
	headers := session.incomingDialogHeaders(routes)
	var rseq uint32
	for _, field := range request.values("Require") {
		for _, token := range strings.Split(field, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "100rel") {
				rseq = 1 + rand.Uint32N((1<<31)-1)
			}
		}
	}
	var earlyMedia *rtpMedia
	var offer []byte
	status := 180
	if rseq != 0 {
		headers = append(headers, "Require: 100rel", fmt.Sprintf("RSeq: %d", rseq))
		// RFC 3262 §5: the first reliable response to an offerless INVITE
		// carries the offer. Do not answer the call until PRACK supplies SDP.
		if len(request.Body) == 0 {
			earlyMedia, err = newRTPMedia(session.localMediaIP())
			if err != nil {
				// An unavailable RTP socket affects the answer, not the fact
				// that the SIM received a valid call. Cache its final response.
				status, headers = 500, nil
			} else {
				offer = earlyMedia.offerSDP(session.localMediaIP())
			}
		}
	}
	ringing, err := buildSIPResponseWithBody(request, status, localTag, offer, headers...)
	if err != nil {
		session.callMu.Unlock()
		if earlyMedia != nil {
			_ = earlyMedia.Close()
		}
		return true
	}
	now := time.Now().UTC()
	caller := identityNumber(request.value("From"))
	target := headerURI(request.value("Contact"))
	if target == "" {
		target = request.URI
	}
	incoming := &incomingInvite{
		number: cseq, via: via, branch: branch, localTag: localTag, peerTag: peerTag, response: ringing,
		ackDone: make(chan struct{}), ringDone: make(chan struct{}), rseq: rseq,
	}
	call := &imsCall{
		public: vowifi.Call{ID: callID, Number: caller, Direction: "incoming", State: "ringing", StartedAt: now},
		callID: callID, target: target, from: request.value("To") + ";tag=" + localTag,
		to: request.value("From"), invite: request, respond: respond, routes: routes,
		incoming: incoming, media: earlyMedia,
	}
	// Store the transaction before the first response, so concurrent copies of
	// the INVITE replay the result without creating another policy decision.
	incoming.mu.Lock()
	if session.calls == nil {
		session.calls = make(map[string]*imsCall)
	}
	session.calls[callID] = call
	session.callMu.Unlock()
	// Persist the first valid INVITE independently of a slow or broken
	// response connection. The policy still takes incoming.mu before any
	// answer/rejection and therefore cannot race ahead of ringing.
	session.notifyIncomingInvite(call, caller, now)
	sendErr := respond(ringing)
	if sendErr != nil {
		session.imsLogger().Warn("IMS ringing response failed", "category", "call", "device_id", session.request.DeviceID)
		session.finishCall(callID, "failed", 0, sendErr.Error())
	} else if status == 500 {
		incoming.final = status
		close(incoming.ringDone)
		session.finishCall(callID, "failed", status, "unable to open RTP socket")
		go session.awaitIncomingACK(call)
	}
	incoming.mu.Unlock()
	if sendErr == nil && status == 180 {
		go session.expireIncomingRing(call)
		if rseq != 0 {
			go session.retransmitIncomingRinging(call)
		}
	}
	return true
}

func (session *Session) notifyIncomingInvite(call *imsCall, caller string, now time.Time) {
	if session.provider == nil {
		return
	}
	cfg := &session.provider.config
	if cfg.Logger != nil {
		cfg.Logger.Info("IMS incoming call received", "category", "call", "device_id", session.request.DeviceID,
			"has_sdp", supportsIncomingRecordingSDP(call.invite), "policy_handler", cfg.IncomingCallPolicy != nil)
	}
	called := identityNumber(call.invite.value("To"))
	if called == "" {
		called = session.identity.public
	}
	received := ReceivedCall{
		DeviceID: session.request.DeviceID, IMSI: session.request.Identity.IMSI, ICCID: session.request.Identity.ICCID,
		CallID: call.callID, Caller: caller, Called: called, Timestamp: now,
	}
	if cfg.OnIncomingCall != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = cfg.OnIncomingCall(ctx, received)
		}()
	}
	if cfg.IncomingCallPolicy != nil {
		go session.applyIncomingCallPolicy(call, received, cfg.IncomingCallPolicy)
	}
}

func inviteVia(request *sipRequest) (sentBy, branch string) {
	via := request.value("Via")
	sentBy, _, _ = strings.Cut(via, ";")
	return strings.TrimSpace(sentBy), headerParameter(via, "branch")
}

func (incoming *incomingInvite) matchesTransaction(request *sipRequest, number uint32) bool {
	via, branch := inviteVia(request)
	return number == incoming.number && strings.EqualFold(via, incoming.via) && branch == incoming.branch &&
		headerParameter(request.value("From"), "tag") == incoming.peerTag
}

func (session *Session) matchesIncomingDialog(request *sipRequest, incoming *incomingInvite) bool {
	return headerParameter(request.value("To"), "tag") == incoming.localTag &&
		headerParameter(request.value("From"), "tag") == incoming.peerTag
}

func (session *Session) handleIncomingDialogRequest(request *sipRequest, respond func([]byte) error, call *imsCall) bool {
	incoming := call.incoming
	incoming.mu.Lock()
	defer incoming.mu.Unlock()
	number, method, err := cseqNumber(request.value("CSeq"))
	if err != nil || method != request.Method {
		return true
	}
	switch request.Method {
	case "CANCEL":
		if !incoming.matchesTransaction(request, number) || request.URI != call.invite.URI ||
			request.value("To") != call.invite.value("To") {
			replyToCallRequest(request, respond, incoming.localTag, 481)
			return true
		}
		replyToCallRequest(request, respond, incoming.localTag, 200)
		if incoming.final == 0 && !session.incomingEnded(call) {
			_ = session.finalizeIncomingInvite(call, 487, nil)
			session.finishCall(call.callID, "ended", 487, "")
		}
	case "ACK":
		if incoming.final == 0 || number != incoming.number || !session.matchesIncomingDialog(request, incoming) ||
			(incoming.final >= 300 && !incoming.matchesTransaction(request, number)) {
			return true
		}
		if incoming.acked {
			return true
		}
		incoming.acked = true
		close(incoming.ackDone)
		if incoming.final == 200 && !session.incomingEnded(call) && !call.media.ready() {
			if !supportsIncomingRecordingSDP(request) || call.media.configureRemote(request.Body) != nil {
				session.finishCall(call.callID, "failed", 0, "missing or incompatible SDP answer in ACK")
				go session.endUnusableDialog(call)
			} else {
				session.setCallMediaReady(call.callID)
			}
		}
	case "BYE":
		if !session.matchesIncomingDialog(request, incoming) || incoming.final != 200 ||
			(!sameCallTransaction(request, incoming.bye) && (session.incomingEnded(call) || number <= incoming.remoteSequence())) {
			replyToCallRequest(request, respond, incoming.localTag, 481)
			return true
		}
		replyToCallRequest(request, respond, incoming.localTag, 200)
		if incoming.bye == nil {
			incoming.bye = request
			session.finishCall(call.callID, "ended", 0, "")
		}
	case "UPDATE":
		if !session.matchesIncomingDialog(request, incoming) || number <= incoming.number {
			replyToCallRequest(request, respond, incoming.localTag, 481)
		} else {
			session.handleIncomingDialogOffer(request, respond, call)
		}
	case "PRACK":
		rack := strings.Fields(request.value("RAck"))
		if !session.matchesIncomingDialog(request, incoming) || incoming.rseq == 0 || len(rack) != 3 ||
			rack[0] != strconv.FormatUint(uint64(incoming.rseq), 10) ||
			rack[1] != strconv.FormatUint(uint64(incoming.number), 10) || rack[2] != "INVITE" ||
			(!sameCallTransaction(request, incoming.prack) && (incoming.prack != nil || number <= incoming.remoteSequence())) {
			replyToCallRequest(request, respond, incoming.localTag, 481)
			return true
		}
		replyToCallRequest(request, respond, incoming.localTag, 200)
		if incoming.prack == nil {
			incoming.prack = request
			if incoming.final == 0 && len(call.invite.Body) == 0 && !session.incomingEnded(call) &&
				(!supportsIncomingRecordingSDP(request) || call.media.configureRemote(request.Body) != nil) {
				_ = session.finalizeIncomingInvite(call, 488, nil)
				session.finishCall(call.callID, "failed", 488, "missing or incompatible SDP answer in PRACK")
			}
		}
	default:
		return false
	}
	return true
}

func sameCallTransaction(left, right *sipRequest) bool {
	if right == nil || left.value("CSeq") != right.value("CSeq") {
		return false
	}
	lvia, lbranch := inviteVia(left)
	rvia, rbranch := inviteVia(right)
	return strings.EqualFold(lvia, rvia) && lbranch == rbranch
}

func (incoming *incomingInvite) remoteSequence() uint32 {
	latest := incoming.number
	for _, request := range []*sipRequest{incoming.prack, incoming.lastOffer} {
		if request != nil {
			number, _, _ := cseqNumber(request.value("CSeq"))
			latest = max(latest, number)
		}
	}
	return latest
}

func replyToCallRequest(request *sipRequest, respond func([]byte) error, tag string, status int) {
	if response, err := buildSIPResponseWithBody(request, status, tag, nil); err == nil {
		_ = respond(response)
	}
}

func (session *Session) incomingEnded(call *imsCall) bool {
	session.callMu.Lock()
	defer session.callMu.Unlock()
	return call.public.EndedAt != nil
}

func (session *Session) incomingContext() context.Context {
	if session.refreshContext != nil {
		return session.refreshContext
	}
	return context.Background()
}

func (session *Session) expireIncomingRing(call *imsCall) {
	timer := time.NewTimer(incomingRingTimeout)
	defer timer.Stop()
	select {
	case <-session.incomingContext().Done():
	case <-call.incoming.ringDone:
		return
	case <-timer.C:
	}
	call.incoming.mu.Lock()
	defer call.incoming.mu.Unlock()
	if call.incoming.final == 0 && !session.incomingEnded(call) {
		session.finishCall(call.callID, "ended", 0, "")
	}
}

func (session *Session) retransmitIncomingRinging(call *imsCall) {
	incoming := call.incoming
	interval := 500 * time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	timeout := time.NewTimer(inviteACKTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-session.incomingContext().Done():
			return
		case <-incoming.ringDone:
			return
		case <-timeout.C:
			session.expireUnacknowledgedRinging(call)
			return
		case <-timer.C:
			incoming.mu.Lock()
			if incoming.prack != nil || incoming.final != 0 || session.incomingEnded(call) {
				incoming.mu.Unlock()
				return
			}
			_ = call.respond(incoming.response)
			incoming.mu.Unlock()
			interval *= 2 // RFC 3262 §3 does not cap reliable 1xx retransmits at T2.
			timer.Reset(interval)
		}
	}
}

func (session *Session) expireUnacknowledgedRinging(call *imsCall) {
	incoming := call.incoming
	incoming.mu.Lock()
	defer incoming.mu.Unlock()
	if incoming.prack == nil && incoming.final == 0 && !session.incomingEnded(call) {
		_ = session.finalizeIncomingInvite(call, 504, nil)
		session.finishCall(call.callID, "failed", 504, "SIP PRACK timed out")
	}
}

func (session *Session) incomingDialogHeaders(routes []string) []string {
	headers := []string{session.dialogContactHeader()}
	for _, route := range routes {
		headers = append(headers, "Record-Route: "+route)
	}
	return headers
}

// finalizeIncomingInvite requires the incoming transaction lock. Set the
// cached result only after the transport accepts the response.
func (session *Session) finalizeIncomingInvite(call *imsCall, status int, body []byte) error {
	incoming := call.incoming
	var headers []string
	if status == 200 {
		headers = session.incomingDialogHeaders(call.routes)
	}
	response, err := buildSIPResponseWithBody(call.invite, status, incoming.localTag, body, headers...)
	if err != nil {
		return err
	}
	if err := call.respond(response); err != nil {
		return err
	}
	incoming.final, incoming.response = status, response
	close(incoming.ringDone)
	go session.awaitIncomingACK(call)
	return nil
}

func (session *Session) awaitIncomingACK(call *imsCall) {
	incoming := call.incoming
	timer := time.NewTimer(inviteACKTimeout)
	defer timer.Stop()
	retryInterval := 500 * time.Millisecond
	retry := time.NewTimer(retryInterval)
	defer retry.Stop()
	for {
		select {
		case <-incoming.ackDone:
			return
		case <-session.incomingContext().Done():
			return
		case <-timer.C:
			incoming.mu.Lock()
			if incoming.final == 200 && !incoming.acked && !session.incomingEnded(call) {
				session.finishCall(call.callID, "failed", 0, "SIP INVITE acknowledgment timed out")
				go session.endUnusableDialog(call)
			}
			incoming.mu.Unlock()
			return
		case <-retry.C:
			incoming.mu.Lock()
			if !incoming.acked && (incoming.final == 200 || strings.EqualFold(session.transport, "udp")) {
				_ = call.respond(incoming.response)
			}
			incoming.mu.Unlock()
			retryInterval = min(2*retryInterval, 4*time.Second)
			retry.Reset(retryInterval)
		}
	}
}

// The peer may have accepted the call even when its ACK was lost. Tear
// down the confirmed dialog after the transaction timeout (RFC 3261 §13.3.1.4).
func (session *Session) endUnusableDialog(call *imsCall) {
	if session.conn == nil || session.provider == nil || session.transactions == nil || session.incomingContext().Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(session.incomingContext(), 8*time.Second)
	defer cancel()
	_ = session.sendDialogRequest(ctx, call, "BYE")
}

func (session *Session) hangupIncomingCall(ctx context.Context, call *imsCall) error {
	incoming := call.incoming
	incoming.mu.Lock()
	if session.incomingEnded(call) {
		incoming.mu.Unlock()
		return ErrCallState
	}
	if incoming.final == 0 {
		err := session.finalizeIncomingInvite(call, 486, nil)
		if err == nil {
			session.finishCall(call.callID, "ended", 486, "")
		}
		incoming.mu.Unlock()
		return err
	}
	if incoming.final != 200 || !incoming.acked {
		incoming.mu.Unlock()
		return ErrCallState
	}
	session.finishCall(call.callID, "ended", 0, "")
	incoming.mu.Unlock()
	return session.sendDialogRequest(ctx, call, "BYE")
}

var errIncomingMediaUnsupported = errors.New("ims: recording requires a compatible G.711 or AMR offer")

// answerIncomingCall requires the incoming transaction lock.
func (session *Session) answerIncomingCall(call *imsCall, recording *incomingAudio) error {
	if call.incoming.final != 0 || session.incomingEnded(call) || session.incomingContext().Err() != nil {
		return ErrCallState
	}
	if recording != nil && !supportsIncomingRecordingSDP(call.invite) {
		return errIncomingMediaUnsupported
	}
	media := call.media
	var body []byte
	if media != nil {
		// The SDP offer/answer already took place in reliable 180/PRACK.
		if call.incoming.prack == nil || !media.ready() {
			return ErrCallState
		}
	} else {
		var err error
		media, err = newRTPMedia(session.localMediaIP())
		if err != nil {
			return err
		}
		if recording != nil {
			err = media.configureRecordingRemote(call.invite.Body, recording)
		} else if len(call.invite.Body) != 0 {
			err = media.configureRemote(call.invite.Body)
		}
		if err != nil {
			_ = media.Close()
			return err
		}
		body = media.answerSDPDirection(session.localMediaIP(), recording != nil)
	}
	if recording != nil {
		direct := media.attachIncomingRTP(session.request.Tunnel)
		session.imsLogger().Info("IMS recording media negotiated", "category", "call",
			"device_id", session.request.DeviceID, "codec", media.Codec(), "tunnel_receiver", direct,
			"octet_aligned", recording.format.octetAligned)
	}
	if err := session.finalizeIncomingInvite(call, 200, body); err != nil {
		_ = media.Close()
		session.finishCall(call.callID, "failed", 0, err.Error())
		return err
	}
	call.incoming.record = recording != nil
	session.callMu.Lock()
	if session.incomingContext().Err() != nil || call.public.EndedAt != nil {
		session.callMu.Unlock()
		_ = media.Close()
		return ErrCallState
	}
	call.media = media
	session.callMu.Unlock()
	session.setCallState(call.callID, "active")
	session.setCallMediaReady(call.callID)
	session.startSessionTimer(call, call.invite.value("Session-Expires"))
	return nil
}

func (session *Session) handleIncomingDialogOffer(request *sipRequest, respond func([]byte) error, call *imsCall) {
	incoming := call.incoming
	if session.incomingEnded(call) {
		replyToCallRequest(request, respond, incoming.localTag, 481)
		return
	}
	if incoming.final != 200 || (request.Method == "INVITE" && !incoming.acked) {
		replyToCallRequest(request, respond, incoming.localTag, 491)
		return
	}
	if sameCallTransaction(request, incoming.lastOffer) {
		_ = respond(incoming.lastOfferACK)
		return
	}
	number, _, err := cseqNumber(request.value("CSeq"))
	if err != nil || number <= incoming.remoteSequence() {
		replyToCallRequest(request, respond, incoming.localTag, 481)
		return
	}
	session.handleDialogOffer(request, func(response []byte) error {
		if err := respond(response); err != nil {
			return err
		}
		incoming.lastOffer, incoming.lastOfferACK = request, response
		return nil
	}, call)
}
