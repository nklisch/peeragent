//go:build linux

package agypool

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// quotaUnreadable is empty: Linux reads agy's ports from /proc.
const quotaUnreadable = ""

// listeningPorts are the TCP ports process pid listens on at 127.0.0.1, the
// one address the reader dials (in tcp6 as ::ffff:127.0.0.1): its
// socket inodes from /proc/PID/fd, matched against the listening sockets in
// /proc/PID/net/tcp and tcp6.
func listeningPorts(pid int) ([]int, error) {
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return nil, fmt.Errorf("read agy's open files: %w", err)
	}
	inodes := map[string]bool{}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(fmt.Sprintf("/proc/%d/fd", pid), fd.Name()))
		if err == nil && strings.HasPrefix(target, "socket:[") {
			inodes[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
		}
	}
	var ports []int
	for _, table := range []string{"tcp", "tcp6"} {
		found, err := loopbackListeners(fmt.Sprintf("/proc/%d/net/%s", pid, table), inodes)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		ports = append(ports, found...)
	}
	return ports, nil
}

// loopbackListeners reads one /proc/net/tcp table: the ports of listening
// sockets bound to a loopback address whose inode is in inodes.
func loopbackListeners(path string, inodes map[string]bool) ([]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var ports []int
	scanner := bufio.NewScanner(file)
	scanner.Scan() // the header
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// sl local rem st tx:rx tr:when retrnsmt uid timeout inode
		if len(fields) < 10 || fields[3] != "0A" || !inodes[fields[9]] {
			continue
		}
		hexIP, hexPort, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		port, err := strconv.ParseUint(hexPort, 16, 16)
		if err != nil || !dialedHex(hexIP) {
			continue
		}
		ports = append(ports, int(port))
	}
	return ports, scanner.Err()
}

// dialedHex says a /proc/net/tcp address (32-bit words in host order) is
// 127.0.0.1: another loopback address would be a different listener on the
// same port number.
func dialedHex(s string) bool {
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw)%4 != 0 {
		return false
	}
	for i := 0; i < len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	return net.IP(raw).Equal(net.IPv4(127, 0, 0, 1))
}
