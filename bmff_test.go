package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestWriteFTYP builds a complete initialization segment plus a handful of
// media fragments from synthetic NAL units and checks that the result is a
// well-formed ISO BMFF byte stream. It needs no external sample files, so it
// runs anywhere.
func TestWriteFTYP(t *testing.T) {
	nals := [][]byte{
		makeNAL(nalTypeIDRCodedSlice, 0x11),
		makeNAL(nalTypeNonIDRCodedSlice, 0x22),
		makeNAL(nalTypeNonIDRCodedSlice, 0x33),
	}

	var out bytes.Buffer
	writeFTYP(&out)
	writeMOOV(&out, videoWidth, videoHeight)
	for i, nal := range nals {
		nal = trimStartCode(nal) // the hub stores NAL bodies without start codes
		writeMOOF(&out, i+1, nal)
		writeMDAT(&out, nal)
	}

	// The concatenation must tile exactly into boxes: ftyp, moov, then
	// (moof, mdat) per frame.
	boxes, err := parseBoxes(out.Bytes())
	if err != nil {
		t.Fatalf("malformed output: %v", err)
	}
	want := []string{"ftyp", "moov", "moof", "mdat", "moof", "mdat", "moof", "mdat"}
	if len(boxes) != len(want) {
		t.Fatalf("got %d boxes, want %d", len(boxes), len(want))
	}
	for i, b := range boxes {
		if b.typ != want[i] {
			t.Fatalf("box %d is %q, want %q", i, b.typ, want[i])
		}
	}

	// Each fragment must decode back to the NAL unit that produced it.
	raw := out.Bytes()
	off := int(be32(raw[0:]))   // ftyp size
	off += int(be32(raw[off:])) // moov size
	for i, nal := range nals {
		if off >= len(raw) {
			t.Fatalf("fragment %d: ran out of data", i)
		}
		moofSize := int(be32(raw[off:]))
		mdatSize := int(be32(raw[off+moofSize:]))
		info, err := parseFragment(raw[off : off+moofSize+mdatSize])
		if err != nil {
			t.Fatalf("fragment %d: %v", i, err)
		}
		if info.seq != i+1 {
			t.Fatalf("fragment %d seq=%d, want %d", i, info.seq, i+1)
		}
		if info.mediaLen != len(nal)-4 {
			t.Fatalf("fragment %d mediaLen=%d, want %d",
				i, info.mediaLen, len(nal)-4)
		}
		off += moofSize + mdatSize
	}
	if off != len(raw) {
		t.Fatalf("trailing bytes: consumed %d of %d", off, len(raw))
	}
}

// TestWriteMOOVBoxes checks that the ftyp/moov initialization segment is
// structurally complete: every box the browser needs to decode is present.
func TestWriteMOOVBoxes(t *testing.T) {
	var out bytes.Buffer
	writeFTYP(&out)
	writeMOOV(&out, videoWidth, videoHeight)

	moov, ok := find(out.Bytes(), "moov")
	if !ok {
		t.Fatal("missing moov")
	}
	for _, typ := range []string{"mvhd", "trak", "mvex"} {
		if _, ok := find(moov.body, typ); !ok {
			t.Fatalf("moov missing %s", typ)
		}
	}
	trak, _ := find(moov.body, "trak")
	for _, typ := range []string{"tkhd", "mdia"} {
		if _, ok := find(trak.body, typ); !ok {
			t.Fatalf("trak missing %s", typ)
		}
	}
}

// TestWriteFTYPToFile keeps the original intent of the test: write a playable
// file for manual inspection. It writes into the test's temporary directory so
// it never depends on checked-in media.
func TestWriteFTYPToFile(t *testing.T) {
	dst, err := os.Create(filepath.Join(t.TempDir(), "acai.mp4"))
	if nil != err {
		t.Fatal(err)
	}
	defer dst.Close()

	writeFTYP(dst)
	writeMOOV(dst, videoWidth, videoHeight)

	for n := 1; n <= 10; n++ {
		typ := byte(nalTypeNonIDRCodedSlice)
		if n == 1 {
			typ = nalTypeIDRCodedSlice
		}
		nal := makeNAL(typ, byte(n))
		writeMOOF(dst, n, nal)
		writeMDAT(dst, nal)
	}
}
