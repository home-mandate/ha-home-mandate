// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"errors"
	"fmt"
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
