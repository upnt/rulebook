// Package jsonrpc is a JSON-RPC 2.0 connection with LSP's Content-Length framing. It is used in both
// directions: as a server to the editor and as a client to each language server.
package jsonrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Error is a JSON-RPC error.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message) }

// Error codes used here.
const (
	MethodNotFound   = -32601
	InvalidParams    = -32602
	InternalError    = -32603
	RequestFailed    = -32803
	RequestCancelled = -32800
)

// Request is an incoming request (ID set) or notification (ID empty).
type Request struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// IsNotification reports whether no response is expected.
func (r *Request) IsNotification() bool { return len(r.ID) == 0 }

// Handler handles incoming requests and notifications. Notifications are handled one at a time in
// the order they arrive, before the next message is read, so that a request sees the effect of
// every notification sent before it. Requests are handled concurrently. The result of a
// notification is ignored.
type Handler func(ctx context.Context, req *Request) (any, error)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
	Error   *Error          `json:"error,omitempty"`
}

// Conn is one JSON-RPC connection.
type Conn struct {
	r       *bufio.Reader
	wmu     sync.Mutex
	w       io.Writer
	handler Handler
	nextID  atomic.Int64

	pmu     sync.Mutex
	pending map[string]chan message

	rmu     sync.Mutex
	running map[string]context.CancelFunc // requests being handled, cancelled by $/cancelRequest

	// Trace, when set, is called with every message sent ("->") or received ("<-").
	Trace func(direction string, body []byte)
}

// New makes a connection. Call Run to start reading.
func New(r io.Reader, w io.Writer, handler Handler) *Conn {
	return &Conn{r: bufio.NewReader(r), w: w, handler: handler, pending: map[string]chan message{},
		running: map[string]context.CancelFunc{}}
}

// Run reads messages until the input ends or ctx is done. Pending calls fail when it returns.
func (c *Conn) Run(ctx context.Context) error {
	defer c.failPending()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		body, err := read(c.r)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.Trace != nil {
			c.Trace("<-", body)
		}
		var m message
		if err := json.Unmarshal(body, &m); err != nil {
			continue
		}
		switch {
		case m.Method == "" && len(m.ID) > 0: // a response
			c.pmu.Lock()
			ch := c.pending[string(m.ID)]
			delete(c.pending, string(m.ID))
			c.pmu.Unlock()
			if ch != nil {
				ch <- m
			}
		case m.Method == "$/cancelRequest": // cancels the context of a request being handled
			var p struct {
				ID json.RawMessage `json:"id"`
			}
			json.Unmarshal(m.Params, &p)
			c.rmu.Lock()
			if cancel := c.running[string(p.ID)]; cancel != nil {
				cancel()
			}
			c.rmu.Unlock()
		case len(m.ID) == 0: // a notification
			if c.handler != nil {
				c.handler(ctx, &Request{Method: m.Method, Params: m.Params})
			}
		default: // a request
			req := &Request{ID: m.ID, Method: m.Method, Params: m.Params}
			reqCtx, cancel := context.WithCancel(ctx)
			c.rmu.Lock()
			c.running[string(m.ID)] = cancel
			c.rmu.Unlock()
			go func() {
				defer func() {
					c.rmu.Lock()
					delete(c.running, string(req.ID))
					c.rmu.Unlock()
					cancel()
				}()
				var result any
				var err error = &Error{Code: MethodNotFound, Message: "method not found: " + req.Method}
				if c.handler != nil {
					result, err = c.handler(reqCtx, req)
				}
				if reqCtx.Err() != nil && ctx.Err() == nil {
					err = &Error{Code: RequestCancelled, Message: "cancelled"}
				}
				c.reply(req.ID, result, err)
			}()
		}
	}
}

func (c *Conn) failPending() {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	for id, ch := range c.pending {
		ch <- message{Error: &Error{Code: InternalError, Message: "connection closed"}}
		delete(c.pending, id)
	}
}

func (c *Conn) reply(id json.RawMessage, result any, err error) {
	resp := response{JSONRPC: "2.0", ID: id, Result: result}
	if err != nil {
		var rpcErr *Error
		if !errors.As(err, &rpcErr) {
			rpcErr = &Error{Code: RequestFailed, Message: err.Error()}
		}
		resp.Result, resp.Error = nil, rpcErr
	}
	c.write(resp)
}

// Call sends a request and waits for its result, which is decoded into result unless it is nil.
func (c *Conn) Call(ctx context.Context, method string, params any, result any) error {
	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan message, 1)
	c.pmu.Lock()
	c.pending[key] = ch
	c.pmu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.pmu.Lock()
		delete(c.pending, key)
		c.pmu.Unlock()
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if result != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-ctx.Done():
		c.pmu.Lock()
		delete(c.pending, key)
		c.pmu.Unlock()
		c.Notify("$/cancelRequest", map[string]any{"id": id})
		return ctx.Err()
	}
}

// Notify sends a notification.
func (c *Conn) Notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Conn) write(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.Trace != nil {
		c.Trace("->", body)
	}
	if _, err := fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.w.Write(body)
	return err
}

func read(r *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			if length, err = strconv.Atoi(strings.TrimSpace(v)); err != nil {
				return nil, fmt.Errorf("bad Content-Length: %w", err)
			}
		}
	}
	if length < 0 {
		return nil, errors.New("missing Content-Length")
	}
	body := make([]byte, length)
	_, err := io.ReadFull(r, body)
	return body, err
}
