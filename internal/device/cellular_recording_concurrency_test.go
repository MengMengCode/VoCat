package device

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/modem"
)

// Each simulated USB port uses the production AT parser, transaction lock and
// binary downloader. Only the hardware side of the serial link is simulated.
type recordingPorts map[string]modem.Client

func (ports recordingPorts) Open(_ context.Context, port modem.Port) (modem.Client, error) {
	if client := ports[port.OpenPath()]; client != nil {
		return client, nil
	}
	return nil, errors.New("unexpected recording port")
}

type recordingWire struct {
	*io.PipeReader
	out      *io.PipeWriter
	commands voiceFileClient
	iccid    string
	audio    []byte
	pause    <-chan struct{}
}

func (*recordingWire) Drain() error                       { return nil }
func (*recordingWire) ResetInputBuffer() error            { return errors.New("unexpected input reset") }
func (*recordingWire) SetReadTimeout(time.Duration) error { return nil }

func (wire *recordingWire) Write(data []byte) (int, error) {
	cmd := strings.TrimSuffix(string(data), "\r")
	recorder := &wire.commands
	var response string
	switch {
	case cmd == "AT+CCID":
		response = "+CCID: " + wire.iccid + "\r\n"
	case recorder.stopped && cmd == "AT+QFLST=\""+recorder.name+"\"":
		response = fmt.Sprintf("+QFLST: \"UFS:%s\",%d\r\n", recorder.name, len(wire.audio))
	case recorder.stopped && cmd == "AT+QFDWL=\""+recorder.name+"\"":
		var sum uint16
		for i := 0; i < len(wire.audio); i += 2 {
			sum ^= binary.BigEndian.Uint16(wire.audio[i:])
		}
		if _, err := io.WriteString(wire.out, "CONNECT\r\n"+string(wire.audio[:44])); err != nil {
			return 0, err
		}
		recorder.downloaded = true
		go func() {
			// The header has arrived, but the PCM and checksum may stall.
			if wire.pause != nil {
				<-wire.pause
			}
			_, _ = wire.out.Write(wire.audio[44:])
			_, _ = fmt.Fprintf(wire.out, "\r\n+QFDWL: %d,%04x\r\nOK\r\n", len(wire.audio), sum)
		}()
		return len(data), nil
	default:
		reply, err := recorder.Execute(context.Background(), cmd)
		if err != nil {
			return 0, err
		}
		if !reply.OK() {
			return 0, errors.New("simulated modem rejected a command")
		}
		for _, line := range reply.Lines {
			response += line + "\r\n"
		}
	}
	_, err := io.WriteString(wire.out, response+"OK\r\n")
	return len(data), err
}

func TestConcurrentCellularRecordingPerModem(t *testing.T) {
	devices := []modem.Candidate{
		{ID: "dji", VendorID: "2ca3", ProductID: "4006", ATPort: modem.Port{Path: "/dev/ttyUSB2"}},
		{ID: "ec20", VendorID: "2c7c", ProductID: "0125", ATPort: modem.Port{Path: "/dev/ttyUSB6"}},
	}
	for slow := range devices {
		t.Run("blocked_download_"+devices[slow].ID, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fast := 1 - slow
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				ports := recordingPorts{}
				var wires [2]*recordingWire
				for i, candidate := range devices {
					in, out := io.Pipe()
					wire := &recordingWire{
						PipeReader: in, out: out,
						iccid: fmt.Sprintf("890000000000000000%d", i+1),
						audio: CellularPCMToWAV(bytes.Repeat([]byte{byte(i + 1), 0, 0x0d, 0x0a}, 600+i)),
					}
					wire.commands.cancel = func() {} // Both calls stay connected until explicitly ended.
					if i == slow {
						wire.pause = gate
					} else {
						wire.commands.fault = "ended" // Remote hangup, no local CHUP on this modem.
					}
					wires[i] = wire
					session, err := modem.NewSession(wire, modem.SessionOptions{})
					if err != nil {
						t.Fatal(err)
					}
					ports[candidate.ATPort.OpenPath()] = session
					t.Cleanup(func() {
						_ = session.Close()
						_ = out.Close()
					})
				}
				manager, err := NewManager(Options{Discoverer: staticDiscoverer{candidates: devices}, Opener: ports})
				if err != nil {
					t.Fatal(err)
				}
				if err := manager.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				var cancel [2]context.CancelFunc
				var saved [2][]byte
				var done [2]chan error
				for i, candidate := range devices {
					ctx, stop := context.WithCancel(context.Background())
					cancel[i], done[i] = stop, make(chan error, 1)
					go func() {
						// Even the caller and CLCC index collide across these two SIMs.
						done[i] <- manager.RecordIncomingCellular(ctx, candidate.ID, wires[i].iccid, 1, callTestCaller, func(audio []byte) error {
							saved[i] = audio
							return nil
						})
					}()
				}
				defer func() {
					release()
					cancel[0]()
					cancel[1]()
					synctest.Wait()
					_ = manager.Stop(context.Background())
				}()
				synctest.Wait()
				for i, wire := range wires {
					if !wire.commands.started || wire.commands.stopped || !wire.commands.answered {
						t.Fatalf("modem %d did not reach simultaneous recording", i)
					}
				}
				if wires[0].commands.name == wires[1].commands.name {
					t.Fatal("both sessions used the same temporary filename")
				}

				cancel[slow]()
				synctest.Wait()
				blocked, active := &wires[slow].commands, &wires[fast].commands
				if !blocked.hung || !blocked.downloaded || blocked.deleted || saved[slow] != nil || len(done[slow]) != 0 {
					t.Fatal("first modem should be blocked inside its download")
				}
				if active.hung || active.stopped || active.downloaded || saved[fast] != nil {
					t.Fatal("one modem's hangup affected the other call")
				}
				// A second request for the same physical modem must not steal
				// its recorder, even during the final download.
				probe, cancelProbe := context.WithTimeout(context.Background(), time.Second)
				defer cancelProbe()
				err = manager.RecordIncomingCellular(probe, devices[slow].ID, wires[slow].iccid, 1, callTestCaller, func([]byte) error {
					return errors.New("unexpected duplicate recording")
				})
				if !errors.Is(err, ErrCellularRecordingUnavailable) {
					t.Fatalf("a second recording reached the occupied modem: %v", err)
				}
				response, err := manager.ExecuteAT(probe, devices[fast].ID, "AT+CLCC")
				if err != nil || !strings.Contains(response.Text(), callTestActive) {
					t.Fatalf("second call was not independently observable: %v", err)
				}
				cancel[fast]()
				synctest.Wait()
				if len(done[fast]) != 1 || len(done[slow]) != 0 || blocked.deleted || saved[slow] != nil {
					t.Fatal("delayed transfer blocked or mixed up the other modem's completion")
				}
				if err := <-done[fast]; err != nil || active.hung || !active.deleted || !bytes.Equal(saved[fast], wires[fast].audio) {
					t.Fatalf("independent call was not completed correctly: %v", err)
				}
				release()
				if err := <-done[slow]; err != nil || !blocked.deleted || !bytes.Equal(saved[slow], wires[slow].audio) {
					t.Fatalf("delayed call was not completed correctly: %v", err)
				}
			})
		})
	}
}
