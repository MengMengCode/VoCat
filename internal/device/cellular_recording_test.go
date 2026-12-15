package device

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"vocat/internal/modem"
)

type voiceFileClient struct {
	transcriptClient
	cancel                                                context.CancelFunc
	fault                                                 string
	name                                                  string
	answered, started, stopped, hung, downloaded, deleted bool
}

func (c *voiceFileClient) Execute(ctx context.Context, cmd string) (modem.Response, error) {
	if ctx.Err() != nil {
		return modem.Response{}, ctx.Err()
	}
	switch cmd {
	case "AT+QAUDRD=?":
		if c.fault == "no downlink" {
			return okResponse(`+QAUDRD: (0,1),"filename",(13),(0)`), nil
		}
		return okResponse(`+QAUDRD: (0,1),"filename",(3,13),(0,1)`), nil
	case "AT+QAUDRD?":
		if c.fault == "unknown" {
			return modem.Response{Final: "ERROR"}, nil
		}
		if c.started && !c.stopped {
			if c.fault == "not started" {
				return okResponse("+QAUDRD: 0"), nil
			}
			c.cancel()
			return okResponse("+QAUDRD: 1"), nil
		}
		if c.fault == "busy" {
			return okResponse("+QAUDRD: 1"), nil
		}
		return okResponse("+QAUDRD: 0"), nil
	case `AT+QFLDS="UFS"`:
		if c.fault == "full" {
			return okResponse("+QFLDS: 32,4194304"), nil
		}
		return okResponse("+QFLDS: 4000000,4194304"), nil
	case "AT+QFLST=?", "AT+QFDEL=?", "AT+QFDWL=?":
		if c.fault == "no download" && cmd == "AT+QFDWL=?" {
			return modem.Response{Final: "ERROR"}, nil
		}
		return okResponse(), nil
	case "AT+CCID":
		if c.fault == "subscription" {
			return okResponse("+CCID: 8988000000000000001"), nil
		}
		return okResponse("+CCID: " + callTestICCID), nil
	case "AT+CLCC":
		data := `+CLCC: 3,0,0,1,0,"",128`
		if c.hung || (c.fault == "ended" && c.stopped) {
			return okResponse(data), nil
		}
		if c.answered {
			return okResponse(data, callTestActive), nil
		}
		if c.fault == "multiple" {
			return okResponse(callTestRing, `+CLCC: 2,0,0,0,0,"",128`), nil
		}
		return okResponse(data, callTestRing), nil
	case "ATA":
		c.answered = true
		return okResponse(), nil
	case "AT+QAUDRD=0":
		c.stopped = true
		return okResponse(), nil
	case "AT+CHUP":
		c.hung = true
		return okResponse(), nil
	}
	if c.answered && strings.HasPrefix(cmd, `AT+QAUDRD=1,"vocat_`) && strings.HasSuffix(cmd, `.wav",13,1`) {
		if c.fault == "rejected" {
			return modem.Response{Final: "ERROR"}, nil
		}
		c.name = strings.Split(cmd, `"`)[1]
		c.started = true
		return okResponse(), nil
	}
	if c.stopped && cmd == `AT+QFDEL="`+c.name+`"` {
		c.deleted = true
		return okResponse(), nil
	}
	return modem.Response{}, fmt.Errorf("unexpected recording command %s", cmd)
}

func (c *voiceFileClient) DownloadFile(ctx context.Context, name string, maxBytes int) ([]byte, error) {
	if ctx.Err() != nil || name != c.name || !c.stopped || c.deleted || maxBytes != 5<<20 {
		return nil, errors.New("invalid download")
	}
	c.downloaded = true
	if c.fault == "corrupt" || c.fault == "not started" {
		return []byte("corrupt"), nil
	}
	return CellularPCMToWAV([]byte{1, 0, 3, 0}), nil
}

func TestRecordIncomingCellular(t *testing.T) {
	for _, fault := range []string{"", "ended", "unknown", "busy", "full", "no downlink", "no download", "subscription", "multiple", "rejected", "not started", "corrupt", "save"} {
		t.Run("fault="+fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := &voiceFileClient{cancel: cancel, fault: fault}
			m, id := newStartedTestManager(t, client)
			saved := false
			err := m.RecordIncomingCellular(ctx, id, callTestICCID, 1, callTestCaller, func(wav []byte) error {
				if client.deleted || !client.downloaded || !bytes.Equal(wav, CellularPCMToWAV([]byte{1, 0, 3, 0})) {
					t.Fatal("bad recording or premature cleanup")
				}
				if fault == "save" {
					return errors.New("storage failed")
				}
				saved = true
				return nil
			})
			success := fault == "" || fault == "ended"
			shouldAnswer := success || fault == "not started" || fault == "rejected" || fault == "corrupt" || fault == "save"
			if (err == nil) != success || saved != success || client.answered != shouldAnswer || client.hung != (shouldAnswer && fault != "ended") ||
				client.started != client.stopped || client.deleted != client.started {
				t.Fatalf("err=%v saved=%t answered=%t started=%t stopped=%t hung=%t deleted=%t", err, saved, client.answered, client.started, client.stopped, client.hung, client.deleted)
			}
		})
	}
}

func TestNormalizeModuleWAV(t *testing.T) {
	valid := CellularPCMToWAV([]byte{1, 0, 3, 0, 5, 0, 7, 0})
	binary.LittleEndian.PutUint32(valid[24:], 16000)
	binary.LittleEndian.PutUint32(valid[28:], 32000)
	out, err := normalizeModuleWAV(valid)
	if err != nil || !bytes.Equal(out, CellularPCMToWAV([]byte{2, 0, 6, 0})) {
		t.Fatal("unexpected 16 kHz conversion", err)
	}
	broken := bytes.Clone(valid)
	binary.LittleEndian.PutUint32(broken[40:], 0xffffffff)
	for _, bad := range [][]byte{nil, broken, valid[:47], CellularPCMToWAV(make([]byte, 320)), CellularPCMToWAV([]byte{1, 0, 1, 0})} {
		if _, err := normalizeModuleWAV(bad); err == nil {
			t.Fatal("accepted corrupt or silent WAV")
		}
	}
}
