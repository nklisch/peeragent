package claudepool

import (
	"net"
	"os"
	"strconv"
	"time"
)

// DrainLimit is how long a stopping gateway lets running answers finish. New
// requests wait at systemd's socket meanwhile, inside the client's own
// 15-minute limit. The unit's stop time is a little longer.
const DrainLimit = 5 * time.Minute

// Address is where the gateway listens.
const Address = address

// listen takes the socket systemd holds for the gateway, which outlives a
// restart, or opens its own when started without one.
func listen() (net.Listener, error) {
	pid, fds := os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS")
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(name) // not for the CLIs the gateway starts
	}
	if pid != strconv.Itoa(os.Getpid()) || fds != "1" {
		ln, err := net.Listen("tcp4", address)
		if err != nil {
			return nil, busy
		}
		return ln, nil
	}
	return inherited(3)
}

func inherited(fd uintptr) (net.Listener, error) {
	file := os.NewFile(fd, "gateway socket")
	defer file.Close() // FileListener has its own copy, closed on exec
	ln, err := net.FileListener(file)
	if err != nil {
		return nil, invalidStore
	}
	if a, ok := ln.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
		ln.Close()
		return nil, invalidStore
	}
	return ln, nil
}
