package device

import (
	"encoding/binary"
	"errors"
)

// Store a single format for browser playback and duration calculation.
func CellularPCMToWAV(pcm []byte) []byte {
	audio := make([]byte, 44+len(pcm))
	copy(audio[:4], "RIFF")
	binary.LittleEndian.PutUint32(audio[4:8], uint32(len(audio)-8))
	copy(audio[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(audio[16:20], 16)
	binary.LittleEndian.PutUint16(audio[20:22], 1)
	binary.LittleEndian.PutUint16(audio[22:24], 1)
	binary.LittleEndian.PutUint32(audio[24:28], 8000)
	binary.LittleEndian.PutUint32(audio[28:32], 2*8000)
	binary.LittleEndian.PutUint16(audio[32:34], 2)
	binary.LittleEndian.PutUint16(audio[34:36], 16)
	copy(audio[36:40], "data")
	binary.LittleEndian.PutUint32(audio[40:44], uint32(len(pcm)))
	copy(audio[44:], pcm)
	return audio
}

func HasCellularSamples(pcm []byte) bool {
	for n := 2; n+1 < len(pcm); n += 2 {
		if pcm[n] != pcm[0] || pcm[n+1] != pcm[1] {
			return true
		}
	}
	return false
}

// Do not assume a fixed WAV header. Modems can include INFO or padding
// chunks. Restrict conversion to the documented PCM16 mono voice modes.
func normalizeModuleWAV(data []byte) ([]byte, error) {
	invalid := errors.New("invalid or silent downlink WAV")
	le := binary.LittleEndian
	if len(data) < 44 || len(data) > maxModuleWAV || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" ||
		int(le.Uint32(data[4:8])) != len(data)-8 {
		return nil, invalid
	}
	var pcm []byte
	var rate uint32
	for data = data[12:]; len(data) > 0; {
		if len(data) < 8 {
			return nil, invalid
		}
		size := le.Uint32(data[4:8])
		if size > uint32(len(data)-8) || size+(size&1) > uint32(len(data)-8) {
			return nil, invalid
		}
		chunk := data[8 : 8+size]
		switch string(data[:4]) {
		case "fmt ":
			if rate != 0 || size < 16 || le.Uint16(chunk) != 1 || le.Uint16(chunk[2:]) != 1 || le.Uint16(chunk[12:]) != 2 || le.Uint16(chunk[14:]) != 16 {
				return nil, invalid
			}
			rate = le.Uint32(chunk[4:])
			if (rate != 8000 && rate != 16000) || le.Uint32(chunk[8:]) != rate*2 {
				return nil, invalid
			}
		case "data":
			if pcm != nil || size%2 != 0 {
				return nil, invalid
			}
			pcm = chunk
		}
		data = data[8+size+(size&1):]
	}
	if rate == 16000 {
		out := make([]byte, len(pcm)/4*2)
		for i := 0; i < len(out); i += 2 {
			a := int32(int16(le.Uint16(pcm[2*i:])))
			b := int32(int16(le.Uint16(pcm[2*i+2:])))
			le.PutUint16(out[i:], uint16((a+b)/2))
		}
		pcm = out
	}
	if rate == 0 || !HasCellularSamples(pcm) {
		return nil, invalid
	}
	return CellularPCMToWAV(pcm), nil
}
