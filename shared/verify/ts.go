package verify

import (
	"os"
)

// tsPacket is the MPEG-TS packet size.
const tsPacket = 188

// tsSyncByte is the fixed first byte of every MPEG-TS packet.
const tsSyncByte = 0x47

// looksLikeTS reports whether the file is MPEG-TS, plus the fraction of packets
// whose sync byte is in place.
//
// TS has no box structure, so the convention is to sample packets at 188-byte
// stride and count 0x47. A real stream scores ~1.0; anything else is not TS.
func looksLikeTS(path string) (bool, float64) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0
	}
	defer f.Close()

	// Sample up to ~64 KB, which is ~350 packets: enough to be confident.
	buf := make([]byte, tsPacket*400)
	n, _ := f.Read(buf)
	if n < tsPacket*4 {
		return false, 0
	}
	buf = buf[:n]

	packets := n / tsPacket
	if packets == 0 {
		return false, 0
	}
	hits := 0
	for i := 0; i < packets; i++ {
		if buf[i*tsPacket] == tsSyncByte {
			hits++
		}
	}
	rate := float64(hits) / float64(packets)
	// Require a strong majority: a false positive on arbitrary data is ~1/256
	// per packet, so 0.9 is far outside chance.
	return rate > 0.9, rate
}
