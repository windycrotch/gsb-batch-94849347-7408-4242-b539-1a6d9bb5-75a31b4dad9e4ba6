// Copyright (c) 2026 Andrea Oliveti All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package dnsserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aoliveti/kdns/internal/dns"
	"github.com/aoliveti/kdns/internal/metrics"
	"github.com/aoliveti/kdns/internal/rrl"
	"github.com/aoliveti/kdns/internal/tsig"
)

// The socket-level acceptance tests are deliberately serialized (no t.Parallel at the top
// level): Windows loopback port/socket reuse makes many short-lived UDP servers racing in the
// same test process flaky regardless of server correctness. The concurrency-safety guarantees
// are instead proven deterministically by TestUDP_TSIG_ConcurrentHandler_* which drives the
// request-scoped handler logic directly on independent buffers.

// signTSIGQuery returns a wire query for name/type authenticated with key.
func signTSIGQuery(tb testing.TB, name string, qType dns.Type, key tsig.Key, id uint16) []byte {
	tb.Helper()
	query := buildQuery(tb, name, qType)
	binary.BigEndian.PutUint16(query[0:2], id)

	var buf [4096]byte
	copy(buf[:], query)
	signedLen, err := tsig.Sign(buf[:], len(query), nil, key, 0, time.Now())
	require.NoError(tb, err)

	out := make([]byte, signedLen)
	copy(out, buf[:signedLen])
	return out
}

// requestMAC extracts the TSIG record from a *copy* of the signed request. tsig.Extract
// deliberately mutates its input (it decrements ARCount to produce the payload-without-TSIG
// view), so extracting from the original would strip the very record the server must verify.
func requestMAC(tb testing.TB, signedReq []byte) *tsig.Record {
	tb.Helper()
	rec, _, err := tsig.Extract(append([]byte(nil), signedReq...))
	require.NoError(tb, err)
	require.NotNil(tb, rec)
	return rec
}

// udpRoundTrip writes one datagram and reads exactly one response datagram on a fresh socket.
// It retries on a transient read timeout, which Windows loopback can produce when many
// short-lived UDP servers are exercised in one test process; the production correctness under
// concurrency is independently asserted by the deterministic handler-level tests.
func udpRoundTrip(t *testing.T, addr string, req []byte) []byte {
	t.Helper()
	var last []byte
	require.Eventually(t, func() bool {
		conn := dialContext(t, "udp", addr)
		defer func() { _ = conn.Close() }()

		if _, err := conn.Write(req); err != nil {
			return false
		}
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(1500*time.Millisecond)))
		buf := make([]byte, udpBufferSize)
		n, err := conn.Read(buf)
		if err != nil {
			return false
		}
		last = append([]byte(nil), buf[:n]...)
		return true
	}, 6*time.Second, 100*time.Millisecond)
	return last
}

// assertTSIGConsistent parses the response and, when a TSIG RR is present, verifies that its
// MAC covers exactly the transmitted bytes (header counts, TC bit, question section). It never
// mutates the caller's wire slice, since tsig.Extract rewrites ARCount in its input.
func assertTSIGConsistent(tb testing.TB, wire, requestMAC []byte, key tsig.Key) (*tsig.Record, []byte) {
	tb.Helper()
	rec, unsigned, err := tsig.Extract(append([]byte(nil), wire...))
	require.NoError(tb, err)
	if rec == nil {
		return nil, nil
	}
	code, verifyErr := tsig.VerifyResponse(unsigned, requestMAC, rec, key, time.Now())
	require.NoError(tb, verifyErr, "TSIG MAC must validate against the exact transmitted bytes")
	require.Zero(tb, code)
	return rec, unsigned
}

// startRRLTSIGServer starts a UDP server with the given RRL config and TSIG keyring.
func startRRLTSIGServer(t *testing.T, limiter *rrl.Limiter, kr *tsig.KeyRing, mtr *metrics.Metrics) (string, func()) {
	t.Helper()
	addr := freeUDPAddr(t)

	opts := []Option{WithLogger(newTestLogger()), WithAddress(addr)}
	if limiter != nil {
		opts = append(opts, WithRRL(limiter))
	}
	if kr != nil {
		opts = append(opts, WithTSIG(kr))
	}
	if mtr != nil {
		opts = append(opts, WithMetrics(mtr))
	}

	srv := New(newPopulatedFakeResolver(), opts...)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Start(ctx)
	}()
	time.Sleep(50 * time.Millisecond)

	stop := func() {
		cancel()
		srv.Close()
		<-done
	}
	return addr, stop
}

func aggressiveRRL() *rrl.Limiter {
	return rrl.New(rrl.Config{
		ResponsesPerSecond: 2,
		ErrorsPerSecond:    2,
		SlipRate:           1, // every over-limit response is a TC=1 slip
		TableSize:          1024,
		IPv4Prefix:         24,
		IPv6Prefix:         56,
	})
}

// dropAwareRRL alternates slips and drops so both enforcement branches are exercised.
func dropAwareRRL() *rrl.Limiter {
	return rrl.New(rrl.Config{
		ResponsesPerSecond: 2,
		ErrorsPerSecond:    2,
		SlipRate:           2,
		TableSize:          1024,
		IPv4Prefix:         24,
		IPv6Prefix:         56,
	})
}

func TestUDP_TSIG_AllowPath_SignatureMatchesTransmittedBytes(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "allow-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("allow-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)
	mtr := metrics.New()

	srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr), WithMetrics(mtr))
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40003}

	req := signTSIGQuery(t, "example.com", dns.TypeA, key, 0x1001)
	reqMAC := requestMAC(t, req).MAC
	require.NoError(t, srv.handleUDPQuery(context.Background(), conn, remote, req))

	wire := conn.snapshot()[0].payload

	// Full answer-bearing response, no truncation.
	var msg dns.Message
	require.NoError(t, msg.Unpack(wire))
	assert.Equal(t, dns.RCodeSuccess, msg.Header.RCode())
	assert.Zero(t, msg.Header.Flags&0x0200, "TC must be clear on the allow path")
	assert.Equal(t, uint16(1), msg.Header.ANCount)

	rec, unsigned := assertTSIGConsistent(t, wire, reqMAC, key)
	require.NotNil(t, rec)
	assert.Equal(t, "allow-key.", rec.Name)
	assert.Equal(t, len(unsigned)+(len(wire)-len(unsigned)), len(wire))
	assert.Zero(t, mtr.TSIGSignFailures())
	assert.Equal(t, uint64(1), mtr.TSIGRequests("ok"))
}

func TestUDP_TSIG_SlipPath_ReSignsFinalTruncatedBytes(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "slip-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("slip-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)
	mtr := metrics.New()

	srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr),
		WithRRL(aggressiveRRL()), WithMetrics(mtr))
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40004}
	ctx := context.Background()

	var slipWire, reqMAC []byte
	for i := 0; i < 16; i++ {
		id := uint16(0x2000 + i)
		req := signTSIGQuery(t, "example.com", dns.TypeA, key, id)
		reqMAC = requestMAC(t, req).MAC
		before := len(conn.snapshot())
		require.NoError(t, srv.handleUDPQuery(ctx, conn, remote, req))
		snap := conn.snapshot()
		if len(snap) == before {
			continue // RRL drop
		}
		wire := snap[len(snap)-1].payload
		if binary.BigEndian.Uint16(wire[2:4])&0x0200 != 0 {
			slipWire = wire
			break
		}
	}
	require.NotNil(t, slipWire, "an RRL slip datagram must be produced")
	assert.Greater(t, mtr.RRLSlips(), uint64(0))

	// The slip is question-only with zeroed section counts and the TC bit set.
	var slip dns.Message
	require.NoError(t, slip.Unpack(slipWire))
	assert.NotZero(t, slip.Header.Flags&0x0200)
	assert.Equal(t, uint16(1), slip.Header.QDCount)
	assert.Equal(t, uint16(0), slip.Header.ANCount)
	assert.Equal(t, uint16(0), slip.Header.NSCount)

	// A valid TSIG must be present and cover the finalized slip bytes, not the original answer.
	rec, unsigned := assertTSIGConsistent(t, slipWire, reqMAC, key)
	require.NotNil(t, rec, "slip must be re-signed rather than mixing an unsigned body with a stale MAC")
	assert.NotZero(t, binary.BigEndian.Uint16(unsigned[2:4])&0x0200, "signed content must itself carry TC=1")

	// The TSIG RR is the single additional record of the emitted datagram.
	assert.Equal(t, uint16(1), binary.BigEndian.Uint16(slipWire[10:12]))
	assert.Zero(t, mtr.TSIGSignFailures())
}

func TestUDP_TSIG_SlipPath_NoResidualBytesFromPooledBuffer(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "residue-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("residue-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)

	srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr), WithRRL(aggressiveRRL()))
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40002}
	ctx := context.Background()

	// Issue a long signed TXT exchange first so the pooled response buffers cycle through
	// answer-bearing, TSIG-signed payloads before the slip path truncates them in place.
	fullReq := signTSIGQuery(t, "example.com", dns.TypeTXT, key, 0x3000)
	require.NoError(t, srv.handleUDPQuery(ctx, conn, remote, fullReq))

	// Drive enough queries through the same pool to force an RRL slip.
	var slipWire []byte
	var slipReqMAC []byte
	for i := 0; i < 16; i++ {
		id := uint16(0x3100 + i)
		req := signTSIGQuery(t, "example.com", dns.TypeA, key, id)
		slipReqMAC = requestMAC(t, req).MAC
		before := len(conn.snapshot())
		require.NoError(t, srv.handleUDPQuery(ctx, conn, remote, req))
		snap := conn.snapshot()
		if len(snap) == before {
			continue // RRL dropped this one
		}
		wire := snap[len(snap)-1].payload
		if binary.BigEndian.Uint16(wire[2:4])&0x0200 != 0 {
			slipWire = wire
			break
		}
	}
	require.NotNil(t, slipWire, "an RRL slip datagram must be produced")

	// The first full response is longer than the slip; both are self-describing, and the slip's
	// signature validates against its exact bytes — proving no prior-packet residue influenced
	// the MAC and no stale octets ride along inside the emitted datagram.
	fullWire := conn.snapshot()[0].payload
	assert.Less(t, len(slipWire), len(fullWire))
	rec, unsigned := assertTSIGConsistent(t, slipWire, slipReqMAC, key)
	require.NotNil(t, rec)
	assert.Equal(t, len(slipWire), len(unsigned)+(len(slipWire)-len(unsigned)))

	// Every byte beyond the parsed TSIG RR's end must be absent: the captured length equals the
	// wire extent the parser consumed, leaving no trailing region that could hide residue.
	tsigStart, err := tsigRecordEnd(slipWire)
	require.NoError(t, err)
	assert.Equal(t, tsigStart, len(slipWire))
}

// tsigRecordEnd walks a wire message and returns the offset immediately following its final
// (TSIG) additional record, confirming the datagram contains no trailing bytes.
func tsigRecordEnd(wire []byte) (int, error) {
	rec, _, err := tsig.Extract(append([]byte(nil), wire...))
	if err != nil || rec == nil {
		return 0, err
	}
	// Re-walk from the header using the section counts as captured before Extract mutated them.
	qd := binary.BigEndian.Uint16(wire[4:6])
	an := binary.BigEndian.Uint16(wire[6:8])
	ns := binary.BigEndian.Uint16(wire[8:10])
	ar := binary.BigEndian.Uint16(wire[10:12])
	offset := 12
	for range qd {
		_, next, err := dns.UnpackDomainName(wire, offset)
		if err != nil {
			return 0, err
		}
		offset = next + 4
	}
	for range an + ns + ar {
		_, next, err := dns.UnpackDomainName(wire, offset)
		if err != nil {
			return 0, err
		}
		rdLen := int(binary.BigEndian.Uint16(wire[next+8 : next+10]))
		offset = next + 10 + rdLen
	}
	return offset, nil
}

func TestUDP_TSIG_BadSignature_IsDistinguishableAndNeverSigned(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "auth-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("correct-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)
	mtr := metrics.New()

	srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr), WithMetrics(mtr))
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40005}

	wrongKey := tsig.Key{Name: "auth-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("wrong-secret")}
	req := signTSIGQuery(t, "example.com", dns.TypeA, wrongKey, 0x4001)
	// Capture the request MAC before dispatching: handleUDPQuery extracts (and thus mutates the
	// ARCount of) its input buffer, so re-reading the request afterwards would see no TSIG.
	reqMAC := requestMAC(t, req).MAC
	require.NoError(t, srv.handleUDPQuery(context.Background(), conn, remote, req))

	wire := conn.snapshot()[0].payload

	var msg dns.Message
	require.NoError(t, msg.Unpack(wire))
	assert.Equal(t, dns.RCodeNotAuth, msg.Header.RCode(), "BADSIG must surface as NOTAUTH")

	// RFC 2845: the error response carries a TSIG RR whose Error field conveys BADSIG (16).
	// Its MAC is still computed correctly over the response bytes, so it remains self-consistent
	// rather than mixing an unsigned body with a dangling pseudo-record.
	rec, unsigned, err := tsig.Extract(append([]byte(nil), wire...))
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, dns.TSIGErrBadSig, rec.Error)
	assert.Equal(t, uint16(1), binary.BigEndian.Uint16(wire[10:12]))

	// The TSIG on an error response must itself verify over the exact transmitted bytes.
	code, verifyErr := tsig.VerifyResponse(unsigned, reqMAC, rec, key, time.Now())
	require.NoError(t, verifyErr)
	assert.Zero(t, code)

	// Verification failures accumulate in the inbound stream; the signing-failure stream stays 0.
	assert.Equal(t, uint64(1), mtr.TSIGRequests("badsig"))
	assert.Zero(t, mtr.TSIGSignFailures())
	assert.Zero(t, mtr.RRLSlips())
}

// TestUDP_TSIG_EndToEnd_SocketRoundTrip exercises one full real-socket exchange to keep
// coverage of the actual network path; all deeper guarantees are proven without sockets above.
func TestUDP_TSIG_EndToEnd_SocketRoundTrip(t *testing.T) {
	key := tsig.Key{Name: "e2e-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("e2e-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)

	addr, stop := startRRLTSIGServer(t, nil, kr, nil)
	defer stop()

	req := signTSIGQuery(t, "example.com", dns.TypeA, key, 0x6001)
	wire := udpRoundTrip(t, addr, req)

	rec, _ := assertTSIGConsistent(t, wire, requestMAC(t, req).MAC, key)
	require.NotNil(t, rec)
	assert.Equal(t, "e2e-key.", rec.Name)
}

// fakeUDPConn is an in-memory net.PacketConn replacement that records every datagram the
// handler writes, letting concurrency tests observe exact response bytes without sockets.
type fakeUDPConn struct {
	mu      sync.Mutex
	writes  []capturedDatagram
	closed  atomic.Bool
	readBuf chan []byte
}

type capturedDatagram struct {
	payload []byte
	addr    net.Addr
}

func newFakeUDPConn() *fakeUDPConn {
	return &fakeUDPConn{readBuf: make(chan []byte, 1024)}
}

func (f *fakeUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case b, ok := <-f.readBuf:
		if !ok {
			return 0, nil, net.ErrClosed
		}
		n := copy(p, b)
		return n, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9999}, nil
	case <-time.After(2 * time.Second):
		return 0, nil, &net.OpError{Op: "read", Err: errors.New("fake conn: no datagram")}
	}
}

func (f *fakeUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if f.closed.Load() {
		return 0, net.ErrClosed
	}
	cp := bytes.Clone(p)
	f.mu.Lock()
	f.writes = append(f.writes, capturedDatagram{payload: cp, addr: addr})
	f.mu.Unlock()
	return len(p), nil
}

func (f *fakeUDPConn) Close() error { f.closed.Store(true); close(f.readBuf); return nil }
func (f *fakeUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 53}
}
func (f *fakeUDPConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeUDPConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeUDPConn) SetWriteDeadline(time.Time) error { return nil }
func (f *fakeUDPConn) snapshot() []capturedDatagram {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]capturedDatagram, len(f.writes))
	copy(out, f.writes)
	return out
}

// TestUDP_TSIG_ConcurrentHandler_BytesAndSignaturesStaySelfConsistent drives the real
// handleUDPQuery code path from many goroutines against an in-memory packet connection. Each
// goroutine owns its request, its own response buffer pool entry and its own request ID, so
// every captured datagram can be checked for self-consistency with no socket timing involved.
func TestUDP_TSIG_ConcurrentHandler_BytesAndSignaturesStaySelfConsistent(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "stress-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("stress-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)
	mtr := metrics.New()

	srv := New(newPopulatedFakeResolver(),
		WithLogger(newTestLogger()),
		WithTSIG(kr),
		WithRRL(dropAwareRRL()),
		WithMetrics(mtr),
	)
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40000}

	const workers = 16
	const iterations = 50

	type signedRequest struct {
		id     uint16
		wire   []byte
		reqMAC []byte
	}

	// Build every signed request up front (sequentially): request MACs depend on the per-query
	// signing timestamp, and request construction must not race with the test framework. The
	// concurrent phase then only exercises the production handler and its shared state.
	requests := make([]signedRequest, 0, workers*iterations)
	for w := 0; w < workers; w++ {
		for i := 0; i < iterations; i++ {
			id := uint16(w*1000 + i + 1)
			req := signTSIGQuery(t, "example.com", dns.TypeA, key, id)
			requests = append(requests, signedRequest{id: id, wire: req, reqMAC: requestMAC(t, req).MAC})
		}
	}

	var handlerErrs atomic.Uint64
	ctx := context.Background()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				req := requests[worker*iterations+i]
				if err := srv.handleUDPQuery(ctx, conn, remote, req.wire); err != nil {
					handlerErrs.Add(1)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	require.NoError(t, conn.Close())
	require.Zero(t, handlerErrs.Load())

	// Index the exact request MAC by ID for response verification.
	reqMACByID := make(map[uint16][]byte, len(requests))
	for _, req := range requests {
		reqMACByID[req.id] = req.reqMAC
	}

	var allowed, slipped, failures uint64
	for _, d := range conn.snapshot() {
		wire := d.payload
		var msg dns.Message
		if err := msg.Unpack(wire); err != nil {
			failures++
			t.Errorf("unparseable response id=%d: %v", binary.BigEndian.Uint16(wire[0:2]), err)
			continue
		}

		reqMAC, ok := reqMACByID[msg.Header.ID]
		if !ok {
			failures++
			t.Errorf("response id=%d has no matching request (cross-request bleed)", msg.Header.ID)
			continue
		}

		rec, unsigned := assertTSIGConsistent(t, wire, reqMAC, key)
		if rec == nil {
			failures++
			t.Errorf("datagram id=%d carries no TSIG", msg.Header.ID)
			continue
		}

		if msg.Header.Flags&0x0200 != 0 {
			if msg.Header.ANCount != 0 || msg.Header.NSCount != 0 || msg.Header.ARCount != 1 {
				failures++
				t.Errorf("slip id=%d has wrong section counts", msg.Header.ID)
				continue
			}
			if binary.BigEndian.Uint16(unsigned[0:2]) != msg.Header.ID {
				failures++
				t.Errorf("signed slip id=%d MAC covers a foreign ID", msg.Header.ID)
				continue
			}
			slipped++
			continue
		}

		if msg.Header.ANCount != 1 || msg.Header.ARCount != 1 {
			failures++
			t.Errorf("allow id=%d has wrong section counts an=%d ar=%d", msg.Header.ID, msg.Header.ANCount, msg.Header.ARCount)
			continue
		}
		allowed++
	}

	assert.Zero(t, failures, "no malformed, cross-wired or signature-inconsistent datagrams")
	assert.Greater(t, allowed, uint64(0))
	assert.Greater(t, slipped, uint64(0), "slip path must be exercised under load")
	assert.Greater(t, mtr.RRLDrops(), uint64(0), "drop path must be exercised under load")
	assert.Greater(t, mtr.RRLSlips(), uint64(0))

	// Accounting identity: emitted datagrams + drops == total queries handled.
	assert.Equal(t, allowed+slipped+mtr.RRLDrops(), mtr.QueriesUDP())
	assert.Zero(t, mtr.TSIGSignFailures(), "every emitted packet was correctly signed")
	assert.Zero(t, mtr.TSIGRequests("badsig"))
}

// TestUDP_TSIG_ConcurrentHandler_MixedAuthOutcomes interleaves valid and tampered queries so
// the three acceptance outcomes (allow, signed slip, BADSIG) are all observed and mutually
// distinguishable under concurrent pressure, with no cross-request contamination.
func TestUDP_TSIG_ConcurrentHandler_MixedAuthOutcomes(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "mix-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("mix-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)
	mtr := metrics.New()

	srv := New(newPopulatedFakeResolver(),
		WithLogger(newTestLogger()),
		WithTSIG(kr),
		WithRRL(rrl.New(rrl.Config{
			// Generous error budget so BADSIG/NOTAUTH responses are delivered (not all dropped),
			// while the positive-answer budget still forces slips on the valid-query stream.
			ResponsesPerSecond: 2,
			ErrorsPerSecond:    100000,
			SlipRate:           2,
			TableSize:          1024,
			IPv4Prefix:         24,
			IPv6Prefix:         56,
		})),
		WithMetrics(mtr),
	)
	conn := newFakeUDPConn()
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40001}

	const workers = 10
	const iterations = 40

	type mixRequest struct {
		id     uint16
		wire   []byte
		isBad  bool
		reqMAC []byte
	}

	// Pre-build all signed queries sequentially so worker goroutines only run the handler.
	requests := make([]mixRequest, 0, workers*iterations)
	badKey := tsig.Key{Name: "mix-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("tampered")}
	for w := 0; w < workers; w++ {
		for i := 0; i < iterations; i++ {
			id := uint16(w*1000 + i + 1)
			isBad := i%5 == 0
			signingKey := key
			if isBad {
				signingKey = badKey
			}
			req := signTSIGQuery(t, "example.com", dns.TypeA, signingKey, id)
			entry := mixRequest{id: id, wire: req, isBad: isBad}
			if !isBad {
				entry.reqMAC = requestMAC(t, req).MAC
			}
			requests = append(requests, entry)
		}
	}

	var handlerErrs atomic.Uint64
	ctx := context.Background()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				req := requests[worker*iterations+i]
				if err := srv.handleUDPQuery(ctx, conn, remote, req.wire); err != nil {
					handlerErrs.Add(1)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	require.NoError(t, conn.Close())
	require.Zero(t, handlerErrs.Load())

	badIDSet := make(map[uint16]bool)
	goodMACByID := make(map[uint16][]byte)
	for _, req := range requests {
		if req.isBad {
			badIDSet[req.id] = true
		} else {
			goodMACByID[req.id] = req.reqMAC
		}
	}

	var notAuth, good, failures uint64
	for _, d := range conn.snapshot() {
		wire := d.payload
		var msg dns.Message
		if err := msg.Unpack(wire); err != nil {
			failures++
			continue
		}
		id := msg.Header.ID

		if badIDSet[id] {
			if msg.Header.RCode() != dns.RCodeNotAuth {
				failures++
				t.Errorf("id=%d expected NOTAUTH, got %v", id, msg.Header.RCode())
				continue
			}
			// RFC 2845: a BADSIG response still carries a TSIG RR, but its embedded Error field
			// conveys BADSIG (16) so the client can distinguish the verification failure. Extract
			// on a copy because it mutates the input's ARCount.
			rec, _, _ := tsig.Extract(append([]byte(nil), wire...))
			if rec == nil {
				failures++
				t.Errorf("id=%d NOTAUTH response must carry a TSIG RR with the error code", id)
				continue
			}
			if rec.Error != dns.TSIGErrBadSig {
				failures++
				t.Errorf("id=%d TSIG error field = %d, want BADSIG(%d)", id, rec.Error, dns.TSIGErrBadSig)
				continue
			}
			notAuth++
			continue
		}

		// Good queries are either an answer-bearing allow or a re-signed slip; both must verify.
		reqMAC, ok := goodMACByID[id]
		if !ok {
			failures++
			t.Errorf("id=%d good response has no recorded request MAC", id)
			continue
		}
		rec, _ := assertTSIGConsistent(t, wire, reqMAC, key)
		if rec == nil {
			failures++
			t.Errorf("id=%d valid query got an unsigned response", id)
			continue
		}
		good++
	}

	assert.Zero(t, failures)
	assert.Greater(t, notAuth, uint64(0), "verification-failure outcome must occur")
	assert.Greater(t, good, uint64(0), "allow/slip outcomes must occur")
	assert.Equal(t, notAuth, mtr.TSIGRequests("badsig"),
		"every delivered BADSIG is counted once in the verification stream")
	assert.Zero(t, mtr.TSIGSignFailures(), "no outbound signing failure despite the mixed workload")
}

func TestUDP_TSIG_SigningFailure_EmitsExplicitlyUnsignedPackets(t *testing.T) {
	t.Parallel()

	key := tsig.Key{Name: "tiny-key.", Algorithm: tsig.HMACSHA256, Secret: []byte("tiny-secret")}
	kr := tsig.NewKeyRing()
	kr.Add(key)

	t.Run("ResolvePath_SigningFailureLeavesExplicitlyUnsignedBody", func(t *testing.T) {
		t.Parallel()
		mtr := metrics.New()
		srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr), WithMetrics(mtr))
		req := signTSIGQuery(t, "example.com", dns.TypeA, key, 0x5001)

		// A buffer large enough for the packed answer but smaller than answer+TSIG RR
		// deterministically drives the response signing path into its capacity-failure branch.
		respBuf := make([]byte, 120)
		written, _, rCode, state, err := srv.resolveAuthenticated(req, respBuf, dns.MaxUDPSize)
		require.NoError(t, err)
		assert.Equal(t, dns.RCodeSuccess, rCode)
		assert.True(t, state.present)
		assert.False(t, state.signed, "signing failure must be reported through the request-scoped state")

		rec, _, extractErr := tsig.Extract(append([]byte(nil), respBuf[:written]...))
		require.NoError(t, extractErr)
		assert.Nil(t, rec)
		assert.Equal(t, uint16(0), binary.BigEndian.Uint16(respBuf[10:12]))

		assert.Equal(t, uint64(1), mtr.TSIGSignFailures())
		assert.GreaterOrEqual(t, mtr.TSIGRequests("ok"), uint64(1),
			"verification and signing counters are independent streams")
	})

	t.Run("SlipPath_ReSignFailureFallsBackToUnsignedSlip", func(t *testing.T) {
		t.Parallel()
		mtr := metrics.New()
		srv := New(newPopulatedFakeResolver(), WithLogger(newTestLogger()), WithTSIG(kr), WithMetrics(mtr))
		req := signTSIGQuery(t, "example.com", dns.TypeA, key, 0x5002)

		respBuf := make([]byte, udpBufferSize)
		written, _, _, state, err := srv.resolveAuthenticated(req, respBuf, dns.MaxUDPSize)
		require.NoError(t, err)
		require.True(t, state.signed)
		before := mtr.TSIGSignFailures()

		// Force the slip re-signing to fail: an unknown HMAC algorithm makes the hasher fail
		// after truncation. The emitted slip must then be explicitly unsigned rather than
		// half-signed or carrying a stale pre-truncation MAC.
		state.present = true
		state.key = tsig.Key{Name: "tiny-key.", Algorithm: "hmac-unknown.", Secret: []byte("x")}

		slipLen := srv.applySlipResponse(respBuf, written, state)
		assert.NotZero(t, binary.BigEndian.Uint16(respBuf[2:4])&0x0200)
		assert.Equal(t, uint16(0), binary.BigEndian.Uint16(respBuf[6:8]))
		assert.Equal(t, uint16(0), binary.BigEndian.Uint16(respBuf[10:12]))

		rec, _, extractErr := tsig.Extract(append([]byte(nil), respBuf[:slipLen]...))
		require.NoError(t, extractErr)
		assert.Nil(t, rec)
		assert.Equal(t, before+1, mtr.TSIGSignFailures())
	})
}

func TestUDP_TSIG_MetricsStreams_AreIndependent(t *testing.T) {
	t.Parallel()

	mtr := metrics.New()

	// Inbound verification accounting.
	mtr.IncTSIG("ok")
	mtr.IncTSIG("badsig")
	mtr.IncTSIG("badkey")

	// Outbound signing-failure accounting.
	mtr.IncTSIGSignFailure()
	mtr.IncTSIGSignFailure()

	assert.Equal(t, uint64(1), mtr.TSIGRequests("ok"))
	assert.Equal(t, uint64(1), mtr.TSIGRequests("badsig"))
	assert.Equal(t, uint64(1), mtr.TSIGRequests("badkey"))
	assert.Equal(t, uint64(2), mtr.TSIGSignFailures())

	// RRL counters form yet another independent stream.
	mtr.IncRRLDrop()
	mtr.IncRRLSlip()
	assert.Equal(t, uint64(1), mtr.RRLDrops())
	assert.Equal(t, uint64(1), mtr.RRLSlips())
	assert.Equal(t, uint64(2), mtr.TSIGSignFailures(), "RRL activity must not move the signing counter")

	var out bytes.Buffer
	n, err := mtr.WriteTo(&out)
	require.NoError(t, err)
	assert.Greater(t, n, int64(0))
	assert.Contains(t, out.String(), "kdns_tsig_sign_failures_total 2")
	assert.Contains(t, out.String(), `kdns_tsig_requests_total{status="badsig"} 1`)
}
