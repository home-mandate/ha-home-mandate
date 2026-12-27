// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import "log/slog"

const redacted = "[redacted]"

// Secret holds a credential of the gateway, e.g. the access token of an adapter. It
// formats, logs and encodes as "[redacted]"; only the code that hands it to the platform
// reads the value, with string(s).
type Secret string

func (Secret) String() string { return redacted }

// GoString keeps %#v from printing the value.
func (Secret) GoString() string { return `platform.Secret("` + redacted + `")` }

// LogValue keeps slog from printing the value.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText keeps encoders (JSON, slog's JSON handler) from printing the value.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
