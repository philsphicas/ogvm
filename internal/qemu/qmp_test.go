package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestForward(t *testing.T) {
	add := "hostfwd_add net4 tcp:127.0.0.1:0-:22"
	replies := map[string]string{
		add: "",
		"info usernet": `Hub -1 (net4):
  Protocol[State]    FD  Source Address  Port   Dest. Address  Port RecvQ SendQ
  TCP[HOST_FORWARD]  42       127.0.0.1 33001       10.0.2.15   443     0     0
  TCP[ESTABLISHED]   58       127.0.0.1 33002       10.0.2.15    22     0     0
  TCP[HOST_FORWARD]  61       127.0.0.1 33003       10.0.2.15    22     0     0
Hub -1 (sw0):`,
	}
	call := func(command string, arguments any) (json.RawMessage, error) {
		line := arguments.(map[string]string)["command-line"]
		reply, ok := replies[line]
		if command != "human-monitor-command" || !ok {
			t.Fatalf("%s %v", command, arguments)
		}
		return json.Marshal(reply)
	}
	if addr, err := Forward(call, "net4", 22); err != nil || addr != "127.0.0.1:33003" {
		t.Fatalf("%q, %v", addr, err)
	}
	replies["info usernet"] = "TCP[HOST_FORWARD] 61 0.0.0.0 33003 10.0.2.15 22\nTCP[HOST_FORWARD] 61 127.0.0.1 0 10.0.2.15 22"
	if addr, err := Forward(call, "net4", 22); err == nil || addr != "" {
		t.Fatalf("used a missing loopback port: %q, %v", addr, err)
	}
	replies[add] = "forwarding refused\r\n"
	if _, err := Forward(call, "net4", 22); err == nil || !strings.Contains(err.Error(), "forwarding refused") {
		t.Fatalf("lost the monitor's error: %v", err)
	}
}

// fakeQEMU serves one QMP connection at path: the greeting, then a reply
// from answer to each command, closing the connection right after replying
// to the command last.
func fakeQEMU(t *testing.T, path, last string, answer func(command string) string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := fmt.Fprintln(conn, `{"QMP": {"version": {}}}`); err != nil {
			return
		}
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			var request struct {
				Execute string `json:"execute"`
				ID      uint64 `json:"id"`
			}
			if json.Unmarshal(scanner.Bytes(), &request) != nil {
				return
			}
			if _, err := fmt.Fprintf(conn, `{"return": %s, "id": %d}`+"\n", answer(request.Execute), request.ID); err != nil {
				return
			}
			if request.Execute == last {
				return
			}
		}
	}()
}

func TestQMPReplyBeforeClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	fakeQEMU(t, path, "quit", func(command string) string {
		switch command {
		case "query-name":
			return `{"name": "vm"}`
		case "quit":
			return `{"done": true}`
		}
		return `{}`
	})
	q, err := OpenQMP(context.Background(), path, "vm")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	// QEMU replies, then closes the connection at once: the reply wins.
	result, err := q.Call("quit", nil)
	if err != nil || string(result) != `{"done": true}` {
		t.Fatalf("got %s, %v", result, err)
	}
}

// QEMU answers the first command only once it has created the VM, so it may
// take longer for that than for any other.
func TestQMPSlowFirstReply(t *testing.T) {
	limit := replyLimit
	t.Cleanup(func() { replyLimit = limit })
	replyLimit = 2 * time.Second
	path := filepath.Join(t.TempDir(), "qmp.sock")
	fakeQEMU(t, path, "", func(command string) string {
		switch command {
		case "qmp_capabilities", "stop":
			time.Sleep(3 * time.Second)
		case "query-name":
			return `{"name": "vm"}`
		}
		return `{}`
	})
	q, err := OpenQMP(context.Background(), path, "vm")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.Call("stop", nil); err == nil || !strings.Contains(err.Error(), "QMP stop timed out") {
		t.Fatalf("a later command got as much time: %v", err)
	}
}

func TestQMPFailedWriteKeepsTheEvents(t *testing.T) {
	ours, theirs, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	// QEMU reports its shutdown and exits before ogvm's next command, and
	// before the reader sees the event.
	if _, err := fmt.Fprintln(theirs, `{"event": "SHUTDOWN", "data": {"reason": "guest-shutdown"}}`); err != nil {
		t.Fatal(err)
	}
	theirs.Close()
	q := &QMP{conn: ours, reader: bufio.NewScanner(ours), pending: map[uint64]chan Message{},
		Events: make(chan Message, 64), watch: []string{"SHUTDOWN"}, done: make(chan struct{})}
	if _, err := q.Call("system_powerdown", nil); err == nil {
		t.Fatal("a command reached an exited QEMU")
	}
	start := time.Now()
	go q.readLoop()
	// The reader reads to the end, then the event must be there.
	<-q.Done()
	if q.Ended().Before(start) || q.Ended().After(time.Now()) {
		t.Fatalf("ended at %v", q.Ended())
	}
	select {
	case e := <-q.Events:
		if e.Event != "SHUTDOWN" {
			t.Fatalf("event %+v", e)
		}
	default:
		t.Fatalf("the event was lost: %v", q.Err())
	}
	q.Close()
}

func TestQMPDropsUnwatchedEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintln(conn, `{"QMP": {"version": {}}}`)
		requests := bufio.NewScanner(conn)
		for requests.Scan() {
			var request struct {
				Execute string `json:"execute"`
				ID      uint64 `json:"id"`
			}
			if json.Unmarshal(requests.Bytes(), &request) != nil {
				return
			}
			result := `{}`
			switch request.Execute {
			case "query-name":
				result = `{"name": "vm"}`
			case "query-status":
				// The disk is full: QEMU reports each failed write, far
				// more than the queue holds, and pauses the guest.
				for range 500 {
					fmt.Fprintln(conn, `{"event": "BLOCK_IO_ERROR", "data": {"device": "osdisk", "operation": "write", "action": "stop", "nospace": true}}`)
				}
				fmt.Fprintln(conn, `{"event": "STOP"}`)
				result = `{"running": false, "status": "io-error"}`
			}
			fmt.Fprintf(conn, `{"return": %s, "id": %d}`+"\n", result, request.ID)
		}
	}()
	q, err := OpenQMP(context.Background(), path, "vm", "STOP", "RESUME")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	// The reply comes after the events: they have all been read.
	if _, err := q.Call("query-status", nil); err != nil {
		t.Fatalf("the events ended the connection: %v", err)
	}
	if len(q.Events) != 1 {
		t.Fatalf("%d events queued", len(q.Events))
	}
	if e := <-q.Events; e.Event != "STOP" {
		t.Fatalf("event %+v", e)
	}
}

// unixPair is a connected pair of Unix stream sockets.
func unixPair() (net.Conn, net.Conn, error) {
	l, err := net.Listen("unix", filepath.Join(os.TempDir(), fmt.Sprintf("qmp-%d.sock", time.Now().UnixNano())))
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	ours, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		return nil, nil, err
	}
	theirs, err := l.Accept()
	if err != nil {
		ours.Close()
		return nil, nil, err
	}
	return ours, theirs, nil
}

func TestQMPChecksTheName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	fakeQEMU(t, path, "", func(command string) string {
		if command == "query-name" {
			return `{"name": "other"}`
		}
		return `{}`
	})
	if q, err := OpenQMP(context.Background(), path, "vm"); err == nil {
		q.Close()
		t.Fatal("connected to another VM's QMP")
	}
}

func TestQMPHandshakeCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	// QEMU accepts but never greets.
	go func() {
		if conn, err := l.Accept(); err == nil {
			defer conn.Close()
			_, _ = conn.Read(make([]byte, 1))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	q, err := OpenQMP(ctx, path, "vm")
	if err == nil {
		q.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
}
