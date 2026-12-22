package ike

import (
	"net/netip"
	"sync"
)

// maxDataFlows bounds the flow table of one short-lived data APN tunnel.
const maxDataFlows = 1024

type dataFlow struct {
	remote     netip.Addr
	protocol   uint8
	localPort  uint16
	remotePort uint16
}

// dataFlows admits only replies to connections this host opened. Unlike the
// IMS tunnel, a data APN tunnel has no P-CSCF allowlist, so without this the
// carrier network could reach services listening on the host. A nil value
// permits everything.
type dataFlows struct {
	mu   sync.Mutex
	open map[dataFlow]struct{}
}

func newDataFlows() *dataFlows {
	return &dataFlows{open: make(map[dataFlow]struct{})}
}

func (flows *dataFlows) recordOutbound(packet []byte) {
	if flows == nil {
		return
	}
	metadata, err := parseInnerPacket(packet)
	if err != nil || !metadata.portsKnown {
		return
	}
	remote, ok := netip.AddrFromSlice(metadata.destination)
	if !ok {
		return
	}
	flows.mu.Lock()
	defer flows.mu.Unlock()
	if len(flows.open) < maxDataFlows {
		flows.open[dataFlow{remote.Unmap(), metadata.protocol, metadata.sourcePort, metadata.destinationPort}] = struct{}{}
	}
}

func (flows *dataFlows) allowInbound(packet []byte) bool {
	if flows == nil {
		return true
	}
	metadata, err := parseInnerPacket(packet)
	if err != nil {
		return false
	}
	if metadata.protocol == 1 || metadata.protocol == 58 {
		return true // Path MTU discovery; redirects were already filtered.
	}
	remote, ok := netip.AddrFromSlice(metadata.source)
	if !ok || !metadata.portsKnown {
		return false
	}
	flows.mu.Lock()
	defer flows.mu.Unlock()
	_, known := flows.open[dataFlow{remote.Unmap(), metadata.protocol, metadata.destinationPort, metadata.sourcePort}]
	return known
}
