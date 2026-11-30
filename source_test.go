package main

import (
	"bytes"
	"io/ioutil"
	"path/filepath"
	"testing"
)

// buildAnnexBStream returns a synthetic Annex B stream with both start code
// lengths and non-VCL NAL units, mimicking what a camera produces.
func buildAnnexBStream() []byte {
	var b bytes.Buffer
	// SPS/PPS with three-byte start codes.
	b.Write([]byte{0, 0, 1, 0x67, 0x64, 0x00})
	b.Write([]byte{0, 0, 1, 0x68, 0xee, 0x02})
	// An IDR and two P frames with four-byte start codes.
	b.Write(makeNAL(nalTypeIDRCodedSlice, 0x01))
	b.Write(makeNAL(nalTypeNonIDRCodedSlice, 0x02))
	b.Write(makeNAL(nalTypeNonIDRCodedSlice, 0x03))
	return b.Bytes()
}

func TestSplitAnnexB(t *testing.T) {
	nals := splitAnnexB(buildAnnexBStream())
	if len(nals) != 5 {
		t.Fatalf("split into %d NAL units, want 5", len(nals))
	}
	wantTypes := []byte{0x67, 0x68, nalTypeIDRCodedSlice, nalTypeNonIDRCodedSlice, nalTypeNonIDRCodedSlice}
	for i, n := range nals {
		if len(n) == 0 {
			t.Fatalf("NAL %d is empty", i)
		}
		if got := n[0] & 0x1f; got != wantTypes[i]&0x1f {
			t.Fatalf("NAL %d type=%d, want %d", i, got, wantTypes[i]&0x1f)
		}
		if bytes.HasPrefix(n, []byte{0, 0, 1}) || bytes.HasPrefix(n, []byte{0, 0, 0, 1}) {
			t.Fatalf("NAL %d still has a start code", i)
		}
	}
}

// TestFileSourceDrivesHub replays a file through the same source->hub path the
// server uses, checking that a viewer starts at a keyframe.
func TestFileSourceDrivesHub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.264")
	if err := ioutil.WriteFile(path, buildAnnexBStream(), 0o644); nil != err {
		t.Fatal(err)
	}

	h := newHub(videoWidth, videoHeight)
	c := newTestClient(h)
	h.add(c)
	drainMessages(c)

	src, err := newFileSource(h, path)
	if nil != err {
		t.Fatal(err)
	}
	// Run the source in a goroutine but drain the hub here, since there is no
	// run loop in this unit test.
	done := make(chan struct{})
	go func() {
		src.run()
		close(done)
	}()

	for {
		select {
		case nal := <-h.nals:
			h.broadcast(nal)
		case <-done:
			// Drain anything buffered between the last send and close.
			for {
				select {
				case nal := <-h.nals:
					h.broadcast(nal)
				default:
					goto finished
				}
			}
		}
	}

finished:
	frags := drainMessages(c)
	if len(frags) != 3 { // one IDR + two P frames
		t.Fatalf("viewer got %d fragments, want 3", len(frags))
	}
	first, err := parseFragment(frags[0])
	if nil != err {
		t.Fatal(err)
	}
	if !first.isIDR || first.seq != 1 {
		t.Fatalf("first replayed fragment seq=%d isIDR=%v, want seq=1 keyframe",
			first.seq, first.isIDR)
	}
}
