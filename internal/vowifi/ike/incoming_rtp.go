package ike

import (
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
)

type incomingRTPReceivers struct {
	mu        sync.RWMutex
	listeners map[netip.AddrPort]*incomingRTPListener
}

type incomingRTPListener struct {
	mu      sync.Mutex
	deliver func(source *net.UDPAddr, payload []byte) bool
}

func (receivers *incomingRTPReceivers) register(
	config ChildSAConfig,
	local *net.UDPAddr,
	deliver func(*net.UDPAddr, []byte) bool,
) (func(), bool) {
	if local == nil || local.Port <= 0 || local.Port > 65535 || deliver == nil ||
		(local.Zone != "" && local.Zone != config.Name) {
		return nil, false
	}
	ip, ok := netip.AddrFromSlice(local.IP)
	ip = ip.Unmap()
	if !ok || ip.IsUnspecified() || ip.IsMulticast() {
		return nil, false
	}
	assignedIP := config.InnerLocalIPv6
	if ip.Is4() {
		assignedIP = config.InnerLocalIPv4
	}
	port := uint16(local.Port)
	if !assignedIP.Equal(local.IP) || !endpointAllowed(local.IP, 17, port, true, config.InitiatorSelectors) {
		return nil, false
	}
	address := netip.AddrPortFrom(ip, port)
	listener := &incomingRTPListener{deliver: deliver}
	receivers.mu.Lock()
	defer receivers.mu.Unlock()
	if receivers.listeners[address] != nil {
		return nil, false
	}
	if receivers.listeners == nil {
		receivers.listeners = make(map[netip.AddrPort]*incomingRTPListener)
	}
	receivers.listeners[address] = listener
	return func() {
		listener.mu.Lock()
		defer listener.mu.Unlock()
		if listener.deliver == nil {
			return
		}
		listener.deliver = nil
		receivers.mu.Lock()
		delete(receivers.listeners, address)
		receivers.mu.Unlock()
	}, true
}

func (receivers *incomingRTPReceivers) dispatch(packet []byte) bool {
	receivers.mu.RLock()
	hasListeners := len(receivers.listeners) > 0
	receivers.mu.RUnlock()
	if !hasListeners || len(packet) == 0 {
		return false
	}

	var source, destination netip.Addr
	var udp []byte
	switch {
	case len(packet) >= 28 && packet[0] == 0x45 && packet[9] == 17:
		// Allow the Don't Fragment flag, but no fragment offset or more-fragments flag.
		if int(binary.BigEndian.Uint16(packet[2:4])) != len(packet) ||
			binary.BigEndian.Uint16(packet[6:8])&0xbfff != 0 {
			return false
		}
		source = netip.AddrFrom4([4]byte(packet[12:16]))
		destination = netip.AddrFrom4([4]byte(packet[16:20]))
		udp = packet[20:]
	case len(packet) >= 48 && packet[0]>>4 == 6 && packet[6] == 17:
		if int(binary.BigEndian.Uint16(packet[4:6])) != len(packet)-40 {
			return false
		}
		source = netip.AddrFrom16([16]byte(packet[8:24]))
		destination = netip.AddrFrom16([16]byte(packet[24:40]))
		if source.Is4In6() || destination.Is4In6() {
			return false
		}
		udp = packet[40:]
	default:
		// The operating system handles fragments, options and extensions.
		return false
	}
	if int(binary.BigEndian.Uint16(udp[4:6])) != len(udp) {
		return false
	}
	destinationPort := binary.BigEndian.Uint16(udp[2:4])
	receivers.mu.RLock()
	listener := receivers.listeners[netip.AddrPortFrom(destination, destinationPort)]
	receivers.mu.RUnlock()
	if listener == nil || !validIncomingUDPChecksum(packet, source, destination, udp) {
		return false
	}
	listener.mu.Lock()
	defer listener.mu.Unlock()
	if listener.deliver == nil {
		return false
	}
	sourcePort := binary.BigEndian.Uint16(udp[0:2])
	return listener.deliver(&net.UDPAddr{IP: source.AsSlice(), Port: int(sourcePort)}, udp[8:])
}

func validIncomingUDPChecksum(packet []byte, source, destination netip.Addr, udp []byte) bool {
	if source.Is4() && checksumSum(0, packet[:20]) != 0xffff {
		return false
	}
	if binary.BigEndian.Uint16(udp[6:8]) == 0 {
		return source.Is4()
	}
	sum := checksumSum(uint32(len(udp))+17, source.AsSlice())
	sum = checksumSum(sum, destination.AsSlice())
	return checksumSum(sum, udp) == 0xffff
}

func checksumSum(sum uint32, value []byte) uint32 {
	for len(value) >= 2 {
		sum += uint32(binary.BigEndian.Uint16(value))
		value = value[2:]
	}
	if len(value) != 0 {
		sum += uint32(value[0]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return sum
}
