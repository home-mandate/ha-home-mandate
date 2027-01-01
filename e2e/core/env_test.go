// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

// Package core tests the gateway end to end without Home Assistant (docs/TESTING.md section
// 3): tools/fakegateway, the whole gateway on a house for tests, runs as a process of its own,
// and everything else happens over the network, as agents, browsers and phones do it. The
// control port of the house stands for the platform: it presses the buttons of notifications
// and tells what the house was told to do.
//
// The package belongs to the core: nothing of Home Assistant is imported here, and it shares
// no helpers with e2e/, whose environment is Home Assistant's. Start: make e2e-core.
package core

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// env is what the tests share: one gateway with its data, restarted by some of them.
var env struct {
	program  string // the binary of tools/fakegateway
	data     string // the gateway's data directory
	certs    string // ca.pem, cert.pem, key.pem
	roots    *x509.CertPool
	gate     *gate
	public   string // https://localhost:<port> of the gate, the same over restarts
	password string // everyone's on the house's sign-in page
	gw       *gateway
	logs     logs // of every process, for the check at the end
	secrets  secrets
	ids      map[string]string // gateway's person ID by user name (household)
}

func TestMain(m *testing.M) {
	code, err := runAll(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e/core:", err)
		code = 1
	}
	if code != 0 {
		fmt.Fprintf(os.Stderr, "--- last logs of the gateway ---\n%s\n", env.logs.tail(80))
	}
	os.Exit(code)
}

// runAll sets up the environment, runs the tests and takes it down again, whatever happened.
func runAll(m *testing.M) (code int, err error) {
	dir, err := os.MkdirTemp("", "hm-e2e-core-")
	if err != nil {
		return 1, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	env.program, env.data, env.certs = filepath.Join(dir, "fakegateway"), filepath.Join(dir, "data"), filepath.Join(dir, "certs")
	for _, d := range []string{env.data, env.certs} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return 1, err
		}
	}
	build := exec.Command("go", "build", "-o", env.program, "./tools/fakegateway")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		return 1, fmt.Errorf("build: %w\n%s", err, out)
	}
	if err := certificates(env.certs); err != nil {
		return 1, err
	}
	if env.gate, err = openGate(); err != nil {
		return 1, err
	}
	defer env.gate.close()
	env.public = "https://localhost:" + env.gate.port()
	env.password = randomHex(16)
	env.secrets.add(env.password)
	if env.gw, err = startGateway(); err != nil {
		return 1, err
	}
	defer func() {
		ended := env.gw.terminate()
		if ended == nil {
			_, ended = env.gw.lastHouse()
		}
		err = errors.Join(err, ended)
	}()
	return m.Run(), nil
}

// certificates writes the CA of this run and the gateway's certificate for localhost to dir.
func certificates(dir string) error {
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Home-Mandate E2E CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	env.roots = x509.NewCertPool()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	env.roots.AppendCertsFromPEM(caPEM)
	return errors.Join(
		os.WriteFile(filepath.Join(dir, "ca.pem"), caPEM, 0o600),
		os.WriteFile(filepath.Join(dir, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600),
		os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
}

// cli runs an administration command on the gateway's data, beside the running gateway. What
// it says on stderr counts as a log of the run, whether it succeeds or not.
func cli(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(env.program, args...)
	cmd.Env = settings()
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if stderr.Len() > 0 {
		env.logs.add(stderr.String())
	}
	if err != nil {
		t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, &stderr)
	}
	return stdout.String()
}

// auditLog verifies the chain and returns the exported log.
func auditLog(t *testing.T) string {
	t.Helper()
	if out := cli(t, "", "audit", "verify"); !strings.Contains(out, "audit log valid") {
		t.Errorf("audit verify: %s", out)
	}
	return cli(t, "", "audit", "export")
}

// lines are the lines of log with all parts.
func lines(log string, parts ...string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			out = append(out, line)
		}
	}
	return out
}

// field is the JSON member name with the text value, as the audit log has it.
func field(name, value string) string { return `"` + name + `":"` + value + `"` }

// auditMark is a place in the audit log. The tests share one log, and each has entries like
// those of others: a test marks the place before it does something and then counts only
// what was written since.
type auditMark int

func markLog(t *testing.T) auditMark {
	t.Helper()
	return auditMark(len(entries(auditLog(t))))
}

// entries are the lines of an exported log.
func entries(log string) []string { return lines(log, `"`) }

// expect fails unless the verified audit log has exactly n entries with all parts since the
// mark.
func (m auditMark) expect(t *testing.T, n int, parts ...string) {
	t.Helper()
	since := strings.Join(entries(auditLog(t))[m:], "\n")
	if found := lines(since, parts...); len(found) != n {
		t.Errorf("%d entries in the audit log with %s, want %d; since the mark:\n%s", len(found), strings.Join(parts, " "), n, since)
	}
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	const look = 20 * time.Millisecond
	deadline := time.NewTimer(testwait.Long)
	defer deadline.Stop()
	for !cond() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(look):
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// secrets are the tokens, codes and nonces of the run; none may be in the logs.
type secrets struct {
	mu  sync.Mutex
	all []string
}

func (s *secrets) add(values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range values {
		if v != "" {
			s.all = append(s.all, v)
		}
	}
}

func (s *secrets) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.all...)
}

// logs collects what the processes write on stderr.
type logs struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logs) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text.WriteString(line + "\n")
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func (l *logs) tail(n int) string {
	all := strings.Split(strings.TrimSpace(l.String()), "\n")
	return strings.Join(all[max(0, len(all)-n):], "\n")
}

// loopback is the nth address of 127.0.0.0/8 after 127.0.0.1.
func loopback(n int) net.IP { return net.IPv4(127, 0, byte(1+n/250), byte(1+n%250)) }
