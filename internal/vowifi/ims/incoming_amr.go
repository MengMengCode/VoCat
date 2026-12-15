package ims

const (
	incomingAMRHeader      = "#!AMR\n"
	incomingAMRWBHeader    = "#!AMR-WB\n"
	incomingAMRNoDataFrame = 15 << 3
)

// RFC 4867 uses the codec frame bit counts for both RTP layouts. Negative
// values are reserved frame types. FT 15 has no bits in either codec.
var amrNarrowbandFrameBits = [16]int{95, 103, 118, 134, 148, 159, 204, 244, 39, -1, -1, -1, -1, -1, -1, 0}
var amrWidebandFrameBits = [16]int{132, 177, 253, 285, 317, 365, 397, 461, 477, 40, -1, -1, -1, -1, 0, 0}

// incomingAMRFrames converts one mono RTP payload to single-channel storage
// frames (RFC 4867 section 5.3). Negotiation excludes interleaving, robust
// sorting and CRC, so frame bodies always follow ToC order.
func incomingAMRFrames(payload []byte, wideband, octetAligned bool) ([]byte, int, bool) {
	if len(payload) < 2 {
		return nil, 0, false
	}
	frameBits := &amrNarrowbandFrameBits
	if wideband {
		frameBits = &amrWidebandFrameBits
	}
	if octetAligned {
		return incomingOctetAMRFrames(payload, frameBits)
	}
	return incomingBandwidthAMRFrames(payload, frameBits)
}

func incomingOctetAMRFrames(payload []byte, frameBits *[16]int) ([]byte, int, bool) {
	tocEnd := 1 // The first octet contains CMR.
	for ; tocEnd < len(payload); tocEnd++ {
		if payload[tocEnd]&0x80 == 0 {
			break
		}
	}
	if tocEnd >= len(payload) {
		return nil, 0, false
	}
	data := payload[tocEnd+1:]
	frames := make([]byte, 0, len(payload)-1)
	for _, toc := range payload[1 : tocEnd+1] {
		bits := frameBits[(toc>>3)&0x0f]
		if bits < 0 {
			return nil, 0, false
		}
		octets := (bits + 7) / 8
		if len(data) < octets {
			return nil, 0, false
		}
		frames = append(frames, toc&0x7c)
		frames = append(frames, data[:octets]...)
		if spare := octets*8 - bits; spare > 0 {
			frames[len(frames)-1] &= 0xff << spare
		}
		data = data[octets:]
	}
	if len(data) != 0 {
		return nil, 0, false
	}
	return frames, tocEnd, true
}

func incomingBandwidthAMRFrames(payload []byte, frameBits *[16]int) ([]byte, int, bool) {
	totalBits := len(payload) * 8
	readBits := func(offset, width int) byte {
		var value byte
		for bit := offset; bit < offset+width; bit++ {
			value = (value << 1) | ((payload[bit/8] >> (7 - bit%8)) & 1)
		}
		return value
	}
	const cmrBits = 4
	const tocBits = 6
	end := cmrBits
	for {
		if end+tocBits > totalBits {
			return nil, 0, false
		}
		continued := readBits(end, 1) != 0
		end += tocBits
		if !continued {
			break
		}
	}
	offset := end
	frames := make([]byte, 0, len(payload))
	for entry := cmrBits; entry < end; entry += tocBits {
		toc := readBits(entry, tocBits)
		bits := frameBits[(toc>>1)&0x0f]
		if bits < 0 || offset+bits > totalBits {
			return nil, 0, false
		}
		frames = append(frames, (toc&0x1f)<<2)
		for bits > 0 {
			step := min(8, bits)
			frames = append(frames, readBits(offset, step)<<(8-step))
			offset += step
			bits -= step
		}
	}
	if totalBits-offset >= 8 {
		return nil, 0, false
	}
	return frames, (end - cmrBits) / tocBits, true
}
