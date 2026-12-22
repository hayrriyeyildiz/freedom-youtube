package main

// A small JSON-RPC 2.0 connection over a line-delimited stream, as the Orbuzo source protocol
// uses it: one JSON object per line, requests in both directions, cancellation by
// `$/cancelRequest`.
//
// It is written to be copied. A source plugin in another language needs the same four things: a
// reader loop that never blocks on a handler, a table of calls waiting for answers, a lock around
// writes, and a way to cancel a request the host gave up on.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// maxMessage is the protocol's limit on one message (one line).
const maxMessage = 1 << 20

// Standard and protocol error codes. See docs/source-protocol.md, "Errors".
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
	codeCancelled      = -32800
	codeAuthRequired   = -32001
	codeNotFound       = -32002
	codeAccessDenied   = -32003
	codeUnavailable    = -32004
	codeNotConfigured  = -32005
)

// rpcError is a JSON-RPC error object. Message is shown to the user, so it is a plain sentence.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

func newError(code int, message string) *rpcError { return &rpcError{Code: code, Message: message} }

// errorCode returns the JSON-RPC code of err, or 0 if err is not an *rpcError.
func errorCode(err error) int {
	var e *rpcError
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

// handlerFunc answers one incoming request or notification. For a notification the result is
// dropped.
type handlerFunc func(ctx context.Context, method string, params json.RawMessage) (any, error)

// wireMessage is any message, before we know which kind it is.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// A success response must carry "result" even when it is null, so it gets its own type.
type resultResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
}

type errorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   *rpcError       `json:"error"`
}

type requestIDKey struct{}

// requestID returns the id of the incoming request ctx belongs to, as the raw JSON the host sent.
// `progress` notifications use it.
func requestID(ctx context.Context) json.RawMessage {
	id, _ := ctx.Value(requestIDKey{}).(json.RawMessage)
	return id
}

// conn is one end of the connection.
type conn struct {
	in      io.Reader
	out     io.Writer
	handler handlerFunc

	writeMu sync.Mutex

	mu       sync.Mutex
	nextID   int
	pending  map[string]chan *wireMessage  // our calls, by id
	inflight map[string]context.CancelFunc // the host's calls we are working on, by id
	closed   chan struct{}
}

func newConn(in io.Reader, out io.Writer, handler handlerFunc) *conn {
	return &conn{
		in:       in,
		out:      out,
		handler:  handler,
		pending:  map[string]chan *wireMessage{},
		inflight: map[string]context.CancelFunc{},
		closed:   make(chan struct{}),
	}
}

// serve reads messages until the input ends. It returns nil at end of input — for a source plugin,
// that is the signal to exit.
func (c *conn) serve(ctx context.Context) error {
	// On the way out: stop every handler still running, fail calls still waiting, then wait for
	// the handlers to return. Defers run in reverse, so this reads bottom-up.
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(c.closed)
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	scanner := bufio.NewScanner(c.in)
	scanner.Buffer(make([]byte, 64*1024), maxMessage+1)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg wireMessage
		if err := json.Unmarshal(line, &msg); err != nil || msg.JSONRPC != "2.0" {
			c.sendError(json.RawMessage("null"), newError(codeParseError, "The message was not valid JSON-RPC."))
			continue
		}

		switch {
		case msg.Method == "":
			c.deliver(&msg)
		case msg.Method == "$/cancelRequest":
			c.cancel(msg.Params)
		default:
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.dispatch(ctx, &msg)
			}()
		}
	}
	return scanner.Err()
}

// call sends a request and waits for its answer. This side's ids are strings ("p1", "p2", …), which
// makes the direction of each message obvious in a log.
func (c *conn) call(ctx context.Context, method string, params, result any) error {
	c.mu.Lock()
	c.nextID++
	id := "p" + strconv.Itoa(c.nextID)
	key := strconv.Quote(id)
	answer := make(chan *wireMessage, 1)
	c.pending[key] = answer
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()

	if err := c.write(request{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		return err
	}

	select {
	case msg := <-answer:
		if msg.Error != nil {
			return msg.Error
		}
		if result != nil && len(msg.Result) > 0 {
			if err := json.Unmarshal(msg.Result, result); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		return newError(codeCancelled, "Cancelled.")
	case <-c.closed:
		return io.ErrClosedPipe
	}
}

// notify sends a notification. There is no answer.
func (c *conn) notify(method string, params any) error {
	return c.write(request{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *conn) dispatch(ctx context.Context, msg *wireMessage) {
	isRequest := len(msg.ID) > 0 && string(msg.ID) != "null"
	if !isRequest {
		_, _ = c.handler(ctx, msg.Method, msg.Params)
		return
	}

	key := string(msg.ID)
	reqCtx, cancel := context.WithCancel(context.WithValue(ctx, requestIDKey{}, msg.ID))
	c.mu.Lock()
	c.inflight[key] = cancel
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
		cancel()
	}()

	result, err := c.handler(reqCtx, msg.Method, msg.Params)
	if reqCtx.Err() != nil && err == nil {
		err = newError(codeCancelled, "Cancelled.")
	}
	if err != nil {
		var rerr *rpcError
		if !errors.As(err, &rerr) {
			// Anything unexpected: the detail goes to stderr, the user gets a sentence.
			logf("%s failed: %v", msg.Method, err)
			rerr = newError(codeInternal, "Something went wrong inside the YouTube plugin.")
		}
		c.sendError(msg.ID, rerr)
		return
	}

	raw, mErr := json.Marshal(result)
	if mErr != nil {
		logf("%s: encode result: %v", msg.Method, mErr)
		c.sendError(msg.ID, newError(codeInternal, "Something went wrong inside the YouTube plugin."))
		return
	}
	_ = c.write(resultResponse{JSONRPC: "2.0", ID: msg.ID, Result: raw})
}

func (c *conn) deliver(msg *wireMessage) {
	c.mu.Lock()
	answer := c.pending[string(msg.ID)]
	c.mu.Unlock()
	if answer != nil {
		answer <- msg
	}
}

func (c *conn) cancel(params json.RawMessage) {
	var p struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	c.mu.Lock()
	cancel := c.inflight[string(p.ID)]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *conn) sendError(id json.RawMessage, err *rpcError) {
	_ = c.write(errorResponse{JSONRPC: "2.0", ID: id, Error: err})
}

func (c *conn) write(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(line) > maxMessage {
		return fmt.Errorf("message of %d bytes is over the protocol limit", len(line))
	}
	line = append(line, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.out.Write(line)
	return err
}
