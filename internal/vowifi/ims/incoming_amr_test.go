package ims

import (
	"bytes"
	"testing"
)

func TestIncomingAMRConvertsBothRTPLayoutsToStorageFrames(t *testing.T) {
	narrowband := bytes.Repeat([]byte{0xab}, 12)
	narrowband[11] = 0xaa // FT 0 holds 95 speech bits.
	wideband := bytes.Repeat([]byte{0xcd}, 17)
	wideband[16] = 0xc0 // FT 0 holds 132 speech bits.
	for _, test := range []struct {
		name     string
		wideband bool
		body     []byte
		bits     int
		lastTOC  byte
	}{
		{"AMR", false, narrowband, 95, 0x7c},  // FT 15: no data.
		{"AMR-WB", true, wideband, 132, 0x74}, // FT 14: speech lost.
	} {
		t.Run(test.name, func(t *testing.T) {
			octetAligned := append([]byte{0xf0, 0x84, test.lastTOC}, test.body...)
			bandwidthEfficient := encodeBandwidthAMRSample(test.body, test.bits, test.lastTOC)
			want := append(append([]byte{4}, test.body...), test.lastTOC)
			for _, fixture := range []struct {
				data  []byte
				octet bool
			}{{octetAligned, true}, {bandwidthEfficient, false}} {
				got, count, ok := incomingAMRFrames(fixture.data, test.wideband, fixture.octet)
				if !ok || count != 2 || !bytes.Equal(got, want) {
					t.Fatalf("octet-aligned %t: got %x in %d frames, %t; want %x in 2 frames", fixture.octet, got, count, ok, want)
				}
				if _, _, ok := incomingAMRFrames(fixture.data[:len(fixture.data)-1], test.wideband, fixture.octet); ok {
					t.Fatalf("accepted a truncated frame with octet-aligned=%t", fixture.octet)
				}
			}
		})
	}
}

func encodeBandwidthAMRSample(body []byte, bodyBits int, lastTOC byte) []byte {
	data := make([]byte, (4+12+bodyBits+7)/8)
	data[0] = 0xf8                      // CMR=15 followed by F=1 and the first three FT bits.
	data[1] = (1 << 6) | (lastTOC >> 2) // Rest of FT=0/Q=1, then last ToC.
	copy(data[2:], body)
	return data
}
