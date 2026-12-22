package targetexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const maxPacketBytes = 2 << 20

// Transport serves workspace guard requests over an authenticated stdio channel.
type Transport struct {
	EndpointIdentity string
	Extension        func(context.Context, Request) (json.RawMessage, error)
}

type Request struct {
	Protocol   int             `json:"protocol"`
	ID         string          `json:"id"`
	Method     string          `json:"method"`
	TargetID   string          `json:"targetId,omitempty"`
	Parameters json.RawMessage `json:"parameters,omitempty"`
}

type Response struct {
	Protocol   int             `json:"protocol"`
	ID         string          `json:"id"`
	TargetID   string          `json:"targetId,omitempty"`
	TargetTime time.Time       `json:"targetTime"`
	Error      string          `json:"error,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
}

func wireError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrProtocol):
		return "protocol"
	case errors.Is(err, ErrAuthority):
		return "authority"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrNotQuiet):
		return "not_quiet"
	case errors.Is(err, ErrClosed):
		return "closed"
	case errors.Is(err, ErrLimit):
		return "payload_too_large"
	default:
		return "target_failure"
	}
}

func responseError(code string) error {
	switch code {
	case "":
		return nil
	case "protocol":
		return ErrProtocol
	case "authority":
		return ErrAuthority
	case "conflict":
		return ErrConflict
	case "not_quiet":
		return ErrNotQuiet
	case "closed":
		return ErrClosed
	case "payload_too_large":
		return ErrLimit
	default:
		return errors.New("target execution operation failed")
	}
}

func strictPacket(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return ErrProtocol
	}
	var extra any
	if !errors.Is(d.Decode(&extra), io.EOF) {
		return ErrProtocol
	}
	return nil
}

func (t *Transport) handle(ctx context.Context, request Request) Response {
	response := Response{Protocol: ProtocolVersion, ID: request.ID, TargetTime: time.Now().UTC()}
	if request.Protocol != ProtocolVersion || !validID(request.ID) {
		response.Error = "protocol"
		return response
	}
	response.TargetID = t.EndpointIdentity
	if request.Method == "hello" {
		return response
	}
	if request.TargetID != t.EndpointIdentity {
		response.Error = "authority"
		return response
	}
	data, err := t.Extension(ctx, request)
	response.Data = data
	response.Error = wireError(err)
	return response
}

// Serve closes the channel on EOF, invalid framing, or cancellation.
func (t *Transport) Serve(ctx context.Context, channel io.ReadWriteCloser) error {
	if channel == nil || !validID(t.EndpointIdentity) || t.Extension == nil {
		return ErrClosed
	}
	defer channel.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			channel.Close()
		case <-done:
		}
	}()
	scanner := bufio.NewScanner(channel)
	scanner.Buffer(make([]byte, 64<<10), maxPacketBytes)
	encoder := json.NewEncoder(channel)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var request Request
		if strictPacket(scanner.Bytes(), &request) != nil {
			return ErrProtocol
		}
		response := t.handle(ctx, request)
		raw, err := json.Marshal(response)
		if err != nil {
			return ErrProtocol
		}
		if len(raw) >= maxPacketBytes {
			// Report oversized replies without disconnecting the caller.
			response = Response{Protocol: ProtocolVersion, ID: request.ID, TargetID: response.TargetID, TargetTime: response.TargetTime, Error: wireError(ErrLimit)}
		}
		if err := encoder.Encode(response); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return scanner.Err()
}

type Client struct {
	mu           sync.Mutex
	clockMu      sync.Mutex
	callGate     chan struct{}
	channel      io.ReadWriteCloser
	scanner      *bufio.Scanner
	targetID     string
	closed       bool
	disconnected atomic.Bool
	clockSample  time.Time
	clockSent    time.Time
}

func NewClient(channel io.ReadWriteCloser) *Client {
	scanner := bufio.NewScanner(channel)
	scanner.Buffer(make([]byte, 64<<10), maxPacketBytes)
	return &Client{channel: channel, scanner: scanner, callGate: make(chan struct{}, 1)}
}

// IsClosed never waits for a blocked response. A connection pool can retire a
// failed owner before opening a replacement without probing or replaying work.
func (c *Client) IsClosed() bool { return c.disconnected.Load() }

// Call serializes framing. Cancellation closes the owner channel rather than
// leaving a read goroutine that might consume a later response.
func (c *Client) Call(ctx context.Context, request Request) (Response, error) {
	// Cancellation while queued must not wait on another operation's response,
	// and must not close that operation's owner stream.
	select {
	case c.callGate <- struct{}{}:
		defer func() { <-c.callGate }()
	case <-ctx.Done():
		return Response{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Response{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	request.Protocol = ProtocolVersion
	if !validID(request.ID) {
		return Response{}, ErrConflict
	}
	if request.Method != "hello" {
		if c.targetID == "" || request.TargetID != "" && request.TargetID != c.targetID {
			return Response{}, ErrAuthority
		}
		request.TargetID = c.targetID
	}
	raw, err := json.Marshal(request)
	if err != nil || len(raw) >= maxPacketBytes {
		return Response{}, ErrConflict
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			c.channel.Close()
		case <-done:
		}
	}()
	defer func() { close(done); <-stopped }()
	fail := func(err error) (Response, error) {
		c.closed = true
		c.disconnected.Store(true)
		c.channel.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return Response{}, err
	}
	sent := time.Now()
	if _, err := c.channel.Write(append(raw, '\n')); err != nil {
		return fail(err)
	}
	if !c.scanner.Scan() {
		err := c.scanner.Err()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return fail(err)
	}
	var response Response
	if strictPacket(c.scanner.Bytes(), &response) != nil || response.Protocol != ProtocolVersion || response.ID != request.ID || !validID(response.TargetID) || response.TargetTime.IsZero() || c.targetID != "" && c.targetID != response.TargetID {
		return fail(ErrProtocol)
	}
	if request.Method == "hello" && response.Error == "" {
		c.targetID = response.TargetID
	}
	c.clockMu.Lock()
	c.clockSample, c.clockSent = response.TargetTime, sent
	c.clockMu.Unlock()
	err = responseError(response.Error)
	if err != nil && response.Reason != "" {
		err = fmt.Errorf("%w: %s", err, response.Reason)
	}
	return response, err
}

// TargetDeadline uses the target's clock, subtracting the entire sample age
// (including the round trip) conservatively. Controller wall-clock skew never
// enlarges a grant. An old sample must be refreshed instead of extending a lease.
func (c *Client) TargetDeadline(ttl time.Duration) (time.Time, error) {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	if c.IsClosed() {
		return time.Time{}, ErrClosed
	}
	if c.clockSample.IsZero() || ttl <= 0 || ttl > 30*time.Second {
		return time.Time{}, ErrAuthority
	}
	remaining := ttl - time.Since(c.clockSent)
	if remaining <= 0 {
		return time.Time{}, ErrAuthority
	}
	return c.clockSample.Add(remaining), nil
}

func (c *Client) Close() error {
	// Close must interrupt an in-flight Call, which holds mu while reading.
	c.disconnected.Store(true)
	err := c.channel.Close()
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return err
}

func (c *Client) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("targetexec(%s)", c.targetID)
}
