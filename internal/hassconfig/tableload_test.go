// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"

	"github.com/home-mandate/ha-home-mandate/server"
)

// tableEnv is the process environment of a case of the table (TestConfigurationTable).
type tableEnv struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	stat     func(string) (fs.FileInfo, error)
	unsetenv func(string) error
}

// ErrInvalid is what every error of the table wraps.
var ErrInvalid = server.ErrInvalidConfig

// Reason is the text the start logs for err.
func Reason(err error) string {
	var log bytes.Buffer
	server.StartFailed(&log, "", err)
	var line struct{ Error string }
	if err := json.Unmarshal(log.Bytes(), &line); err != nil {
		return err.Error()
	}
	return line.Error
}

// loadedTable loads the configuration of e and lists every value of it. Only this function
// knows how the configuration is composed; the table and its results do not.
func loadedTable(e tableEnv) ([]string, error) {
	c, err := Load(server.Env{Getenv: e.getenv, ReadFile: e.readFile, Stat: e.stat, Unsetenv: e.unsetenv})
	if err != nil {
		return nil, err
	}
	return []string{
		c.String(),
		fmt.Sprintf("mode=%s data=%s cert=%s key=%s mcp=%s proxy=%v pdp=%s public=%s", c.Mode, c.DataDir, c.TLSCert, c.TLSKey, c.MCPAddr, c.Proxy, c.PDPAddr, c.PublicURL),
		fmt.Sprintf("ui=%s ui_proxy=%v timeout=%v wait=%v log=%v dpop=%s ct=%t ct_key=%s", c.UIAddr, c.UIProxy, c.ApprovalTimeout, c.ApprovalWait, c.LogLevel, c.DPoP, c.CTWatch, string(c.CTKey)),
		fmt.Sprintf("ha=%s token=%.20q (%d) plaintext=%v %v roots=%t", c.HAURL, string(c.HAToken), len(c.HAToken), c.HAPlaintext.Hosts, c.HAPlaintext.Network, c.HARootCAs != nil),
		fmt.Sprintf("ha_browser=%s ha_http=%s ha_user=%s ha_name=%s", c.HABrowserURL, c.HAHTTPURL, c.HAUserURL, c.HAServerName),
	}, nil
}
