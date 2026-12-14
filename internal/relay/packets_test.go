package relay

import (
	"bytes"
	"testing"
)

func stream(count int) []byte {
	data := make([]byte, count*tsPacket)
	for i := range count {
		data[i*tsPacket] = tsSync
		data[i*tsPacket+1] = byte(i)
	}
	return data
}

func aligned(data []byte) bool {
	if len(data)%tsPacket != 0 {
		return false
	}
	for at := 0; at < len(data); at += tsPacket {
		if data[at] != tsSync {
			return false
		}
	}
	return true
}

func TestPacketsAreOnlyPassedWhole(t *testing.T) {
	var p packets
	data := stream(10)
	var out []byte
	for _, size := range []int{100, 500, 61, 700, 519} {
		out = append(out, p.whole(data[:size])...)
		data = data[size:]
	}
	if !bytes.Equal(out, stream(10)) {
		t.Fatalf("got %d bytes, want the 10 packets", len(out))
	}
}

func TestPacketsSkipWhatComesBeforeTheFirstPacket(t *testing.T) {
	var p packets
	out := p.whole(append([]byte{1, 2, 3, tsSync, 9}, stream(4)...))
	if !bytes.Equal(out, stream(4)) {
		t.Fatalf("got %d bytes, want 4 packets", len(out))
	}
}

func TestARestartDropsThePacketTheLastConnectionCut(t *testing.T) {
	var p packets
	first := p.whole(stream(3)[:2*tsPacket+50])
	p.restart()
	second := p.whole(stream(3))
	if got := append(first, second...); !aligned(got) || len(got) != 5*tsPacket {
		t.Fatalf("got %d bytes, aligned %v; want 5 whole packets", len(got), aligned(got))
	}
}

func TestAStreamWithoutPacketsPassesAsItComes(t *testing.T) {
	var p packets
	data := bytes.Repeat([]byte("not a transport stream "), unalignedAfter/20)
	out := p.whole(data)
	if !bytes.Equal(out, data) {
		t.Fatalf("got %d bytes of %d", len(out), len(data))
	}
	if more := p.whole([]byte("abc")); string(more) != "abc" {
		t.Fatalf("got %q after deciding the format", more)
	}
}

func TestPassedPacketsAreNeverChangedAfterwards(t *testing.T) {
	var p packets
	out := p.whole(stream(2))
	kept := bytes.Clone(out)
	p.whole(bytes.Repeat([]byte{0xff}, 3*tsPacket))
	if !bytes.Equal(out, kept) {
		t.Fatal("a returned chunk was overwritten by later data")
	}
}
