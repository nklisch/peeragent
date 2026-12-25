//go:build unix

package claudepool

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A stop lets the running answer end while a new request waits at the socket
// for the next process.
func TestARestartCutsNothing(t *testing.T) {
	f := active(t)
	release := make(chan struct{})
	var calls atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			fmt.Fprint(w, "second")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
	}
	held, err := net.Listen("tcp4", loopback)
	must(t, err)
	defer held.Close()
	take := func() net.Listener {
		file, err := held.(*net.TCPListener).File()
		must(t, err)
		defer file.Close()
		// The gateway owns the descriptor it is handed.
		fd, err := syscall.Dup(int(file.Fd()))
		must(t, err)
		ln, err := inherited(uintptr(fd))
		must(t, err)
		return ln
	}
	url := "http://" + held.Addr().String()
	ctx, stop := context.WithCancel(t.Context())
	first := make(chan error, 1)
	old := f.gateway(t, handler)
	go func() { first <- old.run(ctx, take()) }()
	resp := request(t, url, "opus", "local-test", "")
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	_, err = reader.ReadString('\n')
	must(t, err)
	stop()
	select {
	case <-first:
		t.Fatal("stopped while an answer was running")
	case <-time.After(300 * time.Millisecond):
	}
	waiting := make(chan string, 1)
	go func() { waiting <- turn(t, url, "opus", "local-test", "", 200) }()
	time.Sleep(200 * time.Millisecond)
	close(release)
	rest, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(rest), "message_stop") {
		t.Fatalf("the running answer was cut: %q %v", rest, err)
	}
	must(t, <-first)
	ctx2, stop2 := context.WithCancel(t.Context())
	second := make(chan error, 1)
	fresh := newGateway(f.Store, f.source)
	fresh.upstream = old.upstream
	go func() { second <- fresh.run(ctx2, take()) }()
	select {
	case got := <-waiting:
		if got != "second" {
			t.Fatalf("waiting request got %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting request was lost")
	}
	stop2()
	must(t, <-second)
}
