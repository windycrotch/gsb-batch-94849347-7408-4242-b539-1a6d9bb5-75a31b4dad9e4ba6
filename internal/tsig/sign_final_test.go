// Copyright (c) 2026 Andrea Oliveti All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tsig

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aoliveti/kdns/internal/dns"
)

// buildFinalizedResponse packs a minimal question-only DNS response (the shape of an RRL slip)
// and returns the buffer plus its wire length.
func buildFinalizedResponse(buf []byte, id uint16, tc bool, name string) int {
	binary.BigEndian.PutUint16(buf[0:2], id)
	flags := uint16(0x8400) // QR=1, AA=1, NOERROR
	if tc {
		flags |= 0x0200
	}
	binary.BigEndian.PutUint16(buf[2:4], flags)
	binary.BigEndian.PutUint16(buf[4:6], 1) // QDCOUNT=1
	binary.BigEndian.PutUint16(buf[6:8], 0)
	binary.BigEndian.PutUint16(buf[8:10], 0)
	binary.BigEndian.PutUint16(buf[10:12], 0)

	offset := 12
	qWire := dns.EncodeDomainName(name)
	copy(buf[offset:], qWire)
	offset += len(qWire)
	binary.BigEndian.PutUint16(buf[offset:offset+2], uint16(dns.TypeA))
	offset += 2
	binary.BigEndian.PutUint16(buf[offset:offset+2], uint16(dns.ClassIN))
	offset += 2
	return offset
}

func TestTSIG_SignFinal_AuthenticatesExactWireBytes(t *testing.T) {
	t.Parallel()

	key := Key{
		Name:      "slip-key.",
		Algorithm: HMACSHA256,
		Secret:    []byte("slip-shared-secret"),
	}
	now := time.Now()

	// Request MAC from the inbound signed query, as the UDP transport would carry forward.
	queryWire := buildSignedQuery(t, "example.com", dns.TypeA, key, now)
	reqRec, _, err := Extract(queryWire)
	require.NoError(t, err)

	buf := make([]byte, 4096)
	finalLen := buildFinalizedResponse(buf, 0x4242, true, "example.com")

	signedLen, err := SignFinal(buf, finalLen, finalLen, reqRec.MAC, key, 0, now)
	require.NoError(t, err)
	assert.Greater(t, signedLen, finalLen)

	// The emitted packet parses with exactly one additional record: the TSIG RR.
	rec, unsigned, err := Extract(buf[:signedLen])
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "slip-key.", rec.Name)
	assert.Equal(t, uint16(0x4242), rec.OriginalID)
	assert.Len(t, unsigned, finalLen)
	assert.NotZero(t, binary.BigEndian.Uint16(buf[2:4])&0x0200, "TC bit must remain set in the signed packet")

	// The MAC must verify against the exact finalized bytes (header counts, TC bit, question).
	code, verifyErr := VerifyResponse(unsigned, reqRec.MAC, rec, key, now)
	require.NoError(t, verifyErr)
	assert.Zero(t, code)

	// Tampering with any finalized byte must invalidate the signature.
	buf[3] ^= 0x02 // flip a flag bit inside the hashed region
	_, tamperedUnsigned, extractErr := Extract(buf[:signedLen])
	require.NoError(t, extractErr)
	code, _ = VerifyResponse(tamperedUnsigned, reqRec.MAC, rec, key, now)
	assert.Equal(t, dns.TSIGErrBadSig, code)
}

func TestTSIG_SignFinal_ReusesBufferWithoutResidue(t *testing.T) {
	t.Parallel()

	key := Key{
		Name:      "reuse-key.",
		Algorithm: HMACSHA256,
		Secret:    []byte("reuse-secret"),
	}
	now := time.Now()

	buf := make([]byte, 4096)
	// Poison the whole buffer to simulate a recycled allocation carrying previous-packet bytes.
	for i := range buf {
		buf[i] = 0xAB
	}

	finalLen := buildFinalizedResponse(buf, 0x1111, true, "example.com")
	// Poison again the region beyond the finalized message (answer/TSIG bytes of a prior packet).
	for i := finalLen; i < len(buf); i++ {
		buf[i] = 0xCD
	}

	signedLen, err := SignFinal(buf, finalLen, finalLen, nil, key, 0, now)
	require.NoError(t, err)

	// Every byte outside the emitted packet must be zeroed: no residual octets can leak.
	for i := signedLen; i < len(buf); i++ {
		assert.Zero(t, buf[i], "stale byte at offset %d", i)
	}
	// The gap region between message and TSIG is empty here (writeOffset==finalLen); verify
	// the emitted packet itself is self-verifying.
	rec, unsigned, err := Extract(buf[:signedLen])
	require.NoError(t, err)
	require.NotNil(t, rec)
	code, verifyErr := VerifyResponse(unsigned, nil, rec, key, now)
	require.NoError(t, verifyErr)
	assert.Zero(t, code)
}

func TestTSIG_SignFinal_DistinctOffsetScrubsGapAndHashesFinalizedMessage(t *testing.T) {
	t.Parallel()

	key := Key{
		Name:      "gap-key.",
		Algorithm: HMACSHA256,
		Secret:    []byte("gap-secret"),
	}
	now := time.Now()

	buf := make([]byte, 4096)
	finalLen := buildFinalizedResponse(buf, 0x2222, true, "example.com")

	// Emulate stale bytes between the finalized message and where the new TSIG RR gets written.
	// Distinct offsets only occur when a longer prior packet was truncated in place; the gap is
	// not part of any DNS section, so it must be erased rather than exposed on the wire.
	writeOffset := finalLen + 24
	for i := finalLen; i < writeOffset; i++ {
		buf[i] = 0x77
	}

	// Snapshot the exact finalized bytes covered by the MAC (signing later increments ARCount
	// in the shared header, mirroring the payload-without-TSIG view returned by Extract).
	signedPayload := append([]byte(nil), buf[:finalLen]...)

	signedLen, err := SignFinal(buf, finalLen, writeOffset, nil, key, 0, now)
	require.NoError(t, err)
	assert.Greater(t, signedLen, writeOffset)

	// The whole region between the hashed message and the record must have been erased.
	for i := finalLen; i < writeOffset; i++ {
		assert.Zero(t, buf[i], "gap byte at offset %d", i)
	}

	// Reconstruct the verifier view: the MAC covers only buf[:finalLen], while the TSIG RR
	// itself starts at writeOffset. Parse it directly since zero-gap bytes are not a DNS section.
	rec, err := unpackRecordAt(buf, writeOffset, signedLen)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "gap-key.", rec.Name)
	assert.Equal(t, uint16(0x2222), rec.OriginalID)

	code, verifyErr := VerifyResponse(signedPayload, nil, rec, key, now)
	require.NoError(t, verifyErr)
	assert.Zero(t, code)

	// And the ARCount in the emitted header reflects the attached record.
	assert.Equal(t, uint16(1), binary.BigEndian.Uint16(buf[10:12]))
}

// unpackRecordAt parses a single TSIG RR located at [start,end) without walking DNS sections.
func unpackRecordAt(buf []byte, start, end int) (*Record, error) {
	keyName, next, err := dns.UnpackDomainName(buf, start)
	if err != nil {
		return nil, err
	}
	if next+10 > end {
		return nil, ErrMalformedTSIG
	}
	qType := binary.BigEndian.Uint16(buf[next : next+2])
	qClass := binary.BigEndian.Uint16(buf[next+2 : next+4])
	ttl := binary.BigEndian.Uint32(buf[next+4 : next+8])
	rdLen := int(binary.BigEndian.Uint16(buf[next+8 : next+10]))
	next += 10
	if dns.Type(qType) != dns.TypeTSIG || dns.Class(qClass) != dns.ClassANY || ttl != 0 {
		return nil, ErrMalformedTSIG
	}
	if next+rdLen != end {
		return nil, ErrMalformedTSIG
	}
	return unpackTSIGRecord(buf, next, next+rdLen, keyName)
}

func TestTSIG_SignFinal_InvalidInputsAndCapacity(t *testing.T) {
	t.Parallel()

	key := Key{Name: "k.", Algorithm: HMACSHA256, Secret: []byte("s")}
	now := time.Now()

	t.Run("RejectsOffsetBeforeSignedLength", func(t *testing.T) {
		t.Parallel()
		buf := make([]byte, 512)
		n := buildFinalizedResponse(buf, 1, true, "example.com")
		_, err := SignFinal(buf, n, n-1, nil, key, 0, now)
		require.Error(t, err)
	})

	t.Run("RejectsOffsetBeyondBuffer", func(t *testing.T) {
		t.Parallel()
		buf := make([]byte, 512)
		n := buildFinalizedResponse(buf, 1, true, "example.com")
		_, err := SignFinal(buf, n, len(buf)+1, nil, key, 0, now)
		require.Error(t, err)
	})

	t.Run("ReportsCapacityErrorWithoutWritingSignature", func(t *testing.T) {
		t.Parallel()
		buf := make([]byte, 64)
		n := buildFinalizedResponse(buf, 1, true, "example.com")
		newLen, err := SignFinal(buf, n, n, nil, key, 0, now)
		require.Error(t, err)
		assert.Equal(t, n, newLen)
		assert.Equal(t, uint16(0), binary.BigEndian.Uint16(buf[10:12]), "ARCount must stay untouched on failure")
	})

	t.Run("RejectsSubHeaderSignedPayload", func(t *testing.T) {
		t.Parallel()
		buf := make([]byte, 512)
		_, err := SignFinal(buf, 8, 8, nil, key, 0, now)
		require.Error(t, err)
	})
}
