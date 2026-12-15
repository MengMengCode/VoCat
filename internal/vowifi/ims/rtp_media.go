package ims

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	rtpClockRate     = 8000
	rtpPacketSamples = 160
)

type rtpMedia struct {
	conn          *net.UDPConn
	unregisterRTP func()
	stats         incomingRTPStats

	mu          sync.RWMutex
	remote      *net.UDPAddr
	tunnelPeer  net.IP
	codec       string
	payloadType byte
	recording   *incomingAudio
	format      recordingFormat

	writeMu   sync.Mutex
	pending   []int16
	sequence  uint16
	timestamp uint32
	ssrc      uint32

	downlink chan []int16
	closed   chan struct{}
	close    sync.Once
}

func newRTPMedia(local net.IP) (*rtpMedia, error) {
	address := &net.UDPAddr{IP: local, Port: 0}
	connection, err := net.ListenUDP("udp", address)
	if err != nil {
		return nil, fmt.Errorf("ims: open RTP socket: %w", err)
	}
	seed := make([]byte, 10)
	if _, err := io.ReadFull(cryptorand.Reader, seed); err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("ims: initialize RTP state: %w", err)
	}
	media := &rtpMedia{
		conn: connection, sequence: binary.BigEndian.Uint16(seed[:2]),
		timestamp: binary.BigEndian.Uint32(seed[2:6]), ssrc: binary.BigEndian.Uint32(seed[6:]),
		downlink: make(chan []int16, 64), closed: make(chan struct{}),
	}
	go media.receive()
	return media, nil
}

func (media *rtpMedia) Codec() string {
	media.mu.RLock()
	defer media.mu.RUnlock()
	return media.codec
}

func (media *rtpMedia) ready() bool {
	media.mu.RLock()
	defer media.mu.RUnlock()
	return media.remote != nil && media.codec != ""
}

func (media *rtpMedia) offerSDP(local net.IP) []byte {
	return media.buildSDP(local, "8 0", []string{
		"a=rtpmap:8 PCMA/8000",
		"a=rtpmap:0 PCMU/8000",
	})
}

func (media *rtpMedia) answerSDP(local net.IP) []byte {
	return media.answerSDPDirection(local, false)
}

func (media *rtpMedia) answerSDPDirection(local net.IP, receiveOnly bool) []byte {
	media.mu.RLock()
	codec, payload, format := media.codec, media.payloadType, media.format
	media.mu.RUnlock()
	if codec == "" {
		return media.offerSDP(local)
	}
	rate := 8000
	if codec == "AMR-WB" {
		rate = 16000
	}
	attributes := []string{
		fmt.Sprintf("a=rtpmap:%d %s/%d", payload, codec, rate),
	}
	if receiveOnly && format.isAMR() {
		attributes = append(attributes, fmt.Sprintf("a=fmtp:%d %s", payload, format.amrParameters()))
	}
	answer := media.buildSDP(local, strconv.Itoa(int(payload)), attributes)
	if receiveOnly {
		answer = []byte(strings.Replace(string(answer), "a=sendrecv\r\n", "a=recvonly\r\n", 1))
	}
	return answer
}

func (media *rtpMedia) buildSDP(local net.IP, formats string, attributes []string) []byte {
	if local == nil || local.IsUnspecified() {
		if udp, ok := media.conn.LocalAddr().(*net.UDPAddr); ok {
			local = udp.IP
		}
	}
	if local == nil || local.IsUnspecified() {
		local = net.IPv4zero
	}
	family := "IP4"
	if local.To4() == nil {
		family = "IP6"
	}
	port := media.conn.LocalAddr().(*net.UDPAddr).Port
	sessionID := time.Now().UnixNano()
	lines := []string{
		"v=0",
		fmt.Sprintf("o=- %d %d IN %s %s", sessionID, sessionID, family, local.String()),
		"s=VoCat",
		fmt.Sprintf("c=IN %s %s", family, local.String()),
		"t=0 0",
		fmt.Sprintf("m=audio %d RTP/AVP %s", port, formats),
	}
	lines = append(lines, attributes...)
	lines = append(lines, "a=ptime:20", "a=sendrecv", "")
	return []byte(strings.Join(lines, "\r\n"))
}

func (media *rtpMedia) configureRemote(body []byte) error {
	address, port, formats, mappings, err := parseAudioSDP(body)
	if err != nil {
		return err
	}
	var codec string
	var payload byte
	for _, value := range formats {
		pt, err := strconv.ParseUint(value, 10, 7)
		if err != nil {
			continue
		}
		description := strings.TrimSuffix(strings.ToUpper(mappings[int(pt)]), "/1")
		if description == "" {
			switch pt {
			case 0:
				description = "PCMU/8000"
			case 8:
				description = "PCMA/8000"
			}
		}
		if description == "PCMA/8000" || description == "PCMU/8000" {
			codec, payload = strings.TrimSuffix(description, "/8000"), byte(pt)
			break
		}
	}
	if codec == "" {
		return errors.New("ims: remote SDP has no supported mono G.711 audio format")
	}
	media.mu.Lock()
	media.remote = &net.UDPAddr{IP: address, Port: port}
	media.codec = codec
	media.payloadType = payload
	media.mu.Unlock()
	return nil
}

func parseAudioSDP(body []byte) (net.IP, int, []string, map[int]string, error) {
	var sessionIP, mediaIP net.IP
	var port int
	var formats []string
	mappings := make(map[int]string)
	inAudio := false
	for _, raw := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "m="):
			fields := strings.Fields(strings.TrimPrefix(line, "m="))
			inAudio = len(fields) >= 4 && strings.EqualFold(fields[0], "audio") && strings.EqualFold(fields[2], "RTP/AVP")
			if inAudio {
				port, _ = strconv.Atoi(strings.Split(fields[1], "/")[0])
				formats = append([]string(nil), fields[3:]...)
			}
		case strings.HasPrefix(line, "c="):
			fields := strings.Fields(strings.TrimPrefix(line, "c="))
			if len(fields) >= 3 {
				ip := net.ParseIP(strings.Split(fields[2], "/")[0])
				if inAudio {
					mediaIP = ip
				} else {
					sessionIP = ip
				}
			}
		case inAudio && strings.HasPrefix(strings.ToLower(line), "a=rtpmap:"):
			fields := strings.Fields(line[len("a=rtpmap:"):])
			if len(fields) == 2 {
				pt, parseErr := strconv.Atoi(fields[0])
				if parseErr == nil {
					mappings[pt] = fields[1]
				}
			}
		}
	}
	if mediaIP == nil {
		mediaIP = sessionIP
	}
	if mediaIP == nil || port < 1 || port > 65535 || len(formats) == 0 {
		return nil, 0, nil, nil, errors.New("ims: remote SDP has no usable audio endpoint")
	}
	return mediaIP, port, formats, mappings, nil
}

func (media *rtpMedia) ReadPCM(ctx context.Context) ([]int16, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-media.closed:
		return nil, io.EOF
	case samples := <-media.downlink:
		return samples, nil
	}
}

func (media *rtpMedia) WritePCM(samples []int16) error {
	media.mu.RLock()
	if media.recording != nil {
		media.mu.RUnlock()
		return errors.New("ims: incoming recording uses receive-only RTP")
	}
	var remote *net.UDPAddr
	if media.remote != nil {
		copy := *media.remote
		remote = &copy
	}
	codec, payload := media.codec, media.payloadType
	media.mu.RUnlock()
	if remote == nil || (codec != "PCMA" && codec != "PCMU") {
		return errors.New("ims: G.711 media is not negotiated")
	}
	media.writeMu.Lock()
	defer media.writeMu.Unlock()
	media.pending = append(media.pending, samples...)
	for len(media.pending) >= rtpPacketSamples {
		packet := make([]byte, 12+rtpPacketSamples)
		packet[0], packet[1] = 0x80, payload
		binary.BigEndian.PutUint16(packet[2:4], media.sequence)
		binary.BigEndian.PutUint32(packet[4:8], media.timestamp)
		binary.BigEndian.PutUint32(packet[8:12], media.ssrc)
		for index, sample := range media.pending[:rtpPacketSamples] {
			if codec == "PCMA" {
				packet[12+index] = linearToALaw(sample)
			} else {
				packet[12+index] = linearToMuLaw(sample)
			}
		}
		if _, err := media.conn.WriteToUDP(packet, remote); err != nil {
			return fmt.Errorf("ims: send RTP: %w", err)
		}
		media.pending = media.pending[rtpPacketSamples:]
		media.sequence++
		media.timestamp += rtpPacketSamples
	}
	return nil
}

// Userspace tunnels can deliver negotiated incoming media directly after
// authenticating the datagram. Kernel-backed tunnels use the UDP socket.
type incomingRTPRegistrar interface {
	RegisterIncomingRTP(local *net.UDPAddr, deliver func(*net.UDPAddr, []byte) bool) (unregister func(), ok bool)
}

type incomingRTPStats struct {
	fromTunnel   atomic.Uint64
	fromSocket   atomic.Uint64
	wrongSource  atomic.Uint64
	wrongPayload atomic.Uint64
	invalidFrame atomic.Uint64
	decoded      atomic.Uint64
}

// attachIncomingRTP is called before publishing the media to the dialog.
// The UDP socket reserves the negotiated port until the receiver is removed.
func (media *rtpMedia) attachIncomingRTP(tunnel any) bool {
	registrar, ok := tunnel.(incomingRTPRegistrar)
	if !ok {
		return false
	}
	unregister, ok := registrar.RegisterIncomingRTP(media.conn.LocalAddr().(*net.UDPAddr), func(source *net.UDPAddr, data []byte) bool {
		media.stats.fromTunnel.Add(1)
		return media.receivePacket(source, data, true)
	})
	if ok {
		media.unregisterRTP = unregister
	}
	return ok
}

func (media *rtpMedia) receive() {
	packet := make([]byte, 2048)
	for {
		count, source, err := media.conn.ReadFromUDP(packet)
		if err != nil {
			return
		}
		media.stats.fromSocket.Add(1)
		media.receivePacket(source, packet[:count], false)
	}
}

func (media *rtpMedia) receivePacket(source *net.UDPAddr, packet []byte, authenticated bool) bool {
	select {
	case <-media.closed:
		return false
	default:
	}
	count := len(packet)
	media.mu.Lock()
	remote, codec, payload, recording, format := media.remote, media.codec, media.payloadType, media.recording, media.format
	media.mu.Unlock()
	if remote == nil || source == nil || source.Port < 1 || source.IP.IsUnspecified() || source.IP.IsMulticast() ||
		(!remote.IP.Equal(source.IP) && (!authenticated || recording == nil)) {
		media.stats.wrongSource.Add(1)
		return false
	}
	if count < 12 || count > 2048 || packet[0]>>6 != 2 || packet[1]&0x7f != payload {
		media.stats.wrongPayload.Add(1)
		return false
	}
	header := 12 + int(packet[0]&0x0f)*4
	if packet[0]&0x10 != 0 {
		if count < header+4 {
			return false
		}
		header += 4 + int(binary.BigEndian.Uint16(packet[header+2:header+4]))*4
	}
	end := count
	if packet[0]&0x20 != 0 {
		padding := int(packet[count-1])
		if padding == 0 {
			return false
		}
		end -= padding
	}
	if header >= end {
		return false
	}
	// SDP c= describes the peer's receive address, not necessarily the RTP
	// sender (RFC 3264 §5.1). Learn a different source only inside the same
	// authenticated tunnel, on our reserved recording port and payload type.
	// This never changes the outbound media destination.
	media.mu.Lock()
	if media.remote != remote {
		media.mu.Unlock()
		return false
	}
	if recording != nil && authenticated {
		if media.tunnelPeer == nil {
			media.tunnelPeer = append(net.IP(nil), source.IP...)
		} else if !media.tunnelPeer.Equal(source.IP) {
			media.mu.Unlock()
			media.stats.wrongSource.Add(1)
			return false
		}
	} else if recording == nil && remote.Port != source.Port {
		remote.Port = source.Port // symmetric RTP/NAT port learning
	}
	media.mu.Unlock()
	ssrc := binary.BigEndian.Uint32(packet[8:12])
	sequence := binary.BigEndian.Uint16(packet[2:4])
	timestamp := binary.BigEndian.Uint32(packet[4:8])
	if recording != nil && format.isAMR() {
		if frames, count, ok := incomingAMRFrames(packet[header:end], format.codec == "AMR-WB", format.octetAligned); ok {
			recording.appendRTP(ssrc, sequence, timestamp, count*format.samplesPerAMRFrame(), frames)
			media.stats.decoded.Add(1)
		} else {
			media.stats.invalidFrame.Add(1)
		}
		return true
	}
	if codec != "PCMA" && codec != "PCMU" {
		return false
	}
	samples := make([]int16, end-header)
	for index, encoded := range packet[header:end] {
		if codec == "PCMA" {
			samples[index] = aLawToLinear(encoded)
		} else {
			samples[index] = muLawToLinear(encoded)
		}
	}
	if recording != nil {
		recording.appendPCM(ssrc, sequence, timestamp, samples)
		media.stats.decoded.Add(1)
	}
	select {
	case media.downlink <- samples:
	default:
		// Keep real-time behavior by dropping the oldest queued packet.
		select {
		case <-media.downlink:
		default:
		}
		select {
		case media.downlink <- samples:
		default:
		}
	}
	return true
}

func (media *rtpMedia) Close() error {
	media.close.Do(func() {
		close(media.closed)
		if media.unregisterRTP != nil {
			media.unregisterRTP()
		}
		_ = media.conn.Close()
	})
	return nil
}

func linearToMuLaw(sample int16) byte {
	value := int(sample)
	sign := byte(0)
	if value < 0 {
		sign, value = 0x80, -value
		if value > 32767 {
			value = 32767
		}
	}
	value += 132
	if value > 32635 {
		value = 32635
	}
	exponent := 7
	for mask := 0x4000; exponent > 0 && value&mask == 0; mask >>= 1 {
		exponent--
	}
	mantissa := (value >> (exponent + 3)) & 0x0f
	return ^(sign | byte(exponent<<4) | byte(mantissa))
}

func muLawToLinear(value byte) int16 {
	value = ^value
	magnitude := ((int(value)&0x0f)<<3 + 132) << ((value & 0x70) >> 4)
	magnitude -= 132
	if value&0x80 != 0 {
		return int16(-magnitude)
	}
	return int16(magnitude)
}

func linearToALaw(sample int16) byte {
	value := int(sample)
	mask := byte(0xd5)
	if value < 0 {
		mask, value = 0x55, -value-1
	}
	if value > 32767 {
		value = 32767
	}
	var encoded byte
	if value < 256 {
		encoded = byte(value >> 4)
	} else {
		exponent := 1
		for threshold := 512; exponent < 7 && value >= threshold; threshold <<= 1 {
			exponent++
		}
		encoded = byte(exponent<<4) | byte((value>>(exponent+3))&0x0f)
	}
	return encoded ^ mask
}

func aLawToLinear(value byte) int16 {
	value ^= 0x55
	magnitude := int(value&0x0f)<<4 + 8
	exponent := int((value & 0x70) >> 4)
	if exponent != 0 {
		magnitude = (magnitude + 0x100) << (exponent - 1)
	}
	if value&0x80 == 0 {
		return int16(-magnitude)
	}
	return int16(magnitude)
}
