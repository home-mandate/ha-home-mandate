// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// The table holds what the whole configuration makes of its settings, in both modes: every
// value, every error text, and which error comes first when several values are wrong. It is
// the measure for any change of how the configuration is read: a changed line is a changed
// gateway. testdata/table.golden has the results; -update-table writes it anew.
var updateTable = flag.Bool("update-table", false, "write testdata/table.golden from what the code does now")

// tableCase is one configuration: the environment, or the app's options with it.
type tableCase struct {
	name    string
	env     map[string]string // of the container mode, over tableContainer; "-" unsets
	options string            // app mode: options.json
}

// tableContainer is the least container mode needs.
var tableContainer = map[string]string{"HM_HA_URL": "ws://127.0.0.1:8123/api/websocket", "HM_HA_TOKEN": "t0ken"}

// tableFiles are the files both modes can read, by name; the mode is that of the name.
var tableFiles = map[string]struct {
	mode fs.FileMode
	data string
}{
	"/f/token": {0o600, " from-file\n"}, "/f/token-group": {0o640, "x"}, "/f/token-write": {0o622, "from-file"}, "/f/empty": {0o600, "\n"}, "/f/dir": {fs.ModeDir | 0o700, ""},
	"/f/long": {0o600, strings.Repeat("x", 4097)}, "/f/key": {0o600, "k3y\n"}, "/f/key-bad": {0o600, "a b"}, "/f/no-pem": {0o644, "hello"},
}

// one returns a case for each value of the variable name; more are other variables of all.
func one(name string, values []string, more ...string) []tableCase {
	var out []tableCase
	for _, v := range values {
		env := map[string]string{}
		for i := 0; i+1 < len(more); i += 2 {
			env[more[i]] = more[i+1]
		}
		env[name] = v
		out = append(out, tableCase{name: fmt.Sprintf("%s=%q %s", name, v, strings.Join(more, " ")), env: env})
	}
	return out
}

// containerCases are the settings of the container mode one by one.
func containerCases() []tableCase {
	tls := []string{"HM_TLS_CERT", "/c/fullchain.pem", "HM_TLS_KEY", "/c/privkey.pem"}
	return slices.Concat(
		[]tableCase{{name: "the least"}, {name: "nothing", env: map[string]string{"HM_HA_URL": "-", "HM_HA_TOKEN": "-"}}},
		one("HM_HA_URL", []string{"-", "wss://ha.example.org/api/websocket", "wss://HA.example.org:8123/x", "http://127.0.0.1:8123", "ws://", "ws://%zz", "WS://x"}),
		one("HM_HA_TOKEN", []string{"-", strings.Repeat("x", 4096), strings.Repeat("x", 4097), " spaces kept "}),
		one("HM_HA_TOKEN_FILE", []string{"/f/token", "/f/token-group", "/f/token-write", "/f/empty", "/f/dir", "/f/long", "/f/missing"}, "HM_HA_TOKEN", "-"),
		one("HM_HA_TOKEN_FILE", []string{"/f/token"}),
		one("HM_DATA_DIR", []string{"/d", "d", "./d", "/d/../e"}),
		one("HM_HA_CA_FILE", []string{"/f/ca", "/f/no-pem", "/f/missing", "ca"}),
		one("HM_TLS_CERT", []string{"/c/a.pem", "a.pem"}), one("HM_TLS_KEY", []string{"/c/a.pem"}),
		one("HM_TLS_CERT", []string{"/c/a.pem", "a.pem"}, "HM_TLS_KEY", "/c/k.pem"), one("HM_TLS_KEY", []string{"k.pem"}, "HM_TLS_CERT", "/c/a.pem"),
		one("HM_PROXY", []string{"192.0.2.1", "::ffff:192.0.2.1", "192.0.2.0/24", "0.0.0.0", "::ffff:0.0.0.0", "224.0.0.1", "fe80::1%eth0", "proxy", "192.0.2.1,192.0.2.2"}, "HM_PUBLIC_URL", "https://hm.example.org"),
		one("HM_PROXY", []string{"192.0.2.1"}), one("HM_PROXY", []string{"192.0.2.1"}, "HM_PUBLIC_URL", "http://localhost"),
		one("HM_MCP_ADDR", []string{"127.0.0.1:1", "localhost:1", "[::1]:1", ":1", "0.0.0.0:1", "192.0.2.9:1", "hm:1", "x"}),
		one("HM_MCP_ADDR", []string{":1", "192.0.2.9:1", "x"}, tls...), one("HM_PUBLIC_URL", []string{"-", "https://hm.example.org"}, tls...),
		one("HM_MCP_ADDR", []string{":1", "x"}, "HM_PROXY", "192.0.2.1", "HM_PUBLIC_URL", "https://hm.example.org"),
		one("HM_PDP_ADDR", []string{"127.0.0.1:2", ":2", "0.0.0.0:2", "x"}), one("HM_PDP_ADDR", []string{":2"}, tls...),
		one("HM_INGRESS_ADDR", []string{"127.0.0.1:3", ":3", ":0", ":65536", ":x", "x"}, "HM_INGRESS_PROXY", "192.0.2.3"), one("HM_INGRESS_ADDR", []string{":3"}),
		one("HM_INGRESS_PROXY", []string{"192.0.2.3"}),
		one("HM_INGRESS_PROXY", []string{"192.0.2.0/24", "0.0.0.0", "::", "ff02::1", "fe80::1%eth0", "ha", "::ffff:192.0.2.3"}, "HM_INGRESS_ADDR", ":3"),
		one("HM_APPROVAL_TIMEOUT", []string{"30", "600", "29", "601", "0", "-1", "x", "1.5", " 60", "99999999999999999999", "9223372036854775807"}),
		one("HM_APPROVAL_WAIT", []string{"5", "55", "4", "56", "0", "x", "50s"}),
		one("HM_DPOP", []string{"off", "optional", "required", "Required", "x"}), one("HM_CT_WATCH", []string{"on", "off", "ON", "true"}),
		one("HM_CT_SSLMATE_KEY", []string{"k3y", "a b", strings.Repeat("k", 257)}), one("HM_CT_SSLMATE_KEY_FILE", []string{"/f/key", "/f/key-bad", "/f/empty", "/f/token-group", "/f/dir", "/f/missing"}),
		one("HM_CT_SSLMATE_KEY_FILE", []string{"/f/key"}, "HM_CT_SSLMATE_KEY", "k3y"),
		one("HM_LOG_LEVEL", []string{"debug", "info", "warning", "error", "warn", "INFO"}),
		one("HM_PUBLIC_URL", append(tableURLs(), "http://localhost:8765", "http://127.0.0.1", "http://[::1]:1")), one("HM_HA_BROWSER_URL", tableURLs()),
		[]tableCase{{name: "everything", env: map[string]string{"HM_HA_URL": "wss://ha.example.org", "HM_HA_TOKEN": "-", "HM_HA_TOKEN_FILE": "/f/token", "HM_DATA_DIR": "/d", "HM_HA_CA_FILE": "/f/ca",
			"HM_TLS_CERT": "/c/a", "HM_TLS_KEY": "/c/k", "HM_PROXY": "192.0.2.1", "HM_MCP_ADDR": ":1", "HM_PDP_ADDR": "[::1]:2", "HM_INGRESS_ADDR": ":3", "HM_INGRESS_PROXY": "192.0.2.3",
			"HM_APPROVAL_TIMEOUT": "60", "HM_APPROVAL_WAIT": "10", "HM_DPOP": "required", "HM_CT_WATCH": "off", "HM_CT_SSLMATE_KEY": "k3y", "HM_LOG_LEVEL": "debug", "HM_PUBLIC_URL": "https://hm.example.org",
			"HM_HA_BROWSER_URL": "https://ha.example.net"}}},
	)
}

func tableURLs() []string {
	return []string{"https://hm.example.org", "https://HM.example.org:8765/", "http://hm.example.org", "ftp://x", "hm.example.org", "https://", "https://u@x", "https://x/p", "https://x?q", "https://x/?", "https://x#", "https://%zz"}
}

// appCases are the options one by one, and variables of the container mode beside them.
func appCases() []tableCase {
	const least = `"approval_timeout_seconds":120`
	urls := `"public_url":"https://hm.example.org","ha_browser_url":"https://ha.example.org"`
	var out []tableCase
	for _, options := range []string{
		"{}", "{" + least + "}", "", "[", `{"unknown":1}`, "{" + least + "} {}", `{"approval_timeout_seconds":"120"}`, `{"approval_timeout_seconds":1.5}`, `{"approval_timeout_seconds":1e99}`, `null`,
		`{"approval_timeout_seconds":29}`, `{"approval_timeout_seconds":601}`, `{"approval_timeout_seconds":-1}`, `{"Approval_Timeout_Seconds":60}`,
	} {
		out = append(out, tableCase{name: "options " + options, options: options})
	}
	for _, more := range []string{
		`"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem"`, `"tls_certfile":"a.pem"`, `"tls_keyfile":"a.pem"`, `"tls_certfile":"../a","tls_keyfile":"k"`, `"tls_certfile":"a","tls_keyfile":"x/k"`,
		`"tls_certfile":"a b","tls_keyfile":"k"`, `"tls_certfile":"a","tls_keyfile":"k\n"`, `"tls_certfile":".a","tls_keyfile":"k"`, `"tls_certfile":"a\\b","tls_keyfile":"k"`,
		`"approval_wait_seconds":0`, `"approval_wait_seconds":5`, `"approval_wait_seconds":4`, `"approval_wait_seconds":56`, `"approval_wait_seconds":-1`,
		`"log_level":"debug"`, `"log_level":"warning"`, `"log_level":"warn"`, `"dpop":"optional"`, `"dpop":"required"`, `"dpop":"x"`, `"ct_watch":"on"`, `"ct_watch":"off"`, `"ct_watch":"x"`,
		`"ct_sslmate_key":"k3y"`, `"ct_sslmate_key":"a b"`, urls, `"public_url":"https://hm.example.org"`, `"ha_browser_url":"https://ha.example.org"`, `"public_url":"http://hm.example.org"`,
		`"public_url":"http://localhost","ha_browser_url":"http://ha.example.org"`, `"public_url":"https://x/p"`, `"ha_browser_url":"x"`,
		urls + `,"tls_certfile":"a","tls_keyfile":"k","dpop":"required","ct_watch":"off","ct_sslmate_key":"k3y","log_level":"error","approval_wait_seconds":30`,
	} {
		out = append(out, tableCase{name: "options " + more, options: "{" + least + "," + more + "}"})
	}
	ignored := map[string]string{"HM_HA_URL": "x", "HM_HA_TOKEN": "x", "HM_DATA_DIR": "x", "HM_TLS_CERT": "x", "HM_MCP_ADDR": ":1", "HM_PDP_ADDR": ":2", "HM_INGRESS_ADDR": ":x", "HM_INGRESS_PROXY": "x", "HM_APPROVAL_TIMEOUT": "x",
		"HM_APPROVAL_WAIT": "x", "HM_DPOP": "x", "HM_CT_WATCH": "x", "HM_CT_SSLMATE_KEY": "x y", "HM_LOG_LEVEL": "x", "HM_PUBLIC_URL": "x", "HM_HA_BROWSER_URL": "x", "HM_HA_CA_FILE": "x", "HM_HA_TOKEN_FILE": "x"}
	return append(out, tableCase{name: "variables of the container mode are ignored", options: "{" + least + "}", env: ignored},
		tableCase{name: "HM_PROXY in app mode", options: "[", env: map[string]string{"HM_PROXY": "192.0.2.1"}})
}

// containerWrong and appWrong are one wrong value of each setting. Of every two of them, and
// of all from each on, the table has the error that comes first.
var (
	containerWrong = [][2]string{{"HM_HA_URL", "x"}, {"HM_HA_TOKEN_FILE", "/f/token"}, {"HM_DATA_DIR", "d"}, {"HM_HA_CA_FILE", "ca"}, {"HM_TLS_CERT", "a"}, {"HM_PROXY", "x"}, {"HM_MCP_ADDR", "x"}, {"HM_PDP_ADDR", ":2"},
		{"HM_INGRESS_ADDR", "x"}, {"HM_INGRESS_PROXY", "x"}, {"HM_APPROVAL_TIMEOUT", "x"}, {"HM_APPROVAL_WAIT", "x"}, {"HM_DPOP", "x"}, {"HM_CT_WATCH", "x"}, {"HM_CT_SSLMATE_KEY", "a b"},
		{"HM_LOG_LEVEL", "x"}, {"HM_PUBLIC_URL", "x"}, {"HM_HA_BROWSER_URL", "x"}}
	appWrong = [][2]string{{"unknown", "1"}, {"tls_certfile", `"a"`}, {"approval_timeout_seconds", "1"}, {"approval_wait_seconds", "1"}, {"log_level", `"x"`}, {"dpop", `"x"`}, {"ct_watch", `"x"`}, {"ct_sslmate_key", `"a b"`},
		{"public_url", `"x"`}, {"ha_browser_url", `"x"`}}
)

func wrongTogether() []tableCase {
	var out []tableCase
	for i := range containerWrong {
		sets := [][][2]string{containerWrong[i:]}
		for _, other := range containerWrong[i+1:] {
			sets = append(sets, [][2]string{containerWrong[i], other})
		}
		for _, set := range sets {
			env := map[string]string{}
			for _, kv := range set {
				env[kv[0]] = kv[1]
			}
			out = append(out, tableCase{name: "wrong: " + strings.Join(slices.Sorted(maps.Keys(env)), " "), env: env})
		}
	}
	for i := range appWrong {
		sets := [][][2]string{appWrong[i:]}
		for _, other := range appWrong[i+1:] {
			sets = append(sets, [][2]string{appWrong[i], other})
		}
		for _, set := range sets {
			fields := map[string]string{"approval_timeout_seconds": "120"}
			for _, kv := range set {
				fields[kv[0]] = kv[1]
			}
			var text []string
			for _, k := range slices.Sorted(maps.Keys(fields)) {
				text = append(text, fmt.Sprintf("%q:%s", k, fields[k]))
			}
			options := "{" + strings.Join(text, ",") + "}"
			out = append(out, tableCase{name: "wrong: " + options, options: options})
		}
	}
	return out
}

// result runs one case and describes everything that came of it.
func (c tableCase) result(t *testing.T, ca string) string {
	env := map[string]string{}
	if c.options == "" && !strings.HasPrefix(c.name, "options") {
		maps.Copy(env, tableContainer)
	} else {
		env["SUPERVISOR_TOKEN"] = "sup3rvisor"
	}
	maps.Copy(env, c.env)
	maps.DeleteFunc(env, func(_, v string) bool { return v == "-" })
	var unset []string
	lines, err := loadedTable(tableEnv{
		getenv: func(k string) string { return env[k] },
		readFile: func(name string) ([]byte, error) {
			switch f, ok := tableFiles[name]; {
			case name == "/data/options.json":
				return []byte(c.options), nil
			case name == "/f/ca":
				return []byte(ca), nil
			case ok:
				return []byte(f.data), nil
			}
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		},
		stat: func(name string) (fs.FileInfo, error) {
			if f, ok := tableFiles[name]; ok {
				return fileInfo(f.mode), nil
			}
			return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		},
		unsetenv: func(k string) error { unset = append(unset, k); return nil },
	})
	if err != nil {
		if !errors.Is(err, ErrInvalid) || lines != nil {
			t.Errorf("%s: %v, %v", c.name, lines, err)
		}
		return "error " + err.Error() + "\nreason " + Reason(err) + "\n"
	}
	return strings.Join(append(lines, fmt.Sprintf("unset=%v", unset)), "\n") + "\n"
}

func TestConfigurationTable(t *testing.T) {
	ca := testCA(t)
	var b strings.Builder
	for _, c := range slices.Concat(containerCases(), appCases(), wrongTogether()) {
		result := c.result(t, ca)
		if strings.HasPrefix(c.name, "wrong") {
			_, result, _ = strings.Cut(result, "\n")
		}
		fmt.Fprintf(&b, "## %.300s\n%s\n", c.name, result)
	}
	const golden = "testdata/table.golden"
	if *updateTable {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	got, want := strings.Split(b.String(), "\n## "), strings.Split(string(data), "\n## ")
	if len(got) != len(want) || len(got) < 300 {
		t.Fatalf("%d cases, %d in %s", len(got), len(want), golden)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("case %d\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}

// A secret that cannot be taken out of the environment stops the start.
func TestConfigurationTableWithoutUnsetenv(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"HM_HA_TOKEN": tableContainer, "HM_CT_SSLMATE_KEY": {"HM_HA_URL": "ws://127.0.0.1", "HM_HA_TOKEN_FILE": "/f/token", "HM_CT_SSLMATE_KEY": "k3y"},
	} {
		_, err := loadedTable(tableEnv{getenv: func(k string) string { return env[k] }, readFile: files(map[string]string{"/f/token": "x"}), stat: statAs(0o600),
			unsetenv: func(string) error { return errors.New("no") }})
		if want := "cannot remove " + name + " from the environment: no"; err == nil || Reason(err) != want || !errors.Is(err, ErrInvalid) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}
