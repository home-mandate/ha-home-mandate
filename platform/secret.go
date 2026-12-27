// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"fmt"
	"io"
	"log/slog"
)

const redacted = "[redacted]"

// Secret holds a credential of the gateway, e.g. the access token of an adapter. It
// formats, logs and encodes as "[redacted]"; only the code that hands it to the platform
// reads the value, with string(s).
//
// Two limits of fmt remain: %p prints the value before Format is called (go vet refuses
// %p on a string), and fmt calls no method of a value it reaches through an unexported
// struct field, so a type holding a Secret there must not be printed or must format
// itself (as hass.Client does).
type Secret string

func (Secret) String() string { return redacted }

// GoString keeps %#v from printing the value.
func (Secret) GoString() string { return `platform.Secret("` + redacted + `")` }

// Format redacts for every verb of fmt, also those that would print the bytes of a string
// (%x, %X, %d) and inside structs and slices; %#v gives GoString.
func (s Secret) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, s.GoString())
		return
	}
	_, _ = io.WriteString(f, redacted)
}

// LogValue keeps slog from printing the value.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText keeps encoders (JSON, slog's JSON handler) from printing the value.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
