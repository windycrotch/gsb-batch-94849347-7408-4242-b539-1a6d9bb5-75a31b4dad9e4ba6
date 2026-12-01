// Copyright (c) 2026 Andrea Oliveti All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tsig

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/aoliveti/kdns/internal/dns"
)

// Sign appends an authenticated TSIG signature RR to a DNS response buffer and updates ARCount.
func Sign(respBuf []byte, respLen int, reqMAC []byte, key Key, tsigErr uint16, now time.Time) (int, error) {
	return signAt(respBuf, respLen, respLen, reqMAC, key, tsigErr, now)
}

// SignFinal authenticates a fully finalized DNS wire message and appends its TSIG record.
//
// Unlike Sign, which assumes the signature is appended immediately after the signed bytes,
// SignFinal supports messages whose wire layout was finalized before signing (for example an
// RRL slip response truncated in place, where the end of the message precedes stale bytes left
// in the buffer). The HMAC always covers exactly respBuf[:signedLen] — the actual bytes that
// will be transmitted — while the TSIG RR is written starting at writeOffset.
//
// ARCount in the finalized header is incremented by one, every byte between the end of the
// signed message and the TSIG record (plus the unused capacity beyond the new end) is zeroed,
// guaranteeing that no residual bytes from a previously pooled buffer can reach the wire or
// influence a subsequent parse. On error the buffer content beyond signedLen must be
// considered undefined; callers must discard any earlier signature instead of transmitting it.
func SignFinal(respBuf []byte, signedLen, writeOffset int, reqMAC []byte, key Key, tsigErr uint16, now time.Time) (int, error) {
	if signedLen < 0 || writeOffset < signedLen || writeOffset > len(respBuf) {
		return signedLen, fmt.Errorf("tsig: invalid signing offsets signedLen=%d writeOffset=%d bufLen=%d", signedLen, writeOffset, len(respBuf))
	}
	return signAt(respBuf, signedLen, writeOffset, reqMAC, key, tsigErr, now)
}

// signAt computes the RFC 2845 response MAC over respBuf[:signedLen] and serializes the TSIG
// pseudo-record at respBuf[writeOffset:]. The two offsets differ only when stale bytes occupy
// the gap (see SignFinal); Sign always passes equal values.
func signAt(respBuf []byte, signedLen, writeOffset int, reqMAC []byte, key Key, tsigErr uint16, now time.Time) (int, error) {
	if signedLen < headerSize {
		return signedLen, fmt.Errorf("tsig: signed payload too short: %d bytes", signedLen)
	}

	algo := CanonicalAlgorithm(key.Algorithm)
	h, err := newHasher(algo, key.Secret)
	if err != nil {
		return signedLen, err
	}

	nowSec := max(now.Unix(), 0)
	timeSigned := uint64(nowSec)
	fudge := uint16(defaultFudge)

	// RFC 2845 §4.2: In responses, prepend the Request MAC to digest buffer.
	if len(reqMAC) > 0 {
		var reqMACLen [2]byte
		binary.BigEndian.PutUint16(reqMACLen[:], uint16(min(len(reqMAC), 65535)))
		h.Write(reqMACLen[:])
		h.Write(reqMAC)
	}

	h.Write(respBuf[:signedLen])

	var otherData []byte
	if tsigErr == dns.TSIGErrBadTime {
		otherData = make([]byte, 6)
		binary.BigEndian.PutUint16(otherData[0:2], uint16((timeSigned>>32)&0xFFFF))
		binary.BigEndian.PutUint32(otherData[2:6], uint32(timeSigned&0xFFFFFFFF))
	}

	keyName := CanonicalName(key.Name)
	writeTSIGVariables(h, keyName, algo, timeSigned, fudge, tsigErr, otherData)

	mac := h.Sum(nil)

	keyWire := dns.EncodeDomainName(keyName)
	algoWire := dns.EncodeDomainName(algo)

	rdataLen := len(algoWire) + 6 + 2 + 2 + len(mac) + 2 + 2 + 2 + len(otherData)
	totalRRLen := len(keyWire) + 2 + 2 + 4 + 2 + rdataLen

	if writeOffset+totalRRLen > len(respBuf) {
		return signedLen, fmt.Errorf("insufficient buffer space for TSIG response: needed %d, capacity %d", writeOffset+totalRRLen, len(respBuf))
	}

	// Erase any stale bytes between the finalized message and the new record (the gap created
	// when a previously longer packet was truncated in place), the record area itself, and the
	// full trailing capacity, so a reused pooled buffer can never leak previous-packet octets.
	clear(respBuf[signedLen:])

	offset := writeOffset
	copy(respBuf[offset:], keyWire)
	offset += len(keyWire)

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16(dns.TypeTSIG))
	offset += 2

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16(dns.ClassANY))
	offset += 2

	binary.BigEndian.PutUint32(respBuf[offset:offset+4], 0)
	offset += 4

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16(min(rdataLen, 65535)))
	offset += 2

	copy(respBuf[offset:], algoWire)
	offset += len(algoWire)

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16((timeSigned>>32)&0xFFFF))
	binary.BigEndian.PutUint32(respBuf[offset+2:offset+6], uint32(timeSigned&0xFFFFFFFF))
	offset += 6

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], fudge)
	offset += 2

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16(min(len(mac), 65535)))
	offset += 2
	copy(respBuf[offset:], mac)
	offset += len(mac)

	origID := binary.BigEndian.Uint16(respBuf[0:2])
	binary.BigEndian.PutUint16(respBuf[offset:offset+2], origID)
	offset += 2

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], tsigErr)
	offset += 2

	binary.BigEndian.PutUint16(respBuf[offset:offset+2], uint16(min(len(otherData), 65535)))
	offset += 2
	if len(otherData) > 0 {
		copy(respBuf[offset:], otherData)
		offset += len(otherData)
	}

	// Zero any unused tail beyond the record so the pooled buffer carries no residue at all.
	clear(respBuf[offset:])

	// The TSIG RR belongs to the Additional section of the message that was actually hashed.
	arCount := binary.BigEndian.Uint16(respBuf[10:12])
	binary.BigEndian.PutUint16(respBuf[10:12], arCount+1)

	return offset, nil
}
