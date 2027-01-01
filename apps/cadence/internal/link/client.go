// Package link keeps the client's Cadence device link up: it dials through the
// shared SDK, performs the cadence.v2 hello/welcome handshake, reports the
// speaker's capabilities and forwards envelopes until the next reconnect.
package link

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/apps/cadence/internal/wire"
	"capsulad/sdk/websocket"
)

// Handler receives the link's lifecycle and every decoded envelope. Both run
// on the link's reader goroutine and must return promptly; a slow handler
// stalls the link.
type Handler interface {
	LinkChanged(up bool, generation uint64)
	Message(generation uint64, env *cadencev2.Envelope)
}

// ErrOffline means no link is up; the turn's send fails and the turn ends.
var ErrOffline = errors.New("link: not connected")

const (
	writeWait    = 5 * time.Second
	helloWait    = 10 * time.Second
	pingInterval = 20 * time.Second
	pongTimeout  = 10 * time.Second
	// protocol is the only device-link protocol this client speaks.
	protocol = 2
)

// Client owns the link. One Client serves one device.
type Client struct {
	dialer       Dialer
	log          *log.Logger
	handler      Handler
	version      string
	board        string
	report       *cadencev2.CapabilityReport
	hash         []byte
	capabilities Capabilities

	now func() time.Time
	rnd func() float64

	wake chan struct{}

	mu   sync.Mutex
	conn Conn
	// attempt cancels a dial or handshake in flight, so a settings change takes
	// effect immediately instead of after the connect deadline.
	attempt *linkAttempt
	// configGen grows on every Wake; a link installed after a Wake is discarded.
	configGen atomic.Uint64
	// connGen grows on every completed handshake. Every envelope and both
	// lifecycle events carry it, so the controller can discard a frame from a
	// connection that has already gone.
	connGen atomic.Uint64
}

type linkAttempt struct{ cancel context.CancelFunc }

// New builds the client. It computes the audio.output capability report and
// its hash once; both are immutable. version and board are advertised in
// Hello, and state supplies the output level at each handshake.
func New(d Dialer, logger *log.Logger, h Handler, version, board string) (*Client, error) {
	if logger == nil {
		logger = log.Default()
	}
	report := &cadencev2.CapabilityReport{Descriptors: []*cadencev2.Descriptor{audioOutputDescriptor()}}
	hash, err := wire.ReportHash(report)
	if err != nil {
		return nil, err
	}
	report.Hash = hash
	return &Client{
		dialer: d, log: logger, handler: h, version: version, board: board,
		report: report, hash: hash,
		now:  time.Now,
		rnd:  rand.Float64,
		wake: make(chan struct{}, 1),
	}, nil
}

type Capabilities interface {
	Descriptors() []*cadencev2.Descriptor
	States(context.Context) []*cadencev2.StateDelta
	Watch(context.Context, func(*cadencev2.Envelope) error)
	ApplyConfig(context.Context, *cadencev2.ConfigSet) *cadencev2.ConfigApplied
	DispatchMedia(context.Context, *cadencev2.CapabilityCommand) <-chan *cadencev2.CommandResult
}

func (c *Client) SetCapabilities(b Capabilities) error {
	report := &cadencev2.CapabilityReport{Descriptors: b.Descriptors()}
	hash, err := wire.ReportHash(report)
	if err != nil {
		return err
	}
	report.Hash = hash
	c.capabilities, c.report, c.hash = b, report, hash
	return nil
}

// Send writes one envelope on the current link. It is safe for concurrent use
// with the reader; a write blocks the caller, never the read path.
func (c *Client) Send(env *cadencev2.Envelope) error {
	return c.SendGeneration(0, env)
}

func (c *Client) SendGeneration(generation uint64, env *cadencev2.Envelope) error {
	c.mu.Lock()
	conn := c.conn
	if generation != 0 && c.connGen.Load() != generation {
		conn = nil
	}
	c.mu.Unlock()
	if conn == nil {
		return ErrOffline
	}
	b, err := wire.Encode(env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeWait)
	defer cancel()
	return conn.WriteBinary(ctx, b)
}

// Connected reports whether a link is up and past the handshake.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// SetBoard replaces the board id advertised in Hello. A settings change calls
// it before Wake, so the next handshake reports the board the device is
// enrolled as.
func (c *Client) SetBoard(board string) {
	c.mu.Lock()
	c.board = board
	c.mu.Unlock()
}

// Board is the board id the next Hello advertises.
func (c *Client) Board() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.board
}

// Wake forces the current link down so the next attempt uses the current
// configuration; it never blocks. A caller that changes settings calls it.
func (c *Client) Wake() {
	c.configGen.Add(1)
	c.mu.Lock()
	conn, attempt := c.conn, c.attempt
	c.mu.Unlock()
	if attempt != nil {
		attempt.cancel()
	}
	if conn != nil {
		_ = conn.CloseNow()
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run keeps the link up until ctx is done. It returns nil on shutdown.
func (c *Client) Run(ctx context.Context) error {
	attempt := 0
	refused := false
	unconfigured := false
	lastConfig := c.configGen.Load()
	for {
		gen := c.configGen.Load()
		if gen != lastConfig {
			refused = false
			attempt = 0
			lastConfig = gen
		}
		up, reason := c.session(ctx, &refused)
		if c.configGen.Load() != gen {
			refused = false
			attempt = 0
		}
		if h, ok := c.handler.(interface{ LinkStatus(string) }); ok {
			status := "reconnecting"
			if reason == "unconfigured" || reason == "unauthorized" {
				status = reason
			}
			h.LinkStatus(status)
		}
		if ctx.Err() != nil {
			return nil
		}
		if reason == "unconfigured" {
			if !unconfigured {
				// One line, not one per attempt: the operator has not set a
				// server yet, and the retry is silent.
				c.log.Printf("link_unconfigured: set server_url and a device_token, device_token_file or enrollment code")
				unconfigured = true
			}
		} else {
			unconfigured = false
			attempt = nextAttempt(attempt, up)
			wait := delay(attempt, c.rnd)
			c.log.Printf("link_down reason=%s attempt=%d delay=%s", reason, attempt, wait)
			if !c.sleep(ctx, wait) {
				return nil
			}
			continue
		}
		// Unconfigured: wait for a settings change instead of spinning.
		if !c.sleep(ctx, maxDelay) {
			return nil
		}
	}
}

// sleep waits d, returning false when ctx ends. A Wake shortens the wait.
func (c *Client) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	case <-c.wake:
		return true
	}
}

// session runs one link from dial to close and reports how long it was up and
// why it ended. refused carries the "token refused" streak so a revoked device
// logs once, not at every attempt.
func (c *Client) session(ctx context.Context, refused *bool) (up time.Duration, reason string) {
	gen := c.configGen.Load()
	actx, cancel := context.WithCancel(ctx)
	a := &linkAttempt{cancel: cancel}
	c.mu.Lock()
	c.attempt = a
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.attempt == a {
			c.attempt = nil
		}
		c.mu.Unlock()
		cancel()
	}()

	conn, err := c.dialer.Dial(actx)
	switch {
	case errors.Is(err, ErrNoServer):
		return 0, "unconfigured"
	case errors.Is(err, websocket.ErrUnauthorized):
		if !*refused {
			c.log.Printf("link_unauthorized: the device token was refused; check device_token")
			*refused = true
		}
		return 0, "unauthorized"
	case err != nil:
		return 0, "dial_failed"
	}
	*refused = false
	defer conn.CloseNow()

	if err := c.handshake(actx, conn); err != nil {
		return 0, "handshake_failed"
	}
	// A settings change during the dial/handshake invalidates this link before
	// it can carry a turn on the old server or token.
	if c.configGen.Load() != gen {
		conn.CloseNow()
		return 0, "superseded"
	}

	c.mu.Lock()
	c.conn = conn
	linkGen := c.connGen.Add(1)
	c.mu.Unlock()
	if h, ok := c.handler.(interface{ LinkStatus(string) }); ok {
		h.LinkStatus("connected")
	}
	c.handler.LinkChanged(true, linkGen)
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		c.handler.LinkChanged(false, linkGen)
	}()

	pongs := make(chan struct{}, 1)
	conn.SetPongHandler(func([]byte) {
		select {
		case pongs <- struct{}{}:
		default:
		}
	})
	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.keepalive(upCtx, conn, pongs)
	if c.capabilities != nil {
		go c.capabilities.Watch(upCtx, func(env *cadencev2.Envelope) error {
			return c.SendGeneration(linkGen, env)
		})
	}

	start := c.now()
	for {
		op, payload, err := conn.ReadMessage(upCtx)
		if err != nil {
			return c.now().Sub(start), closureReason(err)
		}
		if op != 0x2 {
			closeInvalid(upCtx, conn)
			return c.now().Sub(start), "invalid"
		}
		env, derr := wire.Decode(payload)
		switch {
		case errors.Is(derr, wire.ErrUnknown):
			continue
		case derr != nil:
			return c.now().Sub(start), "invalid"
		}
		if cs := env.GetConfigSet(); cs != nil {
			// Answer on this connection, before the controller queue: a
			// reconnect must not retarget the ack and backpressure must not
			// drop it.
			ackCtx, cancel := context.WithTimeout(upCtx, writeWait)
			ack := configApplied(cs)
			if c.capabilities != nil {
				ack = &cadencev2.Envelope{Body: &cadencev2.Envelope_ConfigApplied{ConfigApplied: c.capabilities.ApplyConfig(ackCtx, cs)}}
			}
			err := sendOn(ackCtx, conn, ack)
			cancel()
			if err != nil {
				return c.now().Sub(start), "ack_failed"
			}
			continue
		}
		// Reserve URL sessions in wire order, outside the shorter voice turn.
		// Never block the reader waiting for a network stream to start.
		if cmd := env.GetCapabilityCommand(); cmd != nil && c.capabilities != nil {
			if reply := c.capabilities.DispatchMedia(upCtx, cmd); reply != nil {
				go func() {
					select {
					case r := <-reply:
						_ = c.SendGeneration(linkGen, &cadencev2.Envelope{Body: &cadencev2.Envelope_CommandResult{CommandResult: r}})
					case <-upCtx.Done():
					}
				}()
				continue
			}
		}
		c.handler.Message(linkGen, env)
	}
}

// closureReason is a fixed token for a log line; the transport's error text is
// never quoted (it can carry a URL or peer detail).
func closureReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "shutdown"
	default:
		return "closed"
	}
}

// handshake sends Hello, waits for Welcome and reports capabilities on request.
func (c *Client) handshake(ctx context.Context, conn Conn) error {
	hctx, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()

	hello := &cadencev2.Envelope{Body: &cadencev2.Envelope_Hello{Hello: &cadencev2.Hello{
		Protocol:         protocol,
		DaemonVersion:    c.version,
		Board:            c.Board(),
		CapabilitiesHash: c.hash,
	}}}
	if err := sendOn(hctx, conn, hello); err != nil {
		return err
	}
	fullReport := false
	for {
		op, payload, err := conn.ReadMessage(hctx)
		if err != nil {
			return err
		}
		if op != 0x2 {
			closeInvalid(hctx, conn)
			return errors.New("link: non-binary handshake frame")
		}
		env, derr := wire.Decode(payload)
		if errors.Is(derr, wire.ErrUnknown) {
			continue
		}
		if derr != nil {
			return derr
		}
		if w := env.GetWelcome(); w != nil {
			fullReport = w.GetSendFullReport()
			report := ""
			if w.GetSendFullReport() {
				report = " full"
			}
			c.log.Printf("link_up server=%q report=%s", w.GetServerVersion(), report)
			break
		}
	}
	if fullReport {
		if err := sendOn(hctx, conn, &cadencev2.Envelope{
			Body: &cadencev2.Envelope_CapabilityReport{CapabilityReport: c.report},
		}); err != nil {
			return err
		}
	}
	if c.capabilities != nil {
		for _, state := range c.capabilities.States(hctx) {
			if err := sendOn(hctx, conn, &cadencev2.Envelope{Body: &cadencev2.Envelope_StateDelta{StateDelta: state}}); err != nil {
				return err
			}
		}
		return nil
	}
	// The server stores audio.output's state from this frame; without it the
	// capability is known but announcements are refused as no_audio.
	return sendOn(hctx, conn, &cadencev2.Envelope{
		Body: &cadencev2.Envelope_StateDelta{StateDelta: &cadencev2.StateDelta{
			Capability: audioOutputCapability,
			Json:       audioOutputState(),
		}},
	})
}

func closeInvalid(ctx context.Context, conn Conn) {
	if closer, ok := conn.(interface {
		CloseWithStatus(context.Context, uint16, string) error
	}); ok {
		_ = closer.CloseWithStatus(ctx, websocket.CloseInvalidPayload, "")
	}
}

func sendOn(ctx context.Context, conn Conn, env *cadencev2.Envelope) error {
	b, err := wire.Encode(env)
	if err != nil {
		return err
	}
	return conn.WriteBinary(ctx, b)
}

// keepalive pings the server and drops a link whose pong does not arrive. The
// server pings too; answering is handled by ReadMessage.
func (c *Client) keepalive(ctx context.Context, conn Conn, pongs <-chan struct{}) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		select {
		case <-pongs:
		default:
		}
		pctx, cancel := context.WithTimeout(ctx, pongTimeout)
		err := conn.WritePing(pctx, nil)
		cancel()
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		timer := time.NewTimer(pongTimeout)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-pongs:
			timer.Stop()
		case <-timer.C:
			c.log.Printf("link_ping_timeout")
			_ = conn.CloseNow()
			return
		}
	}
}
