package sip

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// convergeServer is a minimal UDP SIP server for the convergence tests. It
// tracks the most recent sender address so a response helper can always reply
// to the last request without touching production code.
type convergeServer struct {
	conn     *Conn
	lastAddr net.Addr
}

func newConvergeServer(t *testing.T) *convergeServer {
	t.Helper()
	conn, err := Listen("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &convergeServer{conn: conn}
}

func (s *convergeServer) addr() *net.UDPAddr {
	return s.conn.LocalAddr().(*net.UDPAddr)
}

// readRequest receives one datagram, parses it, and remembers its source.
func (s *convergeServer) readRequest(t *testing.T) *Message {
	t.Helper()
	data, addr, err := s.conn.Receive(2 * time.Second)
	if err != nil {
		t.Errorf("server Receive() error: %v", err)
		return nil
	}
	s.lastAddr = addr
	msg, err := Parse(data)
	if err != nil {
		t.Errorf("server Parse() error: %v", err)
		return nil
	}
	return msg
}

// reply sends a response echoing the request's dialog headers.
func (s *convergeServer) reply(t *testing.T, req *Message, code int, reason string, extra map[string]string) {
	t.Helper()
	resp := &Message{StatusCode: code, Reason: reason}
	resp.SetHeader("Via", req.Header("Via"))
	resp.SetHeader("From", req.Header("From"))
	resp.SetHeader("To", req.Header("To"))
	resp.SetHeader("Call-ID", req.Header("Call-ID"))
	resp.SetHeader("CSeq", req.Header("CSeq"))
	for k, v := range extra {
		resp.SetHeader(k, v)
	}
	if err := s.conn.Send(resp.Bytes(), s.lastAddr); err != nil {
		t.Errorf("server Send() error: %v", err)
	}
}

func (s *convergeServer) challenge(t *testing.T, req *Message, nonce string) {
	t.Helper()
	s.reply(t, req, 401, "Unauthorized", map[string]string{
		"WWW-Authenticate": `Digest realm="asterisk",nonce="` + nonce + `",algorithm=MD5`,
	})
}

// expectSilence fails if any datagram arrives within d.
func (s *convergeServer) expectSilence(t *testing.T, d time.Duration, what string) {
	t.Helper()
	if _, _, err := s.conn.Receive(d); err == nil {
		t.Errorf("%s: unexpected datagram received", what)
	}
}

// branchServer is a demultiplexing test server for concurrent flows. Each
// distinct client source address gets its own stateful flow, so interleaved
// datagrams from several transactions/clients are answered on their own Via
// branches and can never cross into another flow.
type branchServer struct {
	conn *Conn
	mu   sync.Mutex
	// flow[sourceAddr] = number of REGISTERs seen from that client.
	flows map[string]int
	// firstCSeq[sourceAddr] = CSeq number of the flow's initial REGISTER.
	firstCSeq map[string]int
	// answerKeys are source addresses answered 200 in modeAnswerKeyed.
	answerKeys map[string]bool
	// mode selects the canned response sequence per flow.
	mode branchServerMode
	stop chan struct{}
}

type branchServerMode int

const (
	modeAuthAll     branchServerMode = iota // every flow: 401 then 200 on retry
	modeAnswerKeyed                         // answer flows whose source addr is in answerKeys
)

func newBranchServer(t *testing.T, mode branchServerMode) *branchServer {
	t.Helper()
	conn, err := Listen("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	s := &branchServer{
		conn:       conn,
		flows:      make(map[string]int),
		firstCSeq:  make(map[string]int),
		answerKeys: make(map[string]bool),
		mode:       mode,
		stop:       make(chan struct{}),
	}
	t.Cleanup(func() {
		close(s.stop)
		conn.Close()
	})
	go s.serve(t)
	return s
}

// answerKeyed marks client's source address as one that receives 200 OK.
func (s *branchServer) answerKeyed(client *Client) {
	s.mu.Lock()
	s.answerKeys[client.LocalAddr().String()] = true
	s.mu.Unlock()
}

func (s *branchServer) addr() *net.UDPAddr {
	return s.conn.LocalAddr().(*net.UDPAddr)
}

func (s *branchServer) serve(t *testing.T) {
	for {
		data, addr, err := s.conn.Receive(500 * time.Millisecond)
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
			}
			continue
		}
		msg, perr := Parse(data)
		if perr != nil {
			continue
		}
		key := addr.String()

		s.mu.Lock()
		s.flows[key]++
		n := s.flows[key]
		mode := s.mode
		answer := s.answerKeys[key]

		// On an auth flow, validate the retry against the initial request.
		if mode == modeAuthAll && n == 2 {
			cseq, method := msg.CSeq()
			if method != "REGISTER" {
				t.Errorf("retry CSeq method = %q, want REGISTER", method)
			}
			if cseq <= s.firstCSeq[key] {
				t.Errorf("retry CSeq %d must be greater than initial %d", cseq, s.firstCSeq[key])
			}
			if msg.Header("Authorization") == "" {
				t.Error("authenticated retry missing Authorization header")
			}
		}
		if n == 1 {
			cseq, _ := msg.CSeq()
			s.firstCSeq[key] = cseq
		}
		s.mu.Unlock()

		switch mode {
		case modeAnswerKeyed:
			if answer {
				s.respond(t, msg, addr, 200, "OK", nil)
			}
			// Unkeyed flows stay silent.
		case modeAuthAll:
			if n == 1 {
				s.challenge(t, msg, addr, "nonce-"+key)
			} else {
				s.respond(t, msg, addr, 200, "OK", nil)
			}
		}
	}
}

// flowCount reports how many datagrams a given client source has sent.
func (s *branchServer) flowCount(client *Client) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flows[client.LocalAddr().String()]
}

func (s *branchServer) respond(t *testing.T, req *Message, addr net.Addr, code int, reason string, extra map[string]string) {
	t.Helper()
	resp := &Message{StatusCode: code, Reason: reason}
	resp.SetHeader("Via", req.Header("Via"))
	resp.SetHeader("From", req.Header("From"))
	resp.SetHeader("To", req.Header("To"))
	resp.SetHeader("Call-ID", req.Header("Call-ID"))
	resp.SetHeader("CSeq", req.Header("CSeq"))
	for k, v := range extra {
		resp.SetHeader(k, v)
	}
	if err := s.conn.Send(resp.Bytes(), addr); err != nil {
		t.Errorf("server Send() error: %v", err)
	}
}

func (s *branchServer) challenge(t *testing.T, req *Message, addr net.Addr, nonce string) {
	t.Helper()
	s.respond(t, req, addr, 401, "Unauthorized", map[string]string{
		"WWW-Authenticate": `Digest realm="asterisk",nonce="` + nonce + `",algorithm=MD5`,
	})
}

func newBranchClient(t *testing.T, srv *branchServer, user string) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{
		LocalAddr:  "127.0.0.1:0",
		ServerAddr: srv.addr(),
		Username:   user,
		Password:   "test",
		Domain:     "pbx.local",
	})
	if err != nil {
		t.Fatalf("NewClient() error: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func newConvergeClient(t *testing.T, srv *convergeServer) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{
		LocalAddr:  "127.0.0.1:0",
		ServerAddr: srv.addr(),
		Username:   "1001",
		Password:   "test",
		Domain:     "pbx.local",
	})
	if err != nil {
		t.Fatalf("NewClient() error: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// assertNoPending fails if the transaction table still holds any branch.
func assertNoPending(t *testing.T, tm *TransactionManager, where string) {
	t.Helper()
	tm.mu.Lock()
	n := len(tm.pending)
	tm.mu.Unlock()
	if n != 0 {
		t.Errorf("%s: transaction table has %d residual branch(es), want 0", where, n)
	}
}

// assertBranchGone fails if a specific branch remains in the table.
func assertBranchGone(t *testing.T, tm *TransactionManager, branch, where string) {
	t.Helper()
	tm.mu.Lock()
	_, ok := tm.pending[branch]
	tm.mu.Unlock()
	if ok {
		t.Errorf("%s: branch %s still present in transaction table", where, branch)
	}
}

// waitForPending blocks until the table holds n transactions or the deadline.
func waitForPending(t *testing.T, tm *TransactionManager, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		tm.mu.Lock()
		got := len(tm.pending)
		tm.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	tm.mu.Lock()
	got := len(tm.pending)
	tm.mu.Unlock()
	t.Fatalf("pending count = %d, want %d", got, n)
}

// TestRegister_AuthRetryCarriesCredentialsAndIncrementsCSeq covers:
// 401 -> authenticated retry must carry Authorization matching the challenge,
// must use an incremented CSeq, the retry's 200 is the final result, and no
// branch residue remains for either transaction.
func TestRegister_AuthRetryCarriesCredentialsAndIncrementsCSeq(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	const nonce = "nonce-abc"
	var firstReq, retryReq *Message
	go func() {
		firstReq = srv.readRequest(t)
		srv.challenge(t, firstReq, nonce)
		retryReq = srv.readRequest(t)
		srv.reply(t, retryReq, 200, "OK", nil)
	}()

	code, _, err := c.SendRegister(context.Background())
	if err != nil {
		t.Fatalf("SendRegister() error: %v", err)
	}
	if code != 200 {
		t.Fatalf("final code = %d, want 200 (retry result must be the final result)", code)
	}

	auth := retryReq.Header("Authorization")
	if auth == "" {
		t.Fatal("authenticated retry missing Authorization header")
	}
	if !strings.Contains(auth, `realm="asterisk"`) || !strings.Contains(auth, `nonce="`+nonce+`"`) {
		t.Errorf("Authorization does not match challenge: %s", auth)
	}

	seq1, m1 := firstReq.CSeq()
	seq2, m2 := retryReq.CSeq()
	if m1 != "REGISTER" || m2 != "REGISTER" {
		t.Errorf("CSeq methods = %q, %q, want REGISTER", m1, m2)
	}
	if seq2 <= seq1 {
		t.Errorf("retry CSeq = %d, must be greater than first CSeq %d", seq2, seq1)
	}

	assertNoPending(t, c.tm, "after successful auth registration")
}

// TestRegister_AuthFailureReturnsRetryResult: when the authenticated retry is
// itself rejected (403), that code is the final result and the table is clean.
func TestRegister_AuthFailureReturnsRetryResult(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	go func() {
		first := srv.readRequest(t)
		srv.challenge(t, first, "nonce1")
		retry := srv.readRequest(t)
		if retry.Header("Authorization") == "" {
			t.Error("retry missing Authorization header")
		}
		srv.reply(t, retry, 403, "Forbidden", nil)
	}()

	code, _, err := c.SendRegister(context.Background())
	if err != nil {
		t.Fatalf("SendRegister() error: %v", err)
	}
	if code != 403 {
		t.Errorf("final code = %d, want 403 (retry result must be the final result)", code)
	}
	assertNoPending(t, c.tm, "after failed auth registration")
}

// TestRegister_UnparseableChallengeReturns401WithoutRetry covers the auth
// boundary: a challenge header that cannot be parsed must surface the original
// 401 and must not trigger any retry request.
func TestRegister_UnparseableChallengeReturns401WithoutRetry(t *testing.T) {
	cases := map[string]string{
		"empty header":      "",
		"non-digest scheme": `Basic realm="asterisk"`,
		"missing nonce":     `Digest realm="asterisk",algorithm=MD5`,
		"missing realm":     `Digest nonce="abc123",algorithm=MD5`,
	}
	for name, hdr := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newConvergeServer(t)
			c := newConvergeClient(t, srv)

			go func() {
				req := srv.readRequest(t)
				srv.reply(t, req, 401, "Unauthorized", map[string]string{
					"WWW-Authenticate": hdr,
				})
			}()

			code, returnedHdr, err := c.SendRegister(context.Background())
			if err != nil {
				t.Fatalf("SendRegister() error: %v", err)
			}
			if code != 401 {
				t.Errorf("code = %d, want original 401", code)
			}
			if returnedHdr != hdr {
				t.Errorf("returned header = %q, want original %q", returnedHdr, hdr)
			}

			// No retry request may be sent after the unparseable challenge.
			srv.expectSilence(t, 150*time.Millisecond, "after unparseable challenge")
			assertNoPending(t, c.tm, "after unparseable challenge")
		})
	}
}

// TestRegister_RetryTimeoutReturnsErrorAndCleansUp: the first REGISTER gets a
// 401 but the authenticated retry is never answered. The caller must receive a
// definite error rather than hang, and no branch may remain.
func TestRegister_RetryTimeoutReturnsErrorAndCleansUp(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	go func() {
		req := srv.readRequest(t)
		srv.challenge(t, req, "nonce-to")
		// Retry is received but never answered.
		srv.readRequest(t)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	start := time.Now()
	code, _, err := c.SendRegister(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error on retry timeout, got code %d", code)
	}
	if elapsed > 2*time.Second {
		t.Errorf("call hung for %v, should return promptly on timeout", elapsed)
	}
	if !errors.Is(err, ErrTransactionTimeout) && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a timeout/deadline error", err)
	}
	assertNoPending(t, c.tm, "after retry timeout")
}

// TestRegister_FirstTimeoutReturnsErrorAndCleansUp: no answer at all — the
// initial transaction times out, caller gets an error, table stays empty.
func TestRegister_FirstTimeoutReturnsErrorAndCleansUp(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, _, err := c.SendRegister(ctx)
	if !errors.Is(err, ErrTransactionTimeout) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want timeout/deadline error", err)
	}
	assertNoPending(t, c.tm, "after first-attempt timeout")
}

// TestRegister_CloseWhileWaitingUnblocksAndLeavesNoResidue: closing the client
// while a REGISTER awaits its response must unblock the call immediately with
// ErrTransactionStopped, drop every pending branch, and send no further
// REGISTER/auth retry.
func TestRegister_CloseWhileWaitingUnblocksAndLeavesNoResidue(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	got := make(chan error, 1)
	go func() {
		_, _, err := c.SendRegister(context.Background())
		got <- err
	}()

	// Wait until the first REGISTER is actually in flight (server saw it).
	srv.readRequest(t)

	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	select {
	case err := <-got:
		if !errors.Is(err, ErrTransactionStopped) {
			t.Errorf("err = %v, want ErrTransactionStopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked SendRegister did not return after Close()")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v to unblock after Close(), want prompt return", d)
	}
	assertNoPending(t, c.tm, "after close")
	srv.expectSilence(t, 150*time.Millisecond, "after close")
}

// TestRegister_CloseBetweenChallengeAndRetrySendsNoRetry: the 401 arrives, then
// the client is closed before the retry is transmitted. The call must fail with
// a definite error and leave no branch behind. The "no write after Close"
// guarantee itself is covered deterministically at the Conn layer by
// TestConn_SendAfterCloseEmitsNothing; here the authoritative gate is the
// closed re-check that runs before the retry can be registered/sent.
func TestRegister_CloseBetweenChallengeAndRetrySendsNoRetry(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	got := make(chan error, 1)
	go func() {
		_, _, err := c.SendRegister(context.Background())
		got <- err
	}()

	first := srv.readRequest(t)
	srv.challenge(t, first, "nz")

	// Close immediately: once it returns the connection cannot be written to,
	// and the transaction manager is stopped.
	if err := c.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	select {
	case err := <-got:
		if !errors.Is(err, ErrTransactionStopped) {
			t.Errorf("err = %v, want ErrTransactionStopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendRegister did not return after Close()")
	}
	assertNoPending(t, c.tm, "after close between challenge and retry")
}

// TestConn_SendAfterCloseEmitsNothing deterministically proves the post-close
// contract: once Close has returned, Send fails with net.ErrClosed and emits no
// datagram onto the wire (a witness conn receives nothing).
func TestConn_SendAfterCloseEmitsNothing(t *testing.T) {
	sender, err := Listen("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen sender: %v", err)
	}
	witness, err := Listen("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen witness: %v", err)
	}
	defer witness.Close()

	if err := sender.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent: a second Close must not error.
	if err := sender.Close(); err != nil {
		t.Errorf("second Close() error: %v", err)
	}

	if err := sender.Send([]byte("REGISTER"), witness.LocalAddr()); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Send after Close err = %v, want net.ErrClosed", err)
	}
	if _, _, err := witness.Receive(150 * time.Millisecond); err == nil {
		t.Fatal("witness received a datagram from a closed sender")
	}
}

// TestRegister_ProvisionalThenChallengeStillAuthenticates: a 100 Trying before
// the 401 must not be mistaken for the final answer; the client must still run
// the digest retry and return the retry's final code.
func TestRegister_ProvisionalThenChallengeStillAuthenticates(t *testing.T) {
	srv := newConvergeServer(t)
	c := newConvergeClient(t, srv)

	go func() {
		// Initial REGISTER: 100 Trying, then 401 challenge.
		first := srv.readRequest(t)
		srv.reply(t, first, 100, "Trying", nil)
		srv.challenge(t, first, "prov-nonce")

		// Retry: 100 Trying then 200 OK.
		retry := srv.readRequest(t)
		if retry.Header("Authorization") == "" {
			t.Error("retry missing Authorization")
		}
		srv.reply(t, retry, 100, "Trying", nil)
		srv.reply(t, retry, 200, "OK", nil)
	}()

	code, _, err := c.SendRegister(context.Background())
	if err != nil {
		t.Fatalf("SendRegister() error: %v", err)
	}
	if code != 200 {
		t.Errorf("final code = %d, want 200", code)
	}
	assertNoPending(t, c.tm, "after provisional+auth flow")
}

// TestRegister_ConcurrentCallsIsolateResponses: two registrations on separate
// clients run concurrently. The server deterministically answers client 1 and
// stays silent toward client 2. Each call must get its own outcome — the
// answered one succeeds, the other times out — proving responses are delivered
// only to the matching branch and one call's timeout cannot affect the other.
func TestRegister_ConcurrentCallsIsolateResponses(t *testing.T) {
	srv := newBranchServer(t, modeAnswerKeyed)
	c1 := newBranchClient(t, srv, "1001")
	c2 := newBranchClient(t, srv, "1002")
	// c1 is answered 200; c2 receives nothing.
	srv.answerKeyed(c1)

	type outcome struct {
		code int
		err  error
	}
	res1 := make(chan outcome, 1)
	res2 := make(chan outcome, 1)

	go func() {
		code, _, err := c1.SendRegister(context.Background())
		res1 <- outcome{code, err}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		code, _, err := c2.SendRegister(ctx)
		res2 <- outcome{code, err}
	}()

	var o2 outcome
	select {
	case o2 = <-res2:
	case <-time.After(2 * time.Second):
		t.Fatal("silent-flow call did not return")
	}
	if !errors.Is(o2.err, ErrTransactionTimeout) && !errors.Is(o2.err, context.DeadlineExceeded) {
		t.Errorf("silent flow: err=%v code=%d, want timeout", o2.err, o2.code)
	}

	var o1 outcome
	select {
	case o1 = <-res1:
	case <-time.After(2 * time.Second):
		t.Fatal("answered-flow call did not return (likely got cross-wired to the other branch)")
	}
	if o1.err != nil || o1.code != 200 {
		t.Errorf("answered flow: code=%d err=%v, want 200/nil", o1.code, o1.err)
	}

	assertNoPending(t, c1.tm, "client 1 after concurrent registrations")
	assertNoPending(t, c2.tm, "client 2 after concurrent registrations")
}

// TestRegister_TwoConcurrentAuthFlowsDoNotCrossBranches: both clients face a
// 401 and complete with 200 via authenticated retries. Each caller must only
// receive responses for its own branches, every retry must carry Authorization
// with an incremented CSeq, and both tables end clean.
func TestRegister_TwoConcurrentAuthFlowsDoNotCrossBranches(t *testing.T) {
	srv := newBranchServer(t, modeAuthAll)
	c1 := newBranchClient(t, srv, "2001")
	c2 := newBranchClient(t, srv, "2002")

	const calls = 2
	clients := []*Client{c1, c2}
	var wg sync.WaitGroup
	errs := make([]error, calls)
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		go func(idx int) {
			defer wg.Done()
			code, _, err := clients[idx].SendRegister(context.Background())
			if err == nil && code != 200 {
				err = errors.New("expected 200 final code")
			}
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("call %d error: %v", i, err)
		}
		// Exactly two datagrams per flow: initial REGISTER + auth retry.
		if got := srv.flowCount(clients[i]); got != 2 {
			t.Errorf("client %d sent %d requests, want 2 (initial + one retry)", i, got)
		}
		assertNoPending(t, clients[i].tm, "after concurrent auth flow")
	}
}

// TestTransaction_SendCtxCancelUnblocksAndRemovesBranch: context cancellation
// must unblock a waiting transaction promptly and remove its branch.
func TestTransaction_SendCtxCancelUnblocksAndRemovesBranch(t *testing.T) {
	client, server := newTestPair(t)
	defer client.Close()
	defer server.Close()

	tm := NewTransactionManager(client)
	defer tm.Stop()

	req := &Message{Method: "REGISTER", RequestURI: "sip:pbx.local"}
	req.SetHeader("Call-ID", "cancel@local")
	req.SetHeader("CSeq", "1 REGISTER")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := tm.SendCtx(ctx, req, server.LocalAddr().(*net.UDPAddr))
		done <- err
	}()

	waitForPending(t, tm, 1)
	branch := req.ViaBranch()

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendCtx did not unblock on context cancel")
	}
	assertBranchGone(t, tm, branch, "after ctx cancel")
}

// TestTransaction_StopUnblocksBlockedSend: Stop must release a blocked Send
// immediately with ErrTransactionStopped and empty the table.
func TestTransaction_StopUnblocksBlockedSend(t *testing.T) {
	client, server := newTestPair(t)
	defer client.Close()
	defer server.Close()

	tm := NewTransactionManager(client)

	req := &Message{Method: "REGISTER", RequestURI: "sip:pbx.local"}
	req.SetHeader("Call-ID", "stop-unblock@local")
	req.SetHeader("CSeq", "1 REGISTER")

	done := make(chan error, 1)
	go func() {
		_, err := tm.Send(req, server.LocalAddr().(*net.UDPAddr), 5*time.Second)
		done <- err
	}()

	waitForPending(t, tm, 1)

	start := time.Now()
	tm.Stop()
	select {
	case err := <-done:
		if !errors.Is(err, ErrTransactionStopped) {
			t.Errorf("err = %v, want ErrTransactionStopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Send did not return after Stop()")
	}
	if time.Since(start) > time.Second {
		t.Error("Stop() did not unblock Send promptly")
	}
	assertNoPending(t, tm, "after Stop()")
}

// TestTransaction_SendAfterStopDoesNotRegister: a Send attempted after Stop
// must fail without inserting any branch.
func TestTransaction_SendAfterStopDoesNotRegister(t *testing.T) {
	client, server := newTestPair(t)
	defer client.Close()
	defer server.Close()

	tm := NewTransactionManager(client)
	tm.Stop()

	req := &Message{Method: "REGISTER", RequestURI: "sip:pbx.local"}
	req.SetHeader("Call-ID", "after-stop@local")
	req.SetHeader("CSeq", "1 REGISTER")

	if _, err := tm.SendCtx(context.Background(), req, server.LocalAddr().(*net.UDPAddr)); !errors.Is(err, ErrTransactionStopped) {
		t.Errorf("err = %v, want ErrTransactionStopped", err)
	}
	assertNoPending(t, tm, "Send after Stop")
}
