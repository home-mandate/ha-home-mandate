// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"maps"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/server"
)

// The start log holds every line serve writes until it runs, or until it gives up, with its
// level and values: testdata/startlog.golden, which -update-startlog writes anew. The lines
// are sorted: their order is not promised, everything else is.
var updateStartLog = flag.Bool("update-startlog", false, "write testdata/startlog.golden from what serve logs now")

const startedLine = `"msg":"home-mandate started"`

// startCases are configurations of the container mode; PORT is a free port, DIR the
// directory of the case, and CERT and KEY are a certificate for hm.example.org.
var startCases = []struct {
	name string
	env  map[string]string
}{
	{"the least", nil},
	{"a public URL on this host", map[string]string{"HM_PUBLIC_URL": "http://localhost:8765"}},
	{"behind a proxy, with the UI", map[string]string{"HM_PUBLIC_URL": "https://localhost", "HM_PROXY": "127.0.0.1", "HM_INGRESS_ADDR": "127.0.0.1:PORT", "HM_INGRESS_PROXY": "127.0.0.1"}},
	{"TLS and everything", map[string]string{"HM_PUBLIC_URL": "https://hm.example.org", "HM_TLS_CERT": "CERT", "HM_TLS_KEY": "KEY", "HM_PDP_ADDR": "127.0.0.1:0", "HM_CT_WATCH": "off", "HM_DPOP": "required", "HM_LOG_LEVEL": "debug"}},
	{"errors only", map[string]string{"HM_LOG_LEVEL": "error"}},
	{"a certificate that is not there", map[string]string{"HM_TLS_CERT": "/does/not/exist.pem", "HM_TLS_KEY": "/does/not/exist.key"}},
	{"a certificate for another name", map[string]string{"HM_PUBLIC_URL": "https://other.example.org", "HM_TLS_CERT": "CERT", "HM_TLS_KEY": "KEY"}},
	{"a URL the adapter refuses", map[string]string{"HM_HA_URL": "ws://ha.example.org/api/websocket"}},
	{"a URL nobody can read", map[string]string{"HM_HA_URL": "ws://%zz"}},
	{"an address nobody can listen on", map[string]string{"HM_MCP_ADDR": "127.0.0.1:x"}},
	{"a data directory that is not there", map[string]string{"HM_DATA_DIR": "DIR/missing/data"}},
	{"a key that is a directory", map[string]string{"HM_AUDIT_KEY_FILE": "DIR"}},
	{"two wrong values", map[string]string{"HM_LOG_LEVEL": "x", "HM_DATA_DIR": "x"}},
}

var changingInLog = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`"time":"[^"]*",`), ""},
	{regexp.MustCompile(`127\.0\.0\.1:\d+`), "127.0.0.1:PORT"},
	{regexp.MustCompile(`household:hm-[0-9a-f]+`), "HOUSEHOLD"},
	{regexp.MustCompile(`uid \d+ \(gid \d+\)|chown \d+:\d+`), "OWNER"},
}

// startLog runs serve until it says that it started, or ends.
func startLog(t *testing.T, vars map[string]string) string {
	c := newCLI(t)
	dir := filepath.Dir(c.envVars["HM_DATA_DIR"])
	cert, key := selfSigned(t, dir)
	free := freeAddress(t)
	for k, v := range vars {
		c.envVars[k] = strings.NewReplacer("127.0.0.1:PORT", free, "DIR", dir, "CERT", cert, "KEY", key).Replace(v)
	}
	var logs lockedBuffer
	e, _, _ := c.env("")
	e.Stderr = &logs
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve"}, e) }()
	code := -1
	deadline := time.After(testwait.Long)
	for code == -1 && !strings.Contains(logs.String(), startedLine) && !runs(c.envVars, logs.String()) {
		select {
		case code = <-done:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("serve neither runs nor ends: %s", logs.String())
		}
	}
	text := logs.String()
	if i := strings.Index(text, startedLine); i >= 0 {
		text = text[:i+strings.Index(text[i:], "\n")] // what comes after it is the adapter's
	}
	cancel()
	if code == -1 {
		if stopped := <-done; stopped != server.ExitOK {
			t.Errorf("exit %d at the stop: %s", stopped, logs.String())
		}
	}
	text = strings.ReplaceAll(text, dir, "DIR")
	for _, c := range changingInLog {
		text = c.pattern.ReplaceAllString(text, c.with)
	}
	lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(text), "\n"), func(l string) bool {
		return strings.Contains(l, "running as root") // depends on the machine
	})
	slices.Sort(lines)
	return fmt.Sprintf("exit %d\n%s\n", code, strings.Join(lines, "\n"))
}

// runs tells whether a gateway that logs errors only serves its MCP endpoint, which it
// cannot say.
func runs(vars map[string]string, logs string) bool {
	if vars["HM_LOG_LEVEL"] != "error" || logs != "" {
		return false
	}
	conn, err := net.Dial("tcp", vars["HM_MCP_ADDR"])
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// freeAddress is an address nobody listens on. Its port lies below those the system gives
// to a listener that asks for any: the gateway's own could take it otherwise.
func freeAddress(t *testing.T) string {
	t.Helper()
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+mathrand.IntN(10000))
		if ln, err := net.Listen("tcp", addr); err == nil {
			_ = ln.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

func TestStartLog(t *testing.T) {
	var b strings.Builder
	for _, c := range startCases {
		vars := maps.Clone(c.env)
		if vars["HM_LOG_LEVEL"] == "error" {
			vars["HM_MCP_ADDR"] = freeAddress(t)
		}
		fmt.Fprintf(&b, "## %s\n%s\n", c.name, startLog(t, vars))
	}
	const golden = "testdata/startlog.golden"
	if *updateStartLog {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	got, want := strings.Split(b.String(), "\n## "), strings.Split(string(data), "\n## ")
	if len(got) != len(want) || len(got) != len(startCases) {
		t.Fatalf("%d cases, %d in %s", len(got), len(want), golden)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("case %d\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}

// selfSigned writes a certificate for 127.0.0.1 and hm.example.org and its key into dir.
func selfSigned(t *testing.T, dir string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "home-mandate test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"hm.example.org"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}
