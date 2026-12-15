package ims

import (
	"context"
	"encoding/binary"
	"errors"
	"mime"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	incomingRecordingLimit    = 5 * time.Minute
	incomingFirstAudioWait    = 12 * time.Second
	incomingRecordingGapLimit = 5 * time.Second
	incomingAudioByteLimit    = 2 * rtpClockRate * int(incomingRecordingLimit/time.Second)
)

type recordingFormat struct {
	codec        string
	octetAligned bool
	modeSet      string
	modePeriod   string
	modeNeighbor string
}

func (format recordingFormat) isAMR() bool {
	return format.codec == "AMR" || format.codec == "AMR-WB"
}

func (format recordingFormat) sampleRate() int {
	if format.codec == "AMR-WB" {
		return 16000
	}
	return rtpClockRate
}

func (format recordingFormat) samplesPerAMRFrame() int {
	return format.sampleRate() / 50 // one AMR frame covers 20 ms
}

func (format recordingFormat) amrParameters() string {
	parameters := []string{"octet-align=0", "max-red=0"}
	if format.octetAligned {
		parameters[0] = "octet-align=1"
	}
	if format.modeSet != "" {
		parameters = append(parameters, "mode-set="+format.modeSet)
	}
	if format.modePeriod != "" {
		parameters = append(parameters, "mode-change-period="+format.modePeriod)
	}
	if format.modeNeighbor != "" {
		parameters = append(parameters, "mode-change-neighbor="+format.modeNeighbor)
	}
	return strings.Join(parameters, ";")
}

type incomingAudio struct {
	mu            sync.Mutex
	format        recordingFormat
	data          []byte
	samples       int
	full          chan struct{}
	first         chan struct{}
	closed        bool
	hasSequence   bool
	lastSequence  uint16
	lastSSRC      uint32
	nextTimestamp uint32
}

func (audio *incomingAudio) appendPCM(ssrc uint32, sequence uint16, timestamp uint32, samples []int16) {
	encoded := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(encoded[i*2:], uint16(sample))
	}
	audio.appendRTP(ssrc, sequence, timestamp, len(samples), encoded)
}

func (audio *incomingAudio) appendRTP(ssrc uint32, sequence uint16, timestamp uint32, samples int, data []byte) {
	audio.mu.Lock()
	defer audio.mu.Unlock()
	if audio.closed || len(data) == 0 || samples <= 0 {
		return
	}
	var gap int
	if audio.hasSequence && audio.lastSSRC == ssrc {
		// Subtract in the original counter width to handle RTP wraparound.
		if int16(sequence-audio.lastSequence) <= 0 || int32(timestamp-audio.nextTimestamp) < 0 {
			return
		}
		gap = int(int32(timestamp - audio.nextTimestamp))
	}

	rate := audio.format.sampleRate()
	remainingSamples := rate*int(incomingRecordingLimit/time.Second) - audio.samples
	remainingBytes := incomingAudioByteLimit - len(audio.data)
	if samples > remainingSamples || len(data) > remainingBytes {
		audio.markFull()
		return
	}

	// Reconstruct the missing media time without letting a discontinuous RTP
	// timestamp consume the entire recording budget or displace this packet.
	gap = min(gap, rate*int(incomingRecordingGapLimit/time.Second), remainingSamples-samples)
	audio.appendGap(gap, remainingBytes-len(data))
	if len(audio.data) == 0 {
		close(audio.first)
	}
	audio.data = append(audio.data, data...)
	audio.samples += samples
	audio.hasSequence, audio.lastSequence, audio.lastSSRC = true, sequence, ssrc
	audio.nextTimestamp = timestamp + uint32(samples)
	if audio.samples == rate*int(incomingRecordingLimit/time.Second) || len(audio.data) == incomingAudioByteLimit {
		audio.markFull()
	}
}

// appendGap runs under the audio lock. AMR storage uses one NO_DATA frame
// for each missing 20 ms block (RFC 4867 section 5.3); PCM uses zero samples.
func (audio *incomingAudio) appendGap(samples, availableBytes int) {
	if audio.format.isAMR() {
		samplesPerFrame := audio.format.samplesPerAMRFrame()
		frames := min(samples/samplesPerFrame, availableBytes)
		for range frames {
			audio.data = append(audio.data, incomingAMRNoDataFrame)
		}
		audio.samples += frames * samplesPerFrame
		return
	}
	samples = min(samples, availableBytes/2)
	audio.data = append(audio.data, make([]byte, samples*2)...)
	audio.samples += samples
}

func (audio *incomingAudio) markFull() {
	audio.closed = true
	close(audio.full)
}

func (audio *incomingAudio) encoded() []byte {
	audio.mu.Lock()
	defer audio.mu.Unlock()
	// Only the small SIP dialog needs to survive the retransmission window.
	defer func() { audio.data = nil }()
	audio.closed = true
	if len(audio.data) == 0 {
		return nil
	}
	switch audio.format.codec {
	case "AMR":
		return append([]byte(incomingAMRHeader), audio.data...)
	case "AMR-WB":
		return append([]byte(incomingAMRWBHeader), audio.data...)
	default:
		header := make([]byte, 44, 44+len(audio.data))
		copy(header, "RIFF")
		binary.LittleEndian.PutUint32(header[4:], uint32(36+len(audio.data)))
		copy(header[8:], "WAVEfmt ")
		binary.LittleEndian.PutUint32(header[16:], 16)
		binary.LittleEndian.PutUint16(header[20:], 1)
		binary.LittleEndian.PutUint16(header[22:], 1)
		binary.LittleEndian.PutUint32(header[24:], rtpClockRate)
		binary.LittleEndian.PutUint32(header[28:], 2*rtpClockRate)
		binary.LittleEndian.PutUint16(header[32:], 2)
		binary.LittleEndian.PutUint16(header[34:], 16)
		copy(header[36:], "data")
		binary.LittleEndian.PutUint32(header[40:], uint32(len(audio.data)))
		return append(header, audio.data...)
	}
}

func supportsIncomingRecordingSDP(request *sipRequest) bool {
	contentType, _, err := mime.ParseMediaType(request.value("Content-Type"))
	return err == nil && strings.EqualFold(contentType, "application/sdp") && len(request.Body) != 0
}

func (media *rtpMedia) configureRecordingRemote(body []byte, recording *incomingAudio) error {
	address, port, formats, _, err := parseAudioSDP(body)
	if err != nil || address.IsUnspecified() || address.IsMulticast() {
		return errIncomingMediaUnsupported
	}
	format, payload, ok := selectIncomingRecordingFormat(body, formats, recording.format.codec)
	if !ok {
		return errIncomingMediaUnsupported
	}
	media.mu.Lock()
	defer media.mu.Unlock()
	// The file format is fixed for the lifetime of the recording. The SDP
	// payload number (and AMR framing) may change within that format.
	if recording.format.codec == "" {
		recording.format = format
	}
	media.remote = &net.UDPAddr{IP: address, Port: port}
	media.tunnelPeer = nil
	media.codec, media.payloadType = format.codec, payload
	media.recording, media.format = recording, format
	return nil
}

// Limit automatic answers to an unencrypted, single-stream offer whose
// packetization the recorder can actually read.
func selectIncomingRecordingFormat(body []byte, formats []string, codec string) (recordingFormat, byte, bool) {
	mappings := make(map[string]string)
	parameters := make(map[string]string)
	invalidParameters := make(map[string]bool)
	var sessionDirection, mediaDirection string
	var seenMedia bool
	for _, raw := range strings.Split(string(body), "\n") {
		line := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.HasPrefix(line, "m="):
			fields := strings.Fields(line[2:])
			if seenMedia || len(fields) < 4 || fields[0] != "audio" || fields[2] != "rtp/avp" {
				return recordingFormat{}, 0, false
			}
			seenMedia = true
		case line == "a=sendonly" || line == "a=sendrecv" || line == "a=recvonly" || line == "a=inactive":
			if seenMedia {
				mediaDirection = line
			} else {
				sessionDirection = line
			}
		case seenMedia && strings.HasPrefix(line, "a=rtpmap:"):
			fields := strings.Fields(line[len("a=rtpmap:"):])
			if len(fields) == 2 {
				mappings[fields[0]] = fields[1]
			}
		case seenMedia && strings.HasPrefix(line, "a=fmtp:"):
			field := strings.TrimSpace(line[len("a=fmtp:"):])
			if sep := strings.IndexAny(field, " \t"); sep >= 0 {
				key := field[:sep]
				if _, duplicate := parameters[key]; duplicate {
					invalidParameters[key] = true
				}
				parameters[key] = strings.TrimSpace(field[sep:])
			}
		}
	}
	if mediaDirection == "" {
		mediaDirection = sessionDirection
	}
	if !seenMedia || mediaDirection == "a=recvonly" || mediaDirection == "a=inactive" {
		return recordingFormat{}, 0, false
	}
	var amr recordingFormat
	var amrPayload byte
	for _, pt := range formats {
		number, err := strconv.ParseUint(pt, 10, 7)
		if err != nil {
			continue
		}
		description := mappings[pt]
		if description == "" {
			switch number {
			case 0:
				description = "pcmu/8000"
			case 8:
				description = "pcma/8000"
			}
		}
		description = strings.TrimSuffix(description, "/1")
		name, _, _ := strings.Cut(strings.ToUpper(description), "/")
		if codec != "" && name != codec {
			continue
		}
		switch description {
		case "pcma/8000", "pcmu/8000":
			return recordingFormat{codec: name}, byte(number), true
		case "amr/8000", "amr-wb/16000":
			if amr.codec == "" && !invalidParameters[pt] {
				if format, ok := parseRecordingAMRFormat(name, parameters[pt]); ok {
					amr, amrPayload = format, byte(number)
				}
			}
		}
	}
	return amr, amrPayload, amr.codec != ""
}

func parseRecordingAMRFormat(codec, parameters string) (recordingFormat, bool) {
	format := recordingFormat{codec: codec}
	for _, parameter := range strings.Split(parameters, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(parameter), "=")
		switch strings.TrimSpace(name) {
		case "interleaving":
			// Any declaration requires an ILL/ILP octet (RFC 4867 §4.4.1).
			return recordingFormat{}, false
		case "crc", "robust-sorting":
			if strings.TrimSpace(value) != "0" {
				return recordingFormat{}, false
			}
		case "octet-align":
			switch strings.TrimSpace(value) {
			case "0":
			case "1":
				format.octetAligned = true
			default:
				return recordingFormat{}, false
			}
		case "mode-set":
			modes := strings.Split(value, ",")
			for index, item := range modes {
				mode := strings.TrimSpace(item)
				if len(mode) != 1 || mode[0] < '0' || mode[0] > '8' || (codec == "AMR" && mode[0] == '8') {
					return recordingFormat{}, false
				}
				modes[index] = mode
			}
			format.modeSet = strings.Join(modes, ",")
		case "mode-change-period":
			value = strings.TrimSpace(value)
			if value != "1" && value != "2" {
				return recordingFormat{}, false
			}
			format.modePeriod = value
		case "mode-change-neighbor":
			value = strings.TrimSpace(value)
			if value != "0" && value != "1" {
				return recordingFormat{}, false
			}
			format.modeNeighbor = value
		}
	}
	return format, true
}

func (session *Session) applyIncomingCallPolicy(
	call *imsCall, received ReceivedCall, policy func(context.Context, ReceivedCall) IncomingCallDecision,
) {
	ctx, cancel := context.WithTimeout(session.incomingContext(), 10*time.Second)
	decision := policy(ctx, received)
	cancel()
	if decision.Action != IncomingCallReject && decision.Action != IncomingCallAnswerAndRecord {
		return
	}
	incoming := call.incoming
	incoming.mu.Lock()
	result := IncomingCallResult{Status: IncomingCallFailed}
	if incoming.final == 487 {
		result.Status = IncomingCallCanceled
	} else if session.incomingContext().Err() == nil && incoming.final == 0 && !session.incomingEnded(call) {
		switch decision.Action {
		case IncomingCallReject:
			if err := session.finalizeIncomingInvite(call, 486, nil); err == nil {
				session.finishCall(call.callID, "ended", 486, "")
				result.Status = IncomingCallRejected
			}
		case IncomingCallAnswerAndRecord:
			recording := &incomingAudio{full: make(chan struct{}), first: make(chan struct{})}
			if err := session.answerIncomingCall(call, recording); err == nil {
				incoming.mu.Unlock()
				session.watchIncomingRecording(call, recording, decision.Finish)
				return
			} else if errors.Is(err, errIncomingMediaUnsupported) {
				result.Status = IncomingCallUnsupported
			}
		}
	}
	incoming.mu.Unlock()
	finishIncomingDecision(decision.Finish, result)
}

func finishIncomingDecision(finish func(context.Context, IncomingCallResult), result IncomingCallResult) {
	if finish != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		finish(ctx, result)
	}
}

func (session *Session) watchIncomingRecording(call *imsCall, audio *incomingAudio, finish func(context.Context, IncomingCallResult)) {
	select {
	case <-session.incomingContext().Done():
	case <-call.media.closed:
	case <-call.incoming.ackDone:
		session.waitForIncomingRecording(call, audio)
	}
	call.incoming.mu.Lock()
	acked := call.incoming.acked
	call.incoming.mu.Unlock()
	result := IncomingCallResult{Status: IncomingCallFailed}
	if acked {
		if data := audio.encoded(); len(data) > 0 {
			result = IncomingCallResult{Status: IncomingCallRecorded, Audio: data}
		}
	}
	stats := &call.media.stats
	session.imsLogger().Info("IMS recording media result", "category", "call", "device_id", session.request.DeviceID,
		"acked", acked, "status", result.Status, "socket_packets", stats.fromSocket.Load(), "tunnel_packets", stats.fromTunnel.Load(),
		"source_mismatch", stats.wrongSource.Load(), "payload_mismatch", stats.wrongPayload.Load(),
		"invalid_frames", stats.invalidFrame.Load(), "decoded_packets", stats.decoded.Load())
	finishIncomingDecision(finish, result)
}

func (session *Session) waitForIncomingRecording(call *imsCall, audio *incomingAudio) {
	timer := time.NewTimer(incomingRecordingLimit)
	defer timer.Stop()
	first := time.NewTimer(incomingFirstAudioWait)
	defer first.Stop()
	select {
	case <-session.incomingContext().Done():
		return
	case <-call.media.closed:
		return
	case <-first.C:
		session.imsLogger().Warn("IMS recording timed out waiting for audio", "category", "call", "device_id", session.request.DeviceID)
	case <-audio.first:
		first.Stop()
		select {
		case <-session.incomingContext().Done():
			return
		case <-call.media.closed:
			return
		case <-timer.C:
		case <-audio.full:
		}
	}
	// The call reached its time, size, or initial media deadline. Only this
	// post-ACK path initiates a local BYE.
	ctx, cancel := context.WithTimeout(session.incomingContext(), 8*time.Second)
	defer cancel()
	if err := session.hangupIncomingCall(ctx, call); err != nil && !errors.Is(err, ErrCallState) {
		session.imsLogger().Warn("IMS recording termination not confirmed", "category", "call", "device_id", session.request.DeviceID)
	}
}
