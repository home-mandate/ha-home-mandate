// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"testing"
)

func TestPermissionHintNamesTheUserAndTheFix(t *testing.T) {
	cause := fmt.Errorf("audit checkpoint key /data/audit-checkpoint.key: %w",
		&fs.PathError{Op: "open", Path: "/data/audit-checkpoint.key", Err: fs.ErrPermission})

	err := permissionHint(cause, 65532, 65532)

	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error = %v, want it to keep fs.ErrPermission", err)
	}
	for _, want := range []string{"/data/audit-checkpoint.key", "runs as uid 65532", "chown 65532:65532", "Running in container mode"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
}

func TestPermissionHintLeavesOtherErrorsAlone(t *testing.T) {
	for _, cause := range []error{nil, fs.ErrNotExist, errors.New("not an Ed25519 seed in base64")} {
		if err := permissionHint(cause, 65532, 65532); err != cause {
			t.Errorf("permissionHint(%v) = %v, want it unchanged", cause, err)
		}
	}
}

func TestRootWarningOnlyInContainerMode(t *testing.T) {
	for _, tc := range []struct {
		inPlatform bool
		uid        int
		want       bool
	}{
		{false, 0, true},
		{false, 65532, false},
		{true, 0, false}, // the Supervisor runs apps as root
	} {
		if got := rootWarning(tc.inPlatform, tc.uid) != ""; got != tc.want {
			t.Errorf("rootWarning(%v, %d) warns = %v, want %v", tc.inPlatform, tc.uid, got, tc.want)
		}
	}
}

// The hint belongs to the setting the log names, the first that cannot be used: beside it
// another one may name a file that cannot be read.
func TestTheHintIsAboutTheSettingInTheLog(t *testing.T) {
	const hint = "Home-Mandate runs as uid"
	unreadable := map[string]string{"HM_CT_SSLMATE_KEY_FILE": "/run/secrets/key"}
	both := map[string]string{"HM_CT_SSLMATE_KEY_FILE": "/run/secrets/key", "HM_DATA_DIR": "rel"}
	for _, tc := range []struct {
		vars   map[string]string
		prefix string // what wraps the error
		want   string
		hinted bool
	}{
		{both, "", "HM_DATA_DIR must be absolute", false},
		{unreadable, "", "HM_CT_SSLMATE_KEY_FILE", true},
		{both, "the settings: ", "the settings: config: invalid configuration: HM_DATA_DIR must be absolute", false},
	} {
		_, err := LoadConfig(Env{Getenv: env(tc.vars), Stat: func(name string) (fs.FileInfo, error) {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
		}, Unsetenv: func(string) error { return nil }}, nil)
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%v: %v", tc.vars, err)
		}
		if tc.prefix != "" {
			err = fmt.Errorf(tc.prefix+"%w", err)
		}
		var log bytes.Buffer
		StartFailed(&log, "", err)
		var line struct{ Msg, Error string }
		if err := json.Unmarshal(log.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if line.Msg != "invalid configuration" || !strings.HasPrefix(line.Error, tc.want) || strings.Contains(line.Error, hint) != tc.hinted {
			t.Errorf("%v: %+v", tc.vars, line)
		}
	}
}

// The warning about root follows the platform, which decides about the user of its apps.
func TestTheStartWarnsOfRootOnlyOutsideThePlatform(t *testing.T) {
	defer func(before func() int) { userID = before }(userID)
	userID = func() int { return 0 }
	for _, inPlatform := range []bool{true, false} {
		logs := &lockedBuffer{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg := Config{InPlatform: inPlatform, DataDir: dataDirFor(t), MCPAddr: "127.0.0.1:0"}
		if code := New(cfg, wholeAdapter(), Program{}, io.MultiWriter(logs, endsOn{"home-mandate started", cancel})).Run(ctx); code != ExitOK {
			t.Errorf("exit %d", code)
		}
		if warned := strings.Contains(logs.String(), `"level":"WARN","msg":"running as root; `); warned == inPlatform {
			t.Errorf("in the platform %v, warned %v: %s", inPlatform, warned, logs)
		}
	}
}
