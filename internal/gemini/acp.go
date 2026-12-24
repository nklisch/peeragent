package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
)

// rpcError is a JSON-RPC error object.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// text is the error's message and any data it carries, for classification.
func (e *rpcError) text() string {
	if len(e.Data) == 0 || string(e.Data) == "null" {
		return e.Message
	}
	var data string
	if json.Unmarshal(e.Data, &data) != nil {
		data = string(e.Data)
	}
	return e.Message + "\n" + data
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var errAgentGone = errors.New("Antigravity's ACP server stopped answering")

// silentError says agy sent nothing at all while a request waited.
type silentError struct {
	method string
	quiet  time.Duration
	// extended says the machine was under pressure and the request got more time.
	extended bool
}

func (e *silentError) Error() string {
	load := ""
	if e.extended {
		load = " on a machine under heavy load"
	}
	return fmt.Sprintf("Antigravity sent nothing for %s%s while %s waited; it was stopped", e.quiet, load, e.method)
}

// acpConn is the client side of ACP over the agent's standard streams. Lines
// arrive on one goroutine (handleLine) in order, so every update a response
// follows has been handled before that response is delivered. Every write is
// queued (send never blocks), so the reading goroutine answers the agent's
// requests without waiting on the agent to read.
type acpConn struct {
	send func([]byte) error
	// gone is closed when the agent can say nothing more.
	gone <-chan struct{}
	// activity is signalled for every message the agent sends.
	activity chan struct{}
	// onUpdate handles session/update notifications.
	onUpdate func(params json.RawMessage)
	// onRequest answers a request from the agent; a nil error with a nil
	// result answers null.
	onRequest func(method string, params json.RawMessage) (any, *rpcError)

	mu      sync.Mutex
	next    int64
	pending map[int64]chan rpcMessage
}

// connect starts reading proc's stdout into a new connection. The connection
// is complete before the first line is read.
func connect(proc *executil.Interactive, onUpdate func(json.RawMessage), onRequest func(string, json.RawMessage) (any, *rpcError)) *acpConn {
	conn := &acpConn{send: proc.Send, gone: proc.Gone(), activity: make(chan struct{}, 1), onUpdate: onUpdate, onRequest: onRequest}
	proc.Read(conn.handleLine)
	return conn
}

func (c *acpConn) handleLine(line []byte) {
	var msg rpcMessage
	if json.Unmarshal(line, &msg) != nil {
		return
	}
	select {
	case c.activity <- struct{}{}:
	default:
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		result, rerr := c.onRequest(msg.Method, msg.Params)
		c.respond(msg.ID, result, rerr)
	case msg.Method != "":
		if msg.Method == "session/update" && c.onUpdate != nil {
			c.onUpdate(msg.Params)
		}
	case hasID:
		id, err := strconv.ParseInt(strings.TrimSpace(string(msg.ID)), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		reply, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			reply <- msg
		}
	}
}

func (c *acpConn) respond(id json.RawMessage, result any, rerr *rpcError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	if data, err := json.Marshal(msg); err == nil {
		_ = c.send(data)
	}
}

// start queues a request and returns the channel its response arrives on.
func (c *acpConn) start(method string, params any) (int64, <-chan rpcMessage, error) {
	reply := make(chan rpcMessage, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	if c.pending == nil {
		c.pending = map[int64]chan rpcMessage{}
	}
	c.pending[id] = reply
	c.mu.Unlock()
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err == nil {
		err = c.send(data)
	}
	if err != nil {
		c.forget(id)
		return 0, nil, err
	}
	return id, reply, nil
}

func (c *acpConn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// call sends a request and decodes its result into result (when non-nil). A
// JSON-RPC error comes back as *rpcError. When the agent sends nothing at all
// for quiet, the call fails with *silentError.
func (c *acpConn) call(ctx context.Context, method string, params any, result any, quiet time.Duration) error {
	return c.callExtending(ctx, method, params, result, quiet, nil)
}

// callExtending is call with one extension of each silence: when quiet passes
// with nothing sent, more names how much longer to wait, zero for none.
func (c *acpConn) callExtending(ctx context.Context, method string, params any, result any, quiet time.Duration, more func() time.Duration) error {
	id, reply, err := c.start(method, params)
	if err != nil {
		return err
	}
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	extension := time.Duration(0)
	for {
		select {
		case msg := <-reply:
			return decodeReply(msg, result)
		case <-ctx.Done():
			c.forget(id)
			return ctx.Err()
		case <-c.gone:
			// A response handled just before the output ended is still delivered.
			select {
			case msg := <-reply:
				return decodeReply(msg, result)
			default:
				c.forget(id)
				return errAgentGone
			}
		case <-c.activity:
			extension = 0
			timer.Reset(quiet)
		case <-timer.C:
			if extension == 0 && more != nil {
				if extension = more(); extension > 0 {
					timer.Reset(extension)
					continue
				}
			}
			c.forget(id)
			return &silentError{method: method, quiet: quiet + extension, extended: extension > 0}
		}
	}
}

func decodeReply(msg rpcMessage, result any) error {
	if msg.Error != nil {
		return msg.Error
	}
	if result == nil || len(msg.Result) == 0 || string(msg.Result) == "null" {
		return nil
	}
	return json.Unmarshal(msg.Result, result)
}

func (c *acpConn) notify(method string, params any) error {
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	return c.send(data)
}
