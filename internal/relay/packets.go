package relay

const (
	tsPacket = 188
	tsSync   = 0x47
	// syncPackets is how many packets in a row must start with the sync byte before the alignment is trusted.
	syncPackets = 3
	// unalignedAfter is how much data shows no packets before a stream is taken for another format and passed on as it
	// comes.
	unalignedAfter = 64 << 10
)

// packets cuts a transport stream into whole 188-byte packets, so that what viewers receive never ends inside a packet,
// even when the provider connection is replaced: a packet cut short would reach the decoder as garbage.
type packets struct {
	pending []byte
	aligned bool
	// raw is set for a stream that is not a transport stream: it is passed on as it comes.
	raw bool
}

// whole returns the complete packets that data finishes, keeping the rest for the next call. The result is never
// changed afterwards, so it can go to several viewers.
func (p *packets) whole(data []byte) []byte {
	if p.raw {
		return append([]byte(nil), data...)
	}
	p.pending = append(p.pending, data...)
	if !p.aligned {
		at := syncAt(p.pending)
		if at < 0 {
			if len(p.pending) >= unalignedAfter {
				p.raw = true
				out := p.pending
				p.pending = nil
				return out
			}
			return nil
		}
		p.pending = p.pending[at:]
		p.aligned = true
	}
	n := len(p.pending) / tsPacket * tsPacket
	if n == 0 {
		return nil
	}
	out := append([]byte(nil), p.pending[:n]...)
	p.pending = append(p.pending[:0], p.pending[n:]...)
	return out
}

// restart drops a packet the last connection cut short and looks for the packets of the next one.
func (p *packets) restart() {
	p.pending = p.pending[:0]
	p.aligned = false
}

// syncAt finds where syncPackets packets in a row start, or -1.
func syncAt(data []byte) int {
	for at := 0; at+(syncPackets-1)*tsPacket < len(data); at++ {
		found := true
		for k := range syncPackets {
			if data[at+k*tsPacket] != tsSync {
				found = false
				break
			}
		}
		if found {
			return at
		}
	}
	return -1
}
