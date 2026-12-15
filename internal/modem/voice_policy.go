package modem

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

var ErrOutboundVoiceDisabled = errors.New("outbound voice calls are disabled")

var ErrRecordingCommandReserved = errors.New("recording control and binary audio transfers are reserved for incoming calls")

// The line-oriented AT console cannot frame binary files. Only the incoming
// recorder may start/stop capture or manipulate its temporary files.
func IsReservedRecordingCommand(command string) bool {
	command = strings.NewReplacer(" ", "", "\t", "").Replace(strings.ToUpper(command))
	for _, part := range strings.Split(command, ";") {
		if strings.Contains(part, "VOCAT_") && strings.Contains(part, "+QF") {
			return true
		}
		for _, op := range []string{"+QFDWL", "+QFREAD", "+QAUDRD"} {
			_, suffix, found := strings.Cut(part, op)
			if found && suffix != "=?" && suffix != "?" && (suffix == "" || strings.HasPrefix(suffix, "=")) {
				return true
			}
		}
	}
	return false
}

// EC2x can list its packet-data session alongside the incoming voice
// leg. Keep every ambiguous leg, including all waiting or numbered calls.
var packetDataCLCC = regexp.MustCompile(`(?i)^\+CLCC:\s*[1-9][0-9]*\s*,\s*0\s*,\s*0\s*,\s*1\s*,\s*0\s*,\s*""\s*,\s*128$`)

func IsPacketDataCLCC(line string) bool { return packetDataCLCC.MatchString(strings.TrimSpace(line)) }

// IsOutboundVoiceDialCommand detects dial and redial commands in an AT command
// line. The exact standardized packet-data dial forms are still permitted.
func IsOutboundVoiceDialCommand(command string) bool {
	command = strings.NewReplacer(" ", "", "\t", "").Replace(strings.ToUpper(strings.TrimSpace(command)))
	if !strings.HasPrefix(command, "AT") {
		return false
	}
	body := command[2:]
	if packetDataDial(body) {
		return false
	}
	// Backspace can alter a command that a modem has already buffered.
	if strings.ContainsAny(body, "\b\x7f") {
		return true
	}
	start := 0
	quoted := false
	for index, character := range body {
		switch character {
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				if outboundVoiceSegment(body[start:index]) {
					return true
				}
				start = index + 1
			}
		}
	}
	return outboundVoiceSegment(body[start:])
}

func packetDataDial(command string) bool {
	if command == "D*99#" {
		return true
	}
	contextID, ok := strings.CutPrefix(command, "D*99***")
	if !ok || !strings.HasSuffix(contextID, "#") {
		return false
	}
	contextID = strings.TrimSuffix(contextID, "#")
	id, err := strconv.ParseUint(contextID, 10, 8)
	return err == nil && id > 0
}

func outboundVoiceSegment(segment string) bool {
	segment = strings.TrimPrefix(segment, "AT")
	for index := 0; index < len(segment); index++ {
		switch segment[index] {
		case '&', '\\':
			index++ // Extended basic commands such as &D2 control the serial port.
		case 'D':
			return true
		case '+', '^', '%', '$', '#', '_', '@', '!', '*':
			name, suffix := segment[index:], ""
			if end := strings.IndexAny(name, "=?"); end >= 0 {
				name, suffix = name[:end], name[end:]
			}
			switch name {
			case "+CECALL":
				// 3GPP TS 27.007 clause 6.27: set initiates an eCall;
				// read and test only report status and capabilities.
				return suffix != "?" && suffix != "=?"
			case "+CDV", "+DIAL", "+BLDN", "+ECALL", "+QCALL", "^ORIG":
				return true
			default:
				return false
			}
		}
	}
	return false
}
