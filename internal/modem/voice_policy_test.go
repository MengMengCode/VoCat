package modem

import "testing"

func TestOutboundVoiceCommandPolicy(t *testing.T) {
	for _, command := range []string{
		"ATD5551234;", "at d l", "ATDS=0", "ATE0V1D5551234;", "AT+CSQ;ATD5551234;",
		"AT+CSQ;D5551234;", `AT+QCFG="data;path";D5551234;`,
		"AT+CDV=5551234", "AT+BLDN", "AT^ORIG=5551234", "ATD*99#;D5551234;", "ATD*99#;",
		"AT+CSQ\bD5551234;", "AT+CECALL", "at+cecall=0",
	} {
		if !IsOutboundVoiceDialCommand(command) {
			t.Errorf("allowed voice command %q", command)
		}
	}
	for _, command := range []string{
		"ATA", "ATH", "AT+CLCC", "AT&F&D2", "ATD*99#", "ATD*99***1#", "AT+CUSD=1", "AT+CECALL?", "AT+CECALL=?",
		`AT+CGDCONT=1,"IP","data;dial"`, `AT+QCFG="data;path";+CSQ`,
	} {
		if IsOutboundVoiceDialCommand(command) {
			t.Errorf("blocked non-outbound command %q", command)
		}
	}
}
