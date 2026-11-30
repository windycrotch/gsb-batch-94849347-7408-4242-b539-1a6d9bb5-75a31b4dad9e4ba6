package main

import "errors"

// Minimal ISO BMFF inspection helpers, used by the -selftest harness and by
// tests. They read the same boxes bmff.go writes, so they double as a check
// that the writer produces well-formed fragments.

// box is a minimal ISO BMFF box view.
type box struct {
	typ  string
	body []byte
}

// parseBoxes splits b into top-level boxes. It fails if the sizes do not
// exactly tile the buffer, which would indicate a malformed fragment.
func parseBoxes(b []byte) ([]box, error) {
	var boxes []box
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, errors.New("truncated box header")
		}
		size := int(be32(b))
		typ := string(b[4:8])
		if size < 8 || size > len(b) {
			return nil, errors.New("bad box size")
		}
		boxes = append(boxes, box{typ: typ, body: b[8:size]})
		b = b[size:]
	}
	return boxes, nil
}

// find returns the first top-level box with the given type.
func find(b []byte, typ string) (box, bool) {
	boxes, err := parseBoxes(b)
	if err != nil {
		return box{}, false
	}
	for _, x := range boxes {
		if x.typ == typ {
			return x, true
		}
	}
	return box{}, false
}

// fragmentInfo is the decoded information from one moof+mdat fragment.
type fragmentInfo struct {
	seq        int    // mfhd sequence number
	decodeTime uint64 // tfdt base media decode time
	firstFlags uint32 // trun first sample flags
	isIDR      bool
	mediaLen   int // length of the sample in mdat
}

// parseFragment decodes a single moof+mdat pair as produced by the hub.
func parseFragment(b []byte) (fragmentInfo, error) {
	var info fragmentInfo

	boxes, err := parseBoxes(b)
	if err != nil {
		return info, err
	}
	if len(boxes) != 2 || boxes[0].typ != "moof" || boxes[1].typ != "mdat" {
		return info, errors.New("expected moof followed by mdat")
	}

	// moof -> mfhd
	mfhd, ok := find(boxes[0].body, "mfhd")
	if !ok || len(mfhd.body) < 8 {
		return info, errors.New("missing mfhd")
	}
	info.seq = int(be32(mfhd.body[4:8]))

	// moof -> traf -> tfdt, trun
	traf, ok := find(boxes[0].body, "traf")
	if !ok {
		return info, errors.New("missing traf")
	}
	tfdt, ok := find(traf.body, "tfdt")
	if !ok || len(tfdt.body) < 12 {
		return info, errors.New("missing tfdt")
	}
	info.decodeTime = be64(tfdt.body[4:12])

	trun, ok := find(traf.body, "trun")
	if !ok || len(trun.body) < 20 {
		return info, errors.New("missing trun")
	}
	info.firstFlags = be32(trun.body[12:16])

	// mdat body is [uint32 length][sample]
	mdat := boxes[1].body
	if len(mdat) < 4 {
		return info, errors.New("truncated mdat")
	}
	info.mediaLen = int(be32(mdat[:4]))
	if 4+info.mediaLen != len(mdat) {
		return info, errors.New("mdat length mismatch")
	}
	info.isIDR = mdat[4]&0x1f == nalTypeIDRCodedSlice

	return info, nil
}

func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func be64(b []byte) uint64 {
	return uint64(be32(b[:4]))<<32 | uint64(be32(b[4:8]))
}

// makeNAL builds an Annex B NAL unit of the given type with a payload byte so
// distinct frames are distinguishable.
func makeNAL(nalType byte, payload byte) []byte {
	return []byte{0, 0, 0, 1, nalType, payload}
}
