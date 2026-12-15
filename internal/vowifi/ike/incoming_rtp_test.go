package ike

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"
)

func TestUserspaceIncomingRTPRequiresAuthenticatedMatchingESP(t *testing.T) {
	key, mac := bytes.Repeat([]byte{0x51}, 16), bytes.Repeat([]byte{0x61}, 20)
	tunnel := mustTestESPTunnel(t, "aes-cbc-128", "hmac-sha1-96", key, mac)
	peer := mustTestESPTunnel(t, "aes-cbc-128", "hmac-sha1-96", key, mac)
	peer.initiatorSelectors, peer.responderSelectors = peer.responderSelectors, peer.initiatorSelectors
	local := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 35000}
	remote := net.IPv4(10, 0, 0, 9)
	config := ChildSAConfig{InnerLocalIPv4: local.IP, InitiatorSelectors: tunnel.initiatorSelectors}
	var receivers incomingRTPReceivers
	var calls int
	deliver := func(source *net.UDPAddr, payload []byte) bool {
		calls++
		if !source.IP.Equal(remote) || source.Port != 42000 {
			t.Errorf("unexpected UDP source: %v", source)
		}
		return string(payload) == "audio"
	}
	unregister, ok := receivers.register(config, local, deliver)
	if !ok {
		t.Fatal("matching local receiver was refused")
	}
	defer unregister()
	seal := func(packet []byte) []byte {
		t.Helper()
		// Use the peer's ESP direction to exercise the receiving selectors
		// independently of the peer's local selector enforcement.
		protected, err := peer.outbound.seal(packet, 4)
		if err != nil {
			t.Fatal(err)
		}
		return protected
	}
	audio := incomingRTPTestIPv4(remote, local.IP, local.Port, "audio")
	protected := seal(audio)
	tampered := bytes.Clone(protected)
	tampered[len(tampered)-1] ^= 0xff
	for _, rejected := range [][]byte{
		tampered,
		seal(incomingRTPTestIPv4(net.IPv4(10, 0, 0, 7), local.IP, local.Port, "audio")),
		seal(incomingRTPTestIPv4(remote, net.IPv4(10, 0, 0, 7), local.Port, "audio")),
	} {
		if got, err := openUserspaceInbound(tunnel, &receivers, rejected); err == nil || got != nil || calls != 0 {
			t.Fatalf("rejected ESP entered receive path: cleartext=%x err=%v deliveries=%d", got, err, calls)
		}
	}
	if got, err := openUserspaceInbound(tunnel, &receivers, protected); err != nil || got != nil || calls != 1 {
		t.Fatalf("matching audio was not consumed: cleartext=%x err=%v deliveries=%d", got, err, calls)
	}
	if got, err := openUserspaceInbound(tunnel, &receivers, protected); err == nil || got != nil || calls != 1 {
		t.Fatalf("ESP replay was delivered: cleartext=%x err=%v deliveries=%d", got, err, calls)
	}

	declined := incomingRTPTestIPv4(remote, local.IP, local.Port, "signaling")
	unrelated := incomingRTPTestIPv4(remote, local.IP, local.Port+1, "unrelated")
	fragment := bytes.Clone(audio)
	binary.BigEndian.PutUint16(fragment[6:8], 0x2000)
	for _, packet := range [][]byte{declined, unrelated, fragment} {
		got, err := openUserspaceInbound(tunnel, &receivers, seal(packet))
		if err != nil || !bytes.Equal(got, packet) {
			t.Fatalf("normal TUN delivery changed: cleartext=%x err=%v", got, err)
		}
	}
	if calls != 2 {
		t.Fatalf("received %d callbacks, want only the valid audio and declined UDP", calls)
	}
	unregister()
	if got, err := openUserspaceInbound(tunnel, &receivers, seal(audio)); err != nil || !bytes.Equal(got, audio) || calls != 2 {
		t.Fatalf("unregistered UDP did not use TUN: cleartext=%x err=%v deliveries=%d", got, err, calls)
	}
}

// Operators can assign the same private address on independent tunnels.
// Force even the port and SPI to coincide, and stall A while B keeps receiving.
func TestIncomingRTPTunnelsWithOverlappingEndpoints(t *testing.T) {
	local := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 35000}
	remote := net.IPv4(10, 0, 0, 9)
	type path struct {
		tunnel     *espTunnel
		receivers  incomingRTPReceivers
		unregister func()
	}
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	newPath := func(id byte) *path {
		t.Helper()
		tunnel := mustTestESPTunnel(t, "aes-cbc-128", "hmac-sha1-96", bytes.Repeat([]byte{id}, 16), bytes.Repeat([]byte{id + 1}, 20))
		p := &path{tunnel: tunnel}
		cfg := ChildSAConfig{InnerLocalIPv4: local.IP, InitiatorSelectors: tunnel.initiatorSelectors}
		var ok bool
		p.unregister, ok = p.receivers.register(cfg, local, func(_ *net.UDPAddr, data []byte) bool {
			if len(data) != 1 || data[0] != id {
				return false
			}
			if id == 'A' {
				close(entered)
				<-release
			}
			return true
		})
		if !ok {
			t.Fatal("overlapping endpoint rejected on a different tunnel")
		}
		t.Cleanup(p.unregister)
		return p
	}
	a, b := newPath('A'), newPath('B')
	seal := func(p *path, id string) []byte {
		t.Helper()
		packet, err := p.tunnel.outbound.seal(incomingRTPTestIPv4(remote, local.IP, local.Port, id), 4)
		if err != nil {
			t.Fatal(err)
		}
		return packet
	}
	packet := seal(a, "A")
	if clear, err := openUserspaceInbound(b.tunnel, &b.receivers, packet); err == nil || clear != nil {
		t.Fatal("tunnel B admitted a packet authenticated for A")
	}
	receiveAndClose := func(p *path, packet []byte) <-chan bool {
		done := make(chan bool, 1)
		go func() {
			clear, err := openUserspaceInbound(p.tunnel, &p.receivers, packet)
			p.unregister()
			done <- err == nil && clear == nil
		}()
		return done
	}
	first := receiveAndClose(a, packet)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel A did not deliver its packet")
	}
	select {
	case ok := <-receiveAndClose(b, seal(b, "B")):
		if !ok {
			t.Fatal("tunnel B did not receive its own audio")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel B was blocked by tunnel A")
	}
	// Allow A to finish only after B's receiver has been torn down.
	resume()
	select {
	case ok := <-first:
		if !ok {
			t.Fatal("tunnel B disturbed active delivery to A")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel A did not resume delivery")
	}
}

func TestIncomingRTPRejectsMalformedAndFragmentedUDP(t *testing.T) {
	local := &net.UDPAddr{IP: net.ParseIP("2001:db8::2"), Port: 35000}
	remote := net.ParseIP("2001:db8::9")
	ipv4Local, ipv4Remote := net.IPv4(10, 0, 0, 2), net.IPv4(10, 0, 0, 9)
	config := ChildSAConfig{
		InnerLocalIPv4: ipv4Local, InnerLocalIPv6: local.IP,
		InitiatorSelectors: []trafficSelector{
			{IPProtocol: 17, StartPort: 35000, EndPort: 35000, StartIP: local.IP, EndIP: local.IP},
			{IPProtocol: 17, StartPort: 35000, EndPort: 35000, StartIP: ipv4Local, EndIP: ipv4Local},
		},
	}
	var receivers incomingRTPReceivers
	received := 0
	deliver := func(source *net.UDPAddr, payload []byte) bool {
		received++
		return source.IP.Equal(remote) && source.Port == 42000 && string(payload) == "rtp"
	}
	for _, testAddress := range []*net.UDPAddr{
		nil,
		{IP: net.IPv6zero, Port: 35000},
		{IP: net.ParseIP("2001:db8::3"), Port: 35000},
		{IP: local.IP, Port: 0},
		{IP: local.IP, Port: 35001},
		{IP: local.IP, Port: 65536},
	} {
		if unregister, ok := receivers.register(config, testAddress, deliver); unregister != nil || ok {
			t.Fatalf("registered an unassigned or unnegotiated address: %v", testAddress)
		}
	}
	unregister, ok := receivers.register(config, local, deliver)
	if !ok {
		t.Fatal("assigned IPv6 address was refused")
	}
	defer unregister()
	if duplicate, ok := receivers.register(config, local, deliver); duplicate != nil || ok {
		t.Fatal("allowed a duplicate local endpoint")
	}
	unregisterIPv4, ok := receivers.register(config, &net.UDPAddr{IP: ipv4Local, Port: local.Port}, deliver)
	if !ok {
		t.Fatal("assigned IPv4 address was refused")
	}
	defer unregisterIPv4()
	udp := make([]byte, 11)
	binary.BigEndian.PutUint16(udp[0:2], 42000)
	binary.BigEndian.PutUint16(udp[2:4], uint16(local.Port))
	binary.BigEndian.PutUint16(udp[4:6], uint16(len(udp)))
	copy(udp[8:], "rtp")
	withoutChecksum := userspacePolicyIPv6Packet(remote, 17, udp)
	sum := checksumSum(uint32(len(udp))+17, remote)
	sum = checksumSum(sum, local.IP)
	binary.BigEndian.PutUint16(udp[6:8], ^uint16(checksumSum(sum, udp)))
	audio := userspacePolicyIPv6Packet(remote, 17, udp)
	if !receivers.dispatch(audio) || received != 1 {
		t.Fatal("valid UDP checksum did not reach the IPv6 receiver")
	}
	truncatedUDP := bytes.Clone(audio)
	binary.BigEndian.PutUint16(truncatedUDP[44:46], uint16(len(udp)-1))
	badIPv4Header := incomingRTPTestIPv4(ipv4Remote, ipv4Local, local.Port, "rtp")
	badIPv4Header[10] ^= 0xff
	for _, packet := range [][]byte{
		withoutChecksum,
		truncatedUDP,
		badIPv4Header,
		append(bytes.Clone(audio), 0),
		userspacePolicyIPv6Packet(remote, 44, userspacePolicyFragment(17, 0, false, udp)),
		userspacePolicyIPv6Packet(remote, 44, userspacePolicyFragment(17, 0, true, udp)),
	} {
		if receivers.dispatch(packet) || received != 1 {
			t.Fatalf("malformed or fragmented packet reached callback: %x", packet)
		}
	}
}

func TestIncomingRTPUnregisterDrainsAndAllowsPortReuse(t *testing.T) {
	local := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 35000}
	remote := net.IPv4(10, 0, 0, 9)
	config := ChildSAConfig{InnerLocalIPv4: local.IP, InitiatorSelectors: []trafficSelector{
		{StartIP: local.IP, EndIP: local.IP, StartPort: 0, EndPort: 65535},
	}}
	var receivers incomingRTPReceivers
	entered, release := make(chan struct{}), make(chan struct{})
	unregister, ok := receivers.register(config, local, func(*net.UDPAddr, []byte) bool {
		close(entered)
		<-release
		return true
	})
	if !ok {
		t.Fatal("registration failed")
	}
	audio := incomingRTPTestIPv4(remote, local.IP, local.Port, "audio")
	delivered := make(chan bool, 1)
	go func() { delivered <- receivers.dispatch(audio) }()
	<-entered
	unregistered := make(chan struct{})
	go func() {
		unregister()
		close(unregistered)
	}()
	close(release)
	if !<-delivered {
		t.Error("active delivery was interrupted")
	}
	<-unregistered
	if receivers.dispatch(audio) {
		t.Error("delivery occurred after unregister")
	}
	next, ok := receivers.register(config, local, func(*net.UDPAddr, []byte) bool { return true })
	if !ok {
		t.Fatal("could not reuse local endpoint")
	}
	defer next()
	unregister()
	if !receivers.dispatch(audio) {
		t.Error("stale unregister removed a newer registration")
	}

	session := &Session{}
	if closeReceiver, ok := session.RegisterIncomingRTP(local, func(*net.UDPAddr, []byte) bool { return true }); closeReceiver != nil || ok {
		t.Fatal("a tunnel without userspace support registered a recording receiver")
	}
}

func incomingRTPTestIPv4(source, destination net.IP, destinationPort int, payload string) []byte {
	packet := testIPv4UDPPacket(source, destination, 42000, uint16(destinationPort), []byte(payload))
	binary.BigEndian.PutUint16(packet[6:8], 0x4000)
	binary.BigEndian.PutUint16(packet[10:12], ^uint16(checksumSum(0, packet[:20])))
	return packet
}
