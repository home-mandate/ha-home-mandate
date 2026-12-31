// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// permissionHint adds the fix to an error from a file this process may not open. In
// container mode Home-Mandate runs unprivileged: the data directory belongs to its user,
// the token file, the certificate and the key must be readable by it (README, "Running
// in container mode"). Other errors are returned unchanged.
func permissionHint(err error, uid, gid int) error {
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return fmt.Errorf("%w; Home-Mandate runs as uid %d (gid %d): make the file readable by this user, "+
		"e.g. chown %d:%d on the host file, and the data directory its own "+
		`(README, "Running in container mode")`, err, uid, gid, uid, gid)
}

// userID is the user of the process; replaced in tests.
var userID = os.Getuid

// rootWarning is the warning for a container started as root; inside a platform the
// platform decides about the user (Config.InPlatform).
func rootWarning(inPlatform bool, uid int) string {
	if inPlatform || uid != 0 {
		return ""
	}
	return `running as root; container mode needs no privileges, run it as an unprivileged user ` +
		`(README, "Running in container mode")`
}
