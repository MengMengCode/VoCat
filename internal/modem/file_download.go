package modem

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// FileDownloader is an optional binary-safe capability of the AT session.
// Only VoCat-generated recordings in the modem's default UFS are accessible.
type FileDownloader interface {
	DownloadFile(ctx context.Context, name string, maxBytes int) ([]byte, error)
}

var _ FileDownloader = (*Session)(nil)

var recordingFilename = regexp.MustCompile("^vocat_[0-9a-f]{16}\\.wav$")

type fileDownload struct {
	connected bool
	remaining int
	data      []byte
}

// DownloadFile keeps the same transaction lock across QFLST and QFDWL.
// QFDWL reports its byte count only after sending the binary content.
func (session *Session) DownloadFile(ctx context.Context, name string, maxBytes int) ([]byte, error) {
	if !recordingFilename.MatchString(name) || maxBytes < 1 {
		return nil, errors.New("modem: invalid recording download request")
	}
	ctx, cancel := session.commandContext(ctx)
	defer cancel()
	if err := session.lock(ctx); err != nil {
		return nil, err
	}
	defer session.unlock()

	list, err := session.executeLocked(ctx, "AT+QFLST=\""+name+"\"", nil, false, nil)
	if err != nil {
		return nil, fileCommandError(err)
	}
	size, ok := listedFileSize(list.Lines, name)
	if !ok || size > maxBytes {
		return nil, errors.New("modem: recording size unavailable or out of bounds")
	}

	transfer := &fileDownload{remaining: size}
	reply, err := session.executeLocked(ctx, "AT+QFDWL=\""+name+"\"", nil, false, transfer)
	if err != nil {
		// A canceled request may still have bytes to drain on the next AT
		// transaction. Retain only the framing state, never partial audio.
		transfer.data = nil
		return nil, fileCommandError(err)
	}
	if !transfer.connected || transfer.remaining != 0 || !validFileTrailer(reply.Lines, transfer.data) {
		return nil, errors.New("modem: recording transfer failed length or checksum verification")
	}
	return transfer.data, nil
}

func fileCommandError(err error) error {
	var commandError *CommandError
	if errors.As(err, &commandError) {
		// CommandError normally embeds all response lines in Error().
		return errors.New("modem: recording file command rejected")
	}
	return err
}

func listedFileSize(lines []string, name string) (int, bool) {
	if len(lines) != 1 {
		return 0, false
	}
	value, ok := strings.CutPrefix(lines[0], "+QFLST:")
	filename, count, found := strings.Cut(value, ",")
	filename = strings.TrimSpace(filename)
	if !ok || !found || (filename != "\""+name+"\"" && filename != "\"UFS:"+name+"\"") {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(count), 10, 31)
	return int(n), err == nil && n > 0
}

// Quectel EC2x/EG2x/EG9x/EM05 FILE Application Note v1.2, sections
// 2.3.4 and 2.3.5. XOR big-endian words, zero-padding the final low byte.
func validFileTrailer(lines []string, data []byte) bool {
	if len(lines) != 1 {
		return false
	}
	value, ok := strings.CutPrefix(lines[0], "+QFDWL:")
	count, checksum, found := strings.Cut(value, ",")
	if !ok || !found {
		return false
	}
	size, err := strconv.ParseUint(strings.TrimSpace(count), 10, 31)
	if err != nil || int(size) != len(data) {
		return false
	}
	expected, err := strconv.ParseUint(strings.TrimSpace(checksum), 16, 16)
	if err != nil {
		return false
	}
	var actual [2]byte
	for i, b := range data {
		actual[i%2] ^= b
	}
	return uint16(expected) == uint16(actual[0])<<8|uint16(actual[1])
}

// consumeDownloadLocked keeps bytes between CONNECT's exact CRLF and the
// advertised file boundary opaque, even when recovering a canceled command.
// A nil response means drain and discard the remaining bytes.
func (session *Session) consumeDownloadLocked(response *Response) (bool, error) {
	d := session.pending.download
	if d.connected && d.remaining > 0 {
		n := min(d.remaining, len(session.readBuf))
		if response != nil {
			d.data = append(d.data, session.readBuf[:n]...)
		}
		session.readBuf = session.readBuf[n:]
		d.remaining -= n
		return n != 0, nil
	}

	// popLine collapses adjacent CR and LF bytes, which would silently
	// strip a prefix from a file beginning with either byte.
	end := bytes.IndexAny(session.readBuf, "\r\n")
	if end < 0 && len(session.readBuf) <= 4096 {
		return false, nil
	}
	if end >= 0 && end <= 4096 {
		line := strings.TrimSpace(string(session.readBuf[:end]))
		switch {
		case !d.connected && line == "CONNECT":
			if len(session.readBuf) == end+1 {
				return false, nil
			}
			if session.readBuf[end] == '\r' && session.readBuf[end+1] == '\n' {
				session.readBuf = session.readBuf[end+2:]
				d.connected = true
				return true, nil
			}
		case line == "", isFinalResult(line), isCallResult(line), isURC(line),
			!d.connected && strings.EqualFold(line, session.pending.command),
			d.connected && strings.HasPrefix(line, "+QFDWL:"):
			session.readBuf = session.readBuf[end+1:]
			session.consumeLineLocked(line, response)
			return true, nil
		}
	}
	// A malformed boundary can leave the port in data mode. Do not
	// reinterpret the tail as modem notifications or send further commands.
	session.poisoned.Store(true)
	return false, errors.New("modem: invalid file transfer framing")
}
