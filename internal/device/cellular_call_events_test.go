package device

import "testing"

func TestParseCellularCallSignal(t *testing.T) {
	for _, tc := range []struct {
		line      string
		caller    string
		ok, ended bool
	}{
		{line: "RING", ok: true},
		{line: "+CRING:VOICE", ok: true},
		{line: `+CLIP: "+15555550123",145,,,0`, caller: "+15555550123", ok: true},
		{line: `+CCWA: "+15555550123",145,1`, caller: "+15555550123", ok: true},
		{line: "NO CARRIER", ok: true, ended: true},
		{line: `+CCWA: "+15555550123",145,4`},
		{line: "+CRING: FAX"},
		{line: "CALL READY"},
		{line: "+CMTI: \"SM\",2"},
	} {
		signal, ok := parseCellularCallSignal(tc.line)
		if ok != tc.ok || signal.Caller != tc.caller || signal.Ended != tc.ended {
			t.Errorf("parse %q = %+v, %t", tc.line, signal, ok)
		}
	}
}
