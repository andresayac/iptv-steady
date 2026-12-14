package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

// fill places a queue at offset 100 and pushes 30 bytes, 100 to 129, in chunks of 10.
func fill(keep int64) (*queue, []byte) {
	q := newQueue(1<<20, keep)
	q.begin(100)
	content := make([]byte, 30)
	for i := range content {
		content[i] = byte(100 + i)
	}
	for i := 0; i < len(content); i += 10 {
		q.push(bytes.Clone(content[i : i+10]))
	}
	return q, content
}

func drain(t *testing.T, q *queue, most int64) []byte {
	t.Helper()
	var out []byte
	for {
		chunk, err := q.pop(context.Background(), most)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, chunk...)
	}
}

func TestTheReadAheadServesFromAnyByteItHoldsOrDelivered(t *testing.T) {
	q, content := fill(12)
	if chunk, _ := q.pop(context.Background(), 4); !bytes.Equal(chunk, content[:4]) || q.next() != 104 {
		t.Fatalf("a pop of at most 4 bytes gave %v, next %d", chunk, q.next())
	}
	for range 2 {
		if _, err := q.pop(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
	}
	// Delivered 100 to 119, keeping the last 12: 108 to 119.
	if q.next() != 120 || q.buffered() != 10 {
		t.Fatalf("next %d, buffered %d", q.next(), q.buffered())
	}
	for _, refused := range []int64{107, 131, 200} {
		if q.seek(refused) {
			t.Fatalf("seek to %d, outside 108 to 130, was allowed", refused)
		}
	}
	if !q.seek(109) || q.next() != 109 || q.buffered() != 21 {
		t.Fatalf("seek back to 109: next %d, buffered %d", q.next(), q.buffered())
	}
	q.finish(nil)
	if got := drain(t, q, 0); !bytes.Equal(got, content[9:]) {
		t.Fatalf("after seeking back, got %v", got)
	}
}

func TestSeekingAheadSkipsWhatThePlayerDoesNotWant(t *testing.T) {
	q, _ := fill(64)
	if !q.seek(125) || q.next() != 125 || q.buffered() != 5 {
		t.Fatalf("seek ahead to 125: next %d, buffered %d", q.next(), q.buffered())
	}
	// The bytes skipped count as delivered: a player may still ask for them.
	if !q.seek(100) || q.buffered() != 30 {
		t.Fatalf("seek back to 100 after skipping: buffered %d", q.buffered())
	}
	if !q.seek(130) || q.buffered() != 0 {
		t.Fatalf("seek to the next byte to come: buffered %d", q.buffered())
	}
	q.push([]byte{130})
	q.finish(nil)
	if got := drain(t, q, 0); !bytes.Equal(got, []byte{130}) {
		t.Fatalf("after seeking to the end, got %v", got)
	}
}

func TestAQueueKeepsNothingWhenAskedTo(t *testing.T) {
	q, _ := fill(0)
	if _, err := q.pop(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if q.seek(105) || !q.seek(110) {
		t.Fatal("a queue that keeps nothing went back, or refused the next byte")
	}
}

func TestAFailedStreamIsNeverTakenAgain(t *testing.T) {
	q, _ := fill(64)
	q.finish(errors.New("gave up"))
	if q.seek(100) || !q.failed() {
		t.Fatal("a failed stream offered its bytes to another request")
	}
}
