package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Message is a QMP message: an event, or a reply.
type Message struct {
	Event  string          `json:"event"`
	Data   map[string]any  `json:"data"`
	ID     uint64          `json:"id"`
	Return json.RawMessage `json:"return"`
	Error  json.RawMessage `json:"error"`
	QMP    json.RawMessage `json:"QMP"`
}

// QMP is a QMP connection.
type QMP struct {
	conn   net.Conn
	reader *bufio.Scanner
	// writeMu serializes requests; mu guards the pending replies and is
	// never held during network I/O.
	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan Message
	// Events delivers the QMP events named in watch, in order. The reader
	// queues every one it has read before Done closes, and drops the
	// others: QEMU can send some in floods, such as BLOCK_IO_ERROR, one
	// for each failed request since QEMU 10.0.10.
	Events chan Message
	watch  []string
	done   chan struct{}
	err    error
	// ended is when the connection ended, set before done closes.
	ended time.Time
}

// replyLimit is how long QEMU may take to answer a command. It answers the
// first one only once it has created the whole VM, which can take longer on a
// slow host: firstReplyLimit.
var (
	replyLimit      = 10 * time.Second
	firstReplyLimit = time.Minute
)

// OpenQMP connects to the QMP socket at path and checks that QEMU's -name
// is name. Events delivers the events named in watch. Cancelling ctx
// abandons the handshake.
func OpenQMP(ctx context.Context, path, name string, watch ...string) (q *QMP, err error) {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		if !stop() {
			// ctx ended the handshake: the connection is closed.
			if q != nil {
				q.Close()
			}
			q, err = nil, fmt.Errorf("QMP handshake: %w", ctx.Err())
		}
	}()
	q = &QMP{conn: conn, reader: bufio.NewScanner(conn), pending: map[uint64]chan Message{},
		Events: make(chan Message, 64), watch: watch, done: make(chan struct{})}
	q.reader.Buffer(make([]byte, 4096), 1024*1024)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if !q.reader.Scan() {
		conn.Close()
		if err := q.reader.Err(); err != nil {
			return nil, fmt.Errorf("no QMP greeting: %w", err)
		}
		return nil, errors.New("no QMP greeting")
	}
	var greeting Message
	if err := json.Unmarshal(q.reader.Bytes(), &greeting); err != nil || len(greeting.QMP) == 0 {
		conn.Close()
		return nil, errors.New("invalid QMP greeting")
	}
	conn.SetReadDeadline(time.Time{})
	go q.readLoop()
	if _, err := q.call("qmp_capabilities", nil, firstReplyLimit); err != nil {
		q.Close()
		return nil, err
	}
	result, err := q.Call("query-name", nil)
	if err != nil {
		q.Close()
		return nil, err
	}
	var identity struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(result, &identity) != nil || identity.Name != name {
		q.Close()
		return nil, errors.New("the QMP socket is not this VM's")
	}
	return q, nil
}

func (q *QMP) readLoop() {
	defer close(q.done)
	// Before done closes, after the connection does.
	defer func() { q.ended = time.Now() }()
	defer q.conn.Close()
	for q.reader.Scan() {
		var m Message
		if err := json.Unmarshal(q.reader.Bytes(), &m); err != nil {
			q.err = err
			return
		}
		if m.Event != "" {
			if !slices.Contains(q.watch, m.Event) {
				continue
			}
			select {
			case q.Events <- m:
			default:
				q.err = errors.New("QMP event queue overflow")
				return
			}
			continue
		}
		q.mu.Lock()
		reply := q.pending[m.ID]
		q.mu.Unlock()
		if reply != nil {
			reply <- m
		}
	}
	q.err = q.reader.Err()
	if q.err == nil {
		q.err = io.EOF
	}
}

// Done closes when the connection ends.
func (q *QMP) Done() <-chan struct{} { return q.done }

// Err is why the connection ended, after Done.
func (q *QMP) Err() error { return q.err }

// Ended is when the connection ended, after Done.
func (q *QMP) Ended() time.Time { return q.ended }

// Forward asks QEMU to forward an unused loopback port to the guest's
// port on its private network. QEMU reports the port it got only through
// its text monitor. The CM8100's internal uplink has no forwards.
func Forward(call func(string, any) (json.RawMessage, error), network string, port int) (string, error) {
	monitor := func(command string) (string, error) {
		data, err := call("human-monitor-command", map[string]string{"command-line": command})
		if err != nil {
			return "", err
		}
		var text string
		err = json.Unmarshal(data, &text)
		return strings.TrimSpace(text), err
	}
	reply, err := monitor(fmt.Sprintf("hostfwd_add %s tcp:127.0.0.1:0-:%d", network, port))
	if err != nil {
		return "", err
	}
	if reply != "" {
		return "", errors.New(reply)
	}
	table, err := monitor("info usernet")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(table) {
		// Protocol[State] FD Source-Address Port Dest-Address Port RecvQ SendQ
		f := strings.Fields(line)
		if len(f) >= 6 && f[0] == "TCP[HOST_FORWARD]" && f[2] == "127.0.0.1" && f[5] == strconv.Itoa(port) {
			if n, err := strconv.ParseUint(f[3], 10, 16); err == nil && n != 0 {
				return "127.0.0.1:" + f[3], nil
			}
		}
	}
	return "", fmt.Errorf("QEMU did not report a loopback port for %s port %d", network, port)
}

// Call runs a QMP command and returns its result.
func (q *QMP) Call(command string, arguments any) (json.RawMessage, error) {
	return q.call(command, arguments, replyLimit)
}

func (q *QMP) call(command string, arguments any, limit time.Duration) (json.RawMessage, error) {
	q.mu.Lock()
	q.nextID++
	id := q.nextID
	reply := make(chan Message, 1)
	q.pending[id] = reply
	q.mu.Unlock()
	defer func() { q.mu.Lock(); delete(q.pending, id); q.mu.Unlock() }()
	request := map[string]any{"execute": command, "id": id}
	if arguments != nil {
		request["arguments"] = arguments
	}
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	q.writeMu.Lock()
	q.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = q.conn.Write(append(data, '\n'))
	q.writeMu.Unlock()
	if err != nil {
		// Part of the request may be on the socket: the stream is no
		// longer usable. What QEMU sent before, such as the SHUTDOWN
		// event of a QEMU that has just exited, is still read: only the
		// writing side closes, and QEMU, if it is still there, closes
		// its own.
		if c, ok := q.conn.(interface{ CloseWrite() error }); !ok || c.CloseWrite() != nil {
			q.conn.Close()
		}
		return nil, fmt.Errorf("QMP %s: %w", command, err)
	}
	result := func(m Message) (json.RawMessage, error) {
		if len(m.Error) > 0 {
			e := &Error{Command: command, raw: m.Error}
			_ = json.Unmarshal(m.Error, e)
			return nil, e
		}
		return m.Return, nil
	}
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	select {
	case m := <-reply:
		return result(m)
	case <-q.done:
	case <-timeout.C:
	}
	// A reply that arrived just before the connection closed, or the
	// timer fired, still counts.
	select {
	case m := <-reply:
		return result(m)
	default:
	}
	if q.closed() {
		return nil, fmt.Errorf("QMP %s: %w", command, q.err)
	}
	return nil, fmt.Errorf("QMP %s timed out", command)
}

func (q *QMP) closed() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

// Close closes the connection and waits for the reader.
func (q *QMP) Close() { q.conn.Close(); <-q.done }

// Error is an error reply from QEMU.
type Error struct {
	Command string `json:"-"`
	Class   string `json:"class"`
	Desc    string `json:"desc"`
	raw     json.RawMessage
}

func (e *Error) Error() string {
	if e.Desc != "" {
		return fmt.Sprintf("QMP %s: %s", e.Command, e.Desc)
	}
	return fmt.Sprintf("QMP %s: %s", e.Command, e.raw)
}
