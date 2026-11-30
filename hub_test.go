package main

import (
	"testing"
)

// newTestClient builds a viewer not attached to a websocket. Hub state is
// driven directly, so these tests are fully deterministic.
func newTestClient(h *hub) *client {
	return newClient(h, nil)
}

func TestViewerWaitsForKeyframe(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	c := newTestClient(h)
	h.add(c)

	msgs := drainMessages(c)
	if len(msgs) != 1 {
		t.Fatalf("expected initialization segment, got %d messages", len(msgs))
	}
	if _, ok := find(msgs[0], "ftyp"); !ok {
		t.Fatal("initialization segment missing ftyp")
	}
	if _, ok := find(msgs[0], "moov"); !ok {
		t.Fatal("initialization segment missing moov")
	}

	// Non-keyframe NAL units must not be delivered before a keyframe.
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 0xaa))
	h.broadcast(makeNAL(7, 0x67)) // SPS
	if got := drainMessages(c); len(got) != 0 {
		t.Fatalf("viewer received %d frames before a keyframe", len(got))
	}

	// The first keyframe starts the stream.
	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 0xbb))
	got := drainMessages(c)
	if len(got) != 1 {
		t.Fatalf("expected exactly the keyframe, got %d frames", len(got))
	}
	info, err := parseFragment(got[0])
	if err != nil {
		t.Fatalf("parse keyframe fragment: %v", err)
	}
	if !info.isIDR {
		t.Fatal("first delivered fragment is not a keyframe")
	}
	if info.seq != 1 || info.decodeTime != 330 {
		t.Fatalf("first fragment seq=%d decodeTime=%d, want seq=1 decodeTime=330",
			info.seq, info.decodeTime)
	}
}

func TestSequenceAndDecodeTimeMonotonic(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	c := newTestClient(h)
	h.add(c)
	drainMessages(c)

	nals := [][]byte{
		makeNAL(nalTypeIDRCodedSlice, 1),
		makeNAL(nalTypeNonIDRCodedSlice, 2),
		makeNAL(nalTypeNonIDRCodedSlice, 3),
		makeNAL(nalTypeIDRCodedSlice, 4),
		makeNAL(nalTypeNonIDRCodedSlice, 5),
	}
	for _, n := range nals {
		h.broadcast(n)
	}

	frags := drainMessages(c)
	if len(frags) != len(nals) {
		t.Fatalf("got %d fragments, want %d", len(frags), len(nals))
	}
	prevSeq, prevDT := 0, uint64(0)
	for i, f := range frags {
		info, err := parseFragment(f)
		if err != nil {
			t.Fatalf("fragment %d: %v", i, err)
		}
		if info.seq != prevSeq+1 {
			t.Fatalf("fragment %d seq=%d, want %d", i, info.seq, prevSeq+1)
		}
		if info.decodeTime <= prevDT {
			t.Fatalf("fragment %d decodeTime=%d not greater than %d",
				i, info.decodeTime, prevDT)
		}
		if info.decodeTime != uint64(330*info.seq) {
			t.Fatalf("fragment %d decodeTime=%d, want %d",
				i, info.decodeTime, 330*info.seq)
		}
		prevSeq, prevDT = info.seq, info.decodeTime
	}
}

func TestEachViewerKeepsOwnSequence(t *testing.T) {
	h := newHub(videoWidth, videoHeight)

	early := newTestClient(h)
	h.add(early)
	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 1))
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 2))
	drainMessages(early) // discard init + the two frames already sent

	// A viewer joining mid-stream must not inherit the early viewer's
	// sequence number or keyframe state; it waits for the next keyframe.
	late := newTestClient(h)
	h.add(late)
	drainMessages(late)

	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 3))
	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 4))
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 5))

	earlyFrags := drainMessages(early)
	lateFrags := drainMessages(late)

	if len(earlyFrags) != 3 {
		t.Fatalf("early viewer got %d fragments, want 3", len(earlyFrags))
	}
	if len(lateFrags) != 2 {
		t.Fatalf("late viewer got %d fragments, want 2 (keyframe + one)", len(lateFrags))
	}

	lateFirst, err := parseFragment(lateFrags[0])
	if err != nil {
		t.Fatal(err)
	}
	if !lateFirst.isIDR || lateFirst.seq != 1 {
		t.Fatalf("late viewer first fragment seq=%d isIDR=%v, want seq=1 keyframe",
			lateFirst.seq, lateFirst.isIDR)
	}

	earlyLast, err := parseFragment(earlyFrags[len(earlyFrags)-1])
	if err != nil {
		t.Fatal(err)
	}
	if earlyLast.seq != 5 {
		t.Fatalf("early viewer last seq=%d, want 5", earlyLast.seq)
	}
}

func TestReconnectStartsFreshTimeline(t *testing.T) {
	h := newHub(videoWidth, videoHeight)

	old := newTestClient(h)
	h.add(old)
	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 1))
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 2))
	drainMessages(old)

	// Viewer disconnects.
	h.remove(old)

	// Frames arriving after the disconnect must not reach the old viewer.
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 3))
	if got := drainMessages(old); len(got) != 0 {
		t.Fatalf("disconnected viewer received %d late frames", len(got))
	}

	// A reconnect is a brand new playback: seq 1, and no frames until an IDR.
	fresh := newTestClient(h)
	h.add(fresh)
	drainMessages(fresh)
	h.broadcast(makeNAL(nalTypeNonIDRCodedSlice, 4))
	if got := drainMessages(fresh); len(got) != 0 {
		t.Fatalf("reconnected viewer received %d frames before keyframe", len(got))
	}
	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 5))
	frags := drainMessages(fresh)
	if len(frags) != 1 {
		t.Fatalf("reconnected viewer got %d fragments, want 1", len(frags))
	}
	info, err := parseFragment(frags[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.seq != 1 || !info.isIDR {
		t.Fatalf("reconnected viewer first fragment seq=%d isIDR=%v, want seq=1 keyframe",
			info.seq, info.isIDR)
	}
}

func TestDuplicateRemoveIsSafe(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	c := newTestClient(h)
	h.add(c)

	h.remove(c)
	h.remove(c) // duplicate removal must not panic or close twice

	// Removing a viewer that was never registered is also safe.
	stranger := newTestClient(h)
	h.remove(stranger)

	// Repeated stop is safe too.
	c.stop()
	c.stop()

	if len(h.clients) != 0 {
		t.Fatalf("hub still tracks %d viewers", len(h.clients))
	}
}

func TestSlowViewerDroppedOthersUnaffected(t *testing.T) {
	h := newHub(videoWidth, videoHeight)

	slow := newTestClient(h)
	fast := newTestClient(h)
	h.add(slow)
	h.add(fast)
	drainMessages(slow)
	drainMessages(fast)

	// Never drain the slow viewer; it fills its queue and is retired. Each
	// broadcast enqueues one fragment per viewer, so exceeding the buffer in
	// this single-threaded sequence guarantees the slow viewer overflows. The
	// fast viewer is drained every round and must keep receiving everything.
	var fastFrags [][]byte
	total := clientSendBuffer + 2
	for i := 0; i < total; i++ {
		typ := byte(nalTypeNonIDRCodedSlice)
		if i == 0 {
			typ = nalTypeIDRCodedSlice
		}
		h.broadcast(makeNAL(typ, byte(i)))
		fastFrags = append(fastFrags, drainMessages(fast)...)
	}

	if _, ok := h.clients[slow]; ok {
		t.Fatal("slow viewer was not dropped")
	}
	if _, ok := h.clients[fast]; !ok {
		t.Fatal("fast viewer was dropped")
	}

	if len(fastFrags) != total {
		t.Fatalf("fast viewer got %d fragments, want %d", len(fastFrags), total)
	}
	for i, f := range fastFrags {
		info, err := parseFragment(f)
		if err != nil {
			t.Fatal(err)
		}
		if info.seq != i+1 {
			t.Fatalf("fast viewer fragment %d seq=%d, want %d", i, info.seq, i+1)
		}
	}

	select {
	case <-slow.done:
	default:
		t.Fatal("slow viewer's done channel was not closed")
	}
}

func TestNonVCLNalsIgnored(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	c := newTestClient(h)
	h.add(c)
	drainMessages(c)

	for _, typ := range []byte{6, 7, 8, 9} { // SEI, SPS, PPS, AUD
		h.broadcast(makeNAL(typ, 0))
	}
	if got := drainMessages(c); len(got) != 0 {
		t.Fatalf("got %d fragments from non-VCL NAL units", len(got))
	}

	h.broadcast(makeNAL(nalTypeIDRCodedSlice, 1))
	frags := drainMessages(c)
	if len(frags) != 1 {
		t.Fatalf("got %d fragments, want 1", len(frags))
	}
	info, err := parseFragment(frags[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.seq != 1 {
		t.Fatalf("seq=%d after ignored NAL units, want 1", info.seq)
	}
}

func TestTrimStartCode(t *testing.T) {
	cases := []struct {
		in   []byte
		want []byte
	}{
		{[]byte{0, 0, 0, 1, 0x65, 1}, []byte{0x65, 1}},
		{[]byte{0, 0, 1, 0x65, 1}, []byte{0x65, 1}},
		{[]byte{0x65, 1}, []byte{0x65, 1}},
	}
	for _, tc := range cases {
		got := trimStartCode(tc.in)
		if len(got) != len(tc.want) {
			t.Fatalf("trimStartCode(%v) = %v, want %v", tc.in, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("trimStartCode(%v) = %v, want %v", tc.in, got, tc.want)
			}
		}
	}
}
