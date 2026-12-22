package ike

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// nat64Prefix is the well-known prefix (RFC 6052) that IPv6-only carrier APNs
// use to reach IPv4 servers.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// DialContext opens a TCP connection through a data APN tunnel. Names resolve
// on the DNS servers the ePDG assigned, because MMSC hosts are commonly
// private to the carrier.
func (session *Session) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	name := session.Evidence().Name
	network := session.Network()
	local4, _ := netip.ParseAddr(network.LocalIPv4)
	local6, _ := netip.ParseAddr(network.LocalIPv6)

	var targets []netip.Addr
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		targets = []netip.Addr{literal}
	} else {
		targets, err = lookupThroughTunnel(ctx, name, network.DNS, local4, local6, host)
		if err != nil {
			return nil, err
		}
	}
	lastErr := fmt.Errorf("ike: %s has no address reachable through the tunnel", host)
	for _, target := range targets {
		local, target, ok := tunnelEndpoint(target, local4, local6)
		if !ok {
			continue
		}
		connection, dialErr := dialTunnel(ctx, name, "tcp", local, net.JoinHostPort(target.String(), port))
		if dialErr == nil {
			return connection, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// tunnelEndpoint pairs a target with the assigned inner address of its family,
// translating IPv4 targets on an IPv6-only APN. Local-only targets are refused:
// the URL being fetched was chosen by whoever sent the message.
func tunnelEndpoint(target, local4, local6 netip.Addr) (local, translated netip.Addr, ok bool) {
	target = target.Unmap()
	if !target.IsGlobalUnicast() {
		return local, target, false
	}
	switch {
	case target.Is4() && local4.IsValid():
		return local4, target, true
	case target.Is4() && local6.IsValid():
		bytes := nat64Prefix.Addr().As16()
		ipv4 := target.As4()
		copy(bytes[12:], ipv4[:])
		return local6, netip.AddrFrom16(bytes), true
	case target.Is6() && local6.IsValid():
		return local6, target, true
	}
	return local, target, false
}

func lookupThroughTunnel(ctx context.Context, name string, servers []string, local4, local6 netip.Addr, host string) ([]netip.Addr, error) {
	if len(servers) == 0 {
		servers = []string{"8.8.8.8", "2001:4860:4860::8888"}
	}
	lastErr := errors.New("ike: no DNS server is reachable through the tunnel")
	for _, server := range servers {
		address, err := netip.ParseAddr(server)
		if err != nil {
			continue
		}
		local, target, ok := tunnelEndpoint(address, local4, local6)
		if !ok {
			continue
		}
		resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialTunnel(ctx, name, network, local, net.JoinHostPort(target.String(), "53"))
		}}
		lookupContext, cancel := context.WithTimeout(ctx, 10*time.Second)
		addresses, err := resolver.LookupNetIP(lookupContext, "ip", host)
		cancel()
		if err == nil {
			return addresses, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func dialTunnel(ctx context.Context, name, network string, local netip.Addr, address string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 15 * time.Second, Control: bindToTunnel(name)}
	if len(network) >= 3 && network[:3] == "udp" {
		dialer.LocalAddr = &net.UDPAddr{IP: local.AsSlice()}
	} else {
		dialer.LocalAddr = &net.TCPAddr{IP: local.AsSlice()}
	}
	return dialer.DialContext(ctx, network, address)
}
