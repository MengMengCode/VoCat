//go:build linux

package ike

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"vocat/internal/vowifi"
)

func TestTunnelEndpoint(t *testing.T) {
	local4, local6 := netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("2607:fb90::1")
	for _, test := range []struct {
		target         string
		local4, local6 netip.Addr
		want           string
	}{
		{"10.0.0.172", local4, local6, "10.0.0.172"},
		{"66.94.0.1", netip.Addr{}, local6, "64:ff9b::425e:1"},
		{"2607:f8b0::1", local4, local6, "2607:f8b0::1"},
		{"2607:f8b0::1", local4, netip.Addr{}, ""},
		{"127.0.0.1", local4, local6, ""},
		{"::1", local4, local6, ""},
		{"169.254.169.254", local4, local6, ""},
	} {
		_, got, ok := tunnelEndpoint(netip.MustParseAddr(test.target), test.local4, test.local6)
		if ok != (test.want != "") || (ok && got.String() != test.want) {
			t.Errorf("tunnelEndpoint(%s) = %s, %v, want %q", test.target, got, ok, test.want)
		}
	}
}

func TestDataFlowsAdmitOnlyReplies(t *testing.T) {
	local, remote := net.IPv4(10, 0, 0, 2), net.IPv4(10, 0, 0, 9)
	flows := newDataFlows()
	if flows.allowInbound(testIPv4UDPPacket(remote, local, 53, 40000, []byte("early"))) {
		t.Fatal("unsolicited packet was admitted")
	}
	flows.recordOutbound(testIPv4UDPPacket(local, remote, 40000, 53, []byte("query")))
	if !flows.allowInbound(testIPv4UDPPacket(remote, local, 53, 40000, []byte("reply"))) {
		t.Fatal("reply was dropped")
	}
	if flows.allowInbound(testIPv4UDPPacket(remote, local, 53, 7575, []byte("probe"))) {
		t.Fatal("packet to another local port was admitted")
	}
	var ims *dataFlows
	if !ims.allowInbound(testIPv4UDPPacket(remote, local, 5060, 5060, nil)) {
		t.Fatal("IMS tunnel traffic was filtered")
	}
}

type pipeRelay struct{ in, out chan []byte }

func (relay pipeRelay) SendESP(ctx context.Context, packet []byte) error {
	select {
	case relay.out <- append([]byte(nil), packet...):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (relay pipeRelay) ReceiveESP(ctx context.Context, buffer []byte) (int, error) {
	select {
	case packet := <-relay.in:
		return copy(buffer, packet), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// answerDNS resolves every A question to the address and AAAA to nothing.
func answerDNS(connection net.PacketConn, address net.IP) {
	buffer := make([]byte, 1500)
	for {
		count, client, err := connection.ReadFrom(buffer)
		if err != nil {
			return
		}
		end := 12
		for buffer[end] != 0 {
			end += int(buffer[end]) + 1
		}
		end += 5
		reply := append([]byte(nil), buffer[:end]...)
		binary.BigEndian.PutUint16(reply[2:], 0x8180)
		copy(reply[4:12], []byte{0, 1, 0, 0, 0, 0, 0, 0})
		if count > end-3 && buffer[end-3] == 1 {
			reply[7] = 1
			reply = append(reply, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
			reply = append(reply, address.To4()...)
		}
		_, _ = connection.WriteTo(reply, client)
	}
}

// The carrier side lives in a second network namespace, so the download really
// crosses policy routing, both TUN devices, and ESP.
func TestLinuxDataAPNTunnelCarriesTCPAndDNS(t *testing.T) {
	if os.Getenv("VOCAT_NETNS_TEST") != "1" {
		t.Skip("set VOCAT_NETNS_TEST=1 inside an isolated Linux network namespace")
	}
	local, server := net.IPv4(10, 200, 0, 2).To4(), net.IPv4(10, 210, 0, 1).To4()
	selectors := []trafficSelector{{EndPort: 65535, StartIP: net.IPv4zero.To4(), EndIP: net.IPv4bcast.To4()}}
	toCarrier, toHost := make(chan []byte, 256), make(chan []byte, 256)
	key := func(value byte, size int) []byte {
		result := make([]byte, size)
		result[0] = value
		return result
	}
	host := ChildSAConfig{
		Name: "vocat-mms-host", InnerLocalIPv4: local, InboundSPI: 0x01020304, OutboundSPI: 0x05060708,
		Encryption: "aes-cbc-128", Integrity: "hmac-sha1-96",
		InboundEncKey: key(1, 16), InboundAuthKey: key(2, 20), OutboundEncKey: key(3, 16), OutboundAuthKey: key(4, 20),
		InitiatorSelectors: selectors, ResponderSelectors: selectors,
		UDPEncapsulation: true, DataRoute: true, Relay: pipeRelay{in: toHost, out: toCarrier},
	}
	carrier := host
	carrier.Name, carrier.InnerLocalIPv4 = "vocat-mms-peer", server
	carrier.InboundSPI, carrier.OutboundSPI = host.OutboundSPI, host.InboundSPI
	carrier.InboundEncKey, carrier.OutboundEncKey = host.OutboundEncKey, host.InboundEncKey
	carrier.InboundAuthKey, carrier.OutboundAuthKey = host.OutboundAuthKey, host.InboundAuthKey
	carrier.DataRoute, carrier.PCSCF = false, []net.IP{local}
	carrier.Relay = pipeRelay{in: toCarrier, out: toHost}

	payload := make([]byte, 400<<10)
	ready, done := make(chan error, 1), make(chan struct{})
	go func() {
		runtime.LockOSThread() // Never unlocked: the thread dies with its namespace.
		ready <- func() error {
			if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
				return err
			}
			if output, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
				t.Logf("%s", output)
				return err
			}
			peer, err := (linuxUserspaceInstaller{}).Install(context.Background(), carrier)
			if err != nil {
				return err
			}
			listener, err := net.Listen("tcp4", "10.210.0.1:8002")
			if err != nil {
				return err
			}
			names, err := net.ListenPacket("udp4", "10.210.0.1:53")
			if err != nil {
				return err
			}
			go answerDNS(names, server)
			go func() {
				for {
					connection, err := listener.Accept()
					if err != nil {
						return
					}
					_, _ = connection.Write(payload)
					_ = connection.Close()
				}
			}()
			go func() {
				<-done
				_ = listener.Close()
				_ = names.Close()
				_ = peer.Close(context.Background())
			}()
			return nil
		}()
		<-done
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	defer close(done)

	handle, err := (linuxUserspaceInstaller{}).Install(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	session := &Session{
		evidence: vowifi.TunnelEvidence{Name: host.Name},
		network:  NetworkEvidence{LocalIPv4: local.String(), DNS: []string{server.String()}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, address := range []string{"10.210.0.1:8002", "mmsc4:8002"} {
		connection, err := session.DialContext(ctx, "tcp", address)
		if err != nil {
			t.Fatalf("dial %s: %v", address, err)
		}
		data, err := io.ReadAll(connection)
		_ = connection.Close()
		if err != nil || len(data) != len(payload) {
			t.Fatalf("%s: read %d bytes, %v", address, len(data), err)
		}
	}
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if output, err := exec.Command("ip", "-4", "rule", "show").CombinedOutput(); err != nil || strings.Contains(string(output), local.String()) {
		t.Fatalf("policy rule was left behind: %v: %s", err, output)
	}
}
