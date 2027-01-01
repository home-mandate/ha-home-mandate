// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// gate is the address the world knows: it forwards every connection, byte for byte, to the
// gateway that runs at the moment. The gateway itself listens on a port the system picks when
// it starts (HM_MCP_ADDR with port 0), so no port is ever free for a moment in between, and
// its public URL stays the same over restarts. A connection arrives at the gateway from the
// address it has here: clients with an address of their own are senders of their own for the
// gateway's request limits, which the tests leave as they are.
type gate struct {
	ln net.Listener

	mu     sync.Mutex
	target string // empty while no gateway runs
}

func openGate() (*gate, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &gate{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // closed
			}
			go g.forward(conn)
		}
	}()
	return g, nil
}

func (g *gate) port() string { return strconv.Itoa(g.ln.Addr().(*net.TCPAddr).Port) }

func (g *gate) close() { _ = g.ln.Close() }

func (g *gate) lead(target string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.target = target
}

func (g *gate) forward(in net.Conn) {
	defer in.Close()
	g.mu.Lock()
	target := g.target
	g.mu.Unlock()
	if target == "" {
		return
	}
	from := &net.TCPAddr{IP: in.RemoteAddr().(*net.TCPAddr).IP}
	out, err := (&net.Dialer{LocalAddr: from}).Dial("tcp", target)
	if err != nil {
		return // stopped just now: the client sees a closed connection
	}
	defer out.Close()
	var both sync.WaitGroup
	copyTo := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src) // ends with the connection, whoever closes it
		_ = dst.(*net.TCPConn).CloseWrite()
	}
	both.Go(func() { copyTo(out, in) })
	copyTo(in, out)
	// The gateway is done with the connection: nothing the client still sends arrives.
	_ = in.Close()
	both.Wait()
}

// settings are the gateway's. Nothing of the test's own environment reaches it.
func settings() []string {
	return []string{"HM_DATA_DIR=" + env.data, "HM_TLS_CERT=" + filepath.Join(env.certs, "cert.pem"),
		"HM_TLS_KEY=" + filepath.Join(env.certs, "key.pem"), "HM_MCP_ADDR=127.0.0.1:0", "HM_PUBLIC_URL=" + env.public,
		"HM_APPROVAL_TIMEOUT=170", "HM_APPROVAL_WAIT=5", "HM_CT_WATCH=off"}
}

// gateway is a running process with its house.
type gateway struct {
	cmd     *exec.Cmd
	stdin   io.Closer // held open: the process ends with it, also if the test dies
	control string    // the house's control port
	ended   chan struct{}
	err     error // of Wait, once ended is closed
	// last is the file the process writes its house to when it stops in order.
	last string
}

// startGateway starts the program and waits until it listens.
func startGateway() (*gateway, error) {
	g := &gateway{ended: make(chan struct{}), last: env.data + "-house-" + randomHex(4) + ".json"}
	g.cmd = exec.Command(env.program, "serve")
	g.cmd.Env = append(settings(), "HOUSE_PASSWORD="+env.password, "HOUSE_STDIN=hold", "HOUSE_LAST_VIEW="+g.last)
	stdin, err1 := g.cmd.StdinPipe()
	stdout, err2 := g.cmd.StdoutPipe()
	stderr, err3 := g.cmd.StderrPipe()
	if err := errors.Join(err1, err2, err3, g.cmd.Start()); err != nil {
		return nil, err
	}
	g.stdin = stdin
	control, listening := make(chan string, 1), make(chan string, 1)
	var readers sync.WaitGroup
	readers.Go(func() {
		scan(stdout, func(line []byte) {
			var at struct{ Control string }
			if json.Unmarshal(line, &at) == nil && at.Control != "" {
				offer(control, at.Control)
			}
		})
	})
	readers.Go(func() {
		scan(stderr, func(line []byte) {
			env.logs.add(string(line))
			var entry struct{ Msg, Addr string }
			if json.Unmarshal(line, &entry) == nil && entry.Msg == "MCP endpoint listening" {
				offer(listening, entry.Addr)
			}
		})
	})
	go func() {
		readers.Wait() // Wait closes the pipes
		g.err = g.cmd.Wait()
		close(g.ended)
	}()
	limit := time.NewTimer(testwait.Long)
	defer limit.Stop()
	for g.control == "" || env.gate.closed() {
		select {
		case g.control = <-control:
		case addr := <-listening:
			env.gate.lead(addr)
		case <-g.ended:
			return nil, fmt.Errorf("the gateway ended while starting: %w", g.err)
		case <-limit.C:
			return nil, errors.Join(errors.New("the gateway did not start"), g.kill())
		}
	}
	return g, nil
}

// closed tells whether the gate leads nowhere.
func (g *gate) closed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.target == ""
}

// scan hands every line of r to use until r ends. Lines of any length: one that did not fit
// would stop the reading, and with it the gateway.
func scan(r io.Reader, use func([]byte)) {
	lines := bufio.NewReader(r)
	for {
		line, err := lines.ReadBytes('\n')
		if len(line) > 0 {
			use(line)
		}
		if err != nil {
			return
		}
	}
}

// offer hands v over unless a value waits already.
func offer(ch chan<- string, v string) {
	select {
	case ch <- v:
	default:
	}
}

// terminate asks the process to stop (SIGTERM) and waits; it must end by itself and cleanly.
func (g *gateway) terminate() error {
	env.gate.lead("")
	select {
	case <-g.ended:
		return fmt.Errorf("the gateway had ended before: %w", g.err)
	default:
	}
	if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return errors.Join(err, g.kill())
	}
	select {
	case <-g.ended:
		if g.err != nil {
			return fmt.Errorf("the gateway ended with an error after SIGTERM: %w", g.err)
		}
		return nil
	case <-time.After(testwait.Long):
		return errors.Join(errors.New("the gateway did not stop after SIGTERM"), g.kill())
	}
}

// kill ends the process without warning (SIGKILL).
func (g *gateway) kill() error {
	env.gate.lead("")
	err := g.cmd.Process.Kill()
	<-g.ended
	return err
}

// lastHouse is the house as it was when the process had stopped in order. What happened in it
// up to the end must have been right (houseView.wrong).
func (g *gateway) lastHouse() (houseView, error) {
	var v houseView
	data, err := os.ReadFile(g.last)
	if err != nil {
		return v, err
	}
	return v, errors.Join(json.Unmarshal(data, &v), v.wrong())
}

// way is how the gateway ends.
type way struct {
	signal string
	end    func(*gateway) error
}

var (
	stopped = way{"SIGTERM", (*gateway).terminate}
	killed  = way{"SIGKILL", (*gateway).kill}
)

// restart ends the gateway and starts it again on the same data. The house is a new one:
// nobody told it anything yet. The old one goes with its process, so it is checked here; it
// is returned as it was at the end, or, if the process was killed, just before.
func restart(t *testing.T, w way) houseView {
	t.Helper()
	old := theHouse(t)
	wrong := old.wrong()
	endErr := w.end(env.gw)
	if w.signal == stopped.signal && endErr == nil {
		old, wrong = env.gw.lastHouse()
	}
	next, err := startGateway()
	if err != nil {
		t.Fatal(errors.Join(wrong, endErr, err)) // the tests after it fail as well: nothing runs
	}
	env.gw = next
	if err := errors.Join(wrong, endErr); err != nil {
		t.Fatal(err)
	}
	return old
}
