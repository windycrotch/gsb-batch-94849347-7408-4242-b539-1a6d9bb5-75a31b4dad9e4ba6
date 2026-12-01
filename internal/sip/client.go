package sip

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ClientConfig holds the configuration for a SIP client.
type ClientConfig struct {
	LocalAddr  string       // local bind address (e.g. "0.0.0.0:0")
	ServerAddr *net.UDPAddr // SIP server address
	Username   string
	Password   string
	Domain     string // SIP domain (e.g. "pbx.local")
}

// Client is a SIP UA client that can send REGISTER and other requests,
// and receive incoming requests (INVITE, BYE, etc.).
type Client struct {
	conn   *Conn
	tm     *TransactionManager
	cfg    ClientConfig
	cseq   atomic.Int64
	callID string // persistent Call-ID for REGISTER

	mu         sync.Mutex
	onIncoming func(*Message)
	branch     string // last transaction branch (for ReadResponse)
	closed     bool
}

// NewClient creates a new SIP client, binding to LocalAddr.
func NewClient(cfg ClientConfig) (*Client, error) {
	conn, err := Listen("udp", cfg.LocalAddr)
	if err != nil {
		return nil, err
	}
	tm := NewTransactionManager(conn)
	c := &Client{
		conn:   conn,
		tm:     tm,
		cfg:    cfg,
		callID: generateBranch(), // reuse random generator for a unique Call-ID
	}
	c.cseq.Store(0)
	return c, nil
}

// LocalAddr returns the local address the client is bound to.
func (c *Client) LocalAddr() net.Addr {
	return c.conn.LocalAddr()
}

// Close shuts down the client. It is idempotent: concurrent or repeated calls
// do nothing after the first. The transaction manager stops (releasing every
// blocked SendRegister with ErrTransactionStopped) before the connection is
// closed, guaranteeing no further REGISTER or auth retry is transmitted.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	c.tm.Stop()
	return c.conn.Close()
}

// OnIncoming registers a callback for incoming SIP requests.
// The callback receives the parsed request message.
func (c *Client) OnIncoming(fn func(*Message)) {
	c.mu.Lock()
	c.onIncoming = fn
	c.mu.Unlock()
	c.tm.OnRequest(func(msg *Message, addr net.Addr) {
		c.mu.Lock()
		cb := c.onIncoming
		c.mu.Unlock()
		if cb != nil {
			cb(msg)
		}
	})
}

// SendRegister sends a REGISTER request and returns its final result.
//
// It handles a 401 digest challenge exactly once: the retried REGISTER carries
// an Authorization header built from the challenge and its result (success,
// rejection, timeout, or shutdown) is what the caller receives. Provisional
// responses (1xx) preceding the challenge/final response are consumed rather
// than mistaken for the final answer.
//
// Guarantees:
//   - If the WWW-Authenticate header cannot be parsed, no retry is sent and
//     the original 401 is returned.
//   - The retry uses a fresh branch and an incremented CSeq (buildRequest).
//   - Every branch created by this call is removed from the transaction
//     table on return, on every path (success, auth failure, timeout, close).
//   - If the client is closed while waiting, or before the retry is sent, the
//     call returns ErrTransactionStopped promptly and sends nothing further.
//
// Returns (final response code, WWW-Authenticate header or reason phrase, error).
func (c *Client) SendRegister(ctx context.Context) (int, string, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, "", ErrTransactionStopped
	}
	c.mu.Unlock()

	// First REGISTER (no credentials).
	req := c.buildRequest("REGISTER", "sip:"+c.cfg.Domain, nil)
	resp, err := c.tm.SendCtx(ctx, req, c.cfg.ServerAddr)
	if err != nil {
		// SendCtx already removed the branch.
		return 0, "", err
	}
	// SendCtx generated the Via branch on req; read it after the send so the
	// cleanup below targets the real pending transaction.
	firstBranch := req.ViaBranch()
	// The transaction stays pending while we drain provisionals; make sure it
	// is removed on every exit path.
	defer c.tm.RemoveTx(firstBranch)

	// Consume provisional responses (100 Trying, 180 ...) until a final one.
	resp, err = c.waitFinal(ctx, firstBranch, resp)
	if err != nil {
		return 0, "", err
	}

	// Final response that is not a digest challenge: it is the registration
	// result as-is.
	if resp.StatusCode != 401 {
		return resp.StatusCode, resp.Reason, nil
	}

	// 401: parse the challenge. An unparseable challenge means we must not
	// emit an unauthenticated retry — hand the original 401 back.
	authHdr := resp.Header("WWW-Authenticate")
	ch, err := ParseChallenge(authHdr)
	if err != nil {
		return 401, authHdr, nil
	}

	// Re-check shutdown after processing the challenge: never send a retry on
	// a closed connection, and give the waiting caller a definite error.
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, "", ErrTransactionStopped
	}

	creds := &Credentials{
		Username: c.cfg.Username,
		Password: c.cfg.Password,
	}
	authVal := BuildAuthorization(ch, creds, "REGISTER", "sip:"+c.cfg.Domain)

	// Authenticated retry: fresh branch, incremented CSeq (buildRequest).
	retry := c.buildRequest("REGISTER", "sip:"+c.cfg.Domain, map[string]string{
		"Authorization": authVal,
	})
	retryResp, err := c.tm.SendCtx(ctx, retry, c.cfg.ServerAddr)
	if err != nil {
		// SendCtx already removed the retry branch.
		return 0, "", err
	}
	retryBranch := retry.ViaBranch()
	defer c.tm.RemoveTx(retryBranch)

	// The retry's result is the final registration result — drain any
	// provisionals it produced as well.
	retryResp, err = c.waitFinal(ctx, retryBranch, retryResp)
	if err != nil {
		return 0, "", err
	}
	return retryResp.StatusCode, retryResp.Reason, nil
}

// waitFinal consumes responses for branch until a final (>=200) response is
// reached, the context is canceled, or the transaction manager stops.
// The first response may already be final, in which case it is returned
// unchanged. The branch remains registered with the caller (SendRegister owns
// its removal via defer).
func (c *Client) waitFinal(ctx context.Context, branch string, first *Message) (*Message, error) {
	resp := first
	for resp.StatusCode < 200 {
		next, err := c.tm.ReadResponseCtx(ctx, branch)
		if err != nil {
			return nil, err
		}
		resp = next
	}
	return resp, nil
}

// SendKeepalive sends a CRLF NAT keepalive packet to the server.
func (c *Client) SendKeepalive() error {
	return c.conn.Send([]byte("\r\n\r\n"), c.cfg.ServerAddr)
}

// buildRequest creates a SIP request with standard headers.
func (c *Client) buildRequest(method, requestURI string, extraHeaders map[string]string) *Message {
	seq := c.cseq.Add(1)
	localAddr := c.conn.LocalAddr().(*net.UDPAddr)

	msg := &Message{
		Method:     method,
		RequestURI: requestURI,
	}

	fromTag := generateBranch()[:8]
	msg.SetHeader("From", fmt.Sprintf("<sip:%s@%s>;tag=%s",
		c.cfg.Username, c.cfg.Domain, fromTag))
	msg.SetHeader("To", fmt.Sprintf("<sip:%s@%s>",
		c.cfg.Username, c.cfg.Domain))
	msg.SetHeader("Call-ID", c.callID)
	msg.SetHeader("CSeq", fmt.Sprintf("%d %s", seq, method))
	msg.SetHeader("Contact", fmt.Sprintf("<sip:%s@%s:%d>",
		c.cfg.Username, localAddr.IP.String(), localAddr.Port))
	msg.SetHeader("Max-Forwards", "70")
	msg.SetHeader("User-Agent", "xphone")

	for k, v := range extraHeaders {
		msg.SetHeader(k, v)
	}

	return msg
}

// contextTimeout extracts the remaining time from a context deadline,
// capped at maxTimeout. Returns maxTimeout if the context has no deadline.
func contextTimeout(ctx context.Context, maxTimeout time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < maxTimeout {
			return remaining
		}
	}
	return maxTimeout
}
