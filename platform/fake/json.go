// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// JSON returns a host that passes every message to h, and every answer back, through
// encoding/json, as the wire to an adapter in another process will. What does not come
// back the same (a field without a JSON form, text that is not UTF-8) is reported to tb.
// The host gets what came back through JSON, or the message itself if it could not be
// encoded or decoded.
func JSON(tb testing.TB, h platform.Host) platform.Host {
	return jsonHost{tb: tb, h: h}
}

type jsonHost struct {
	tb testing.TB
	h  platform.Host
}

func (j jsonHost) Status(s platform.Status) { j.h.Status(trip(j.tb, s)) }

func (j jsonHost) Directory(s platform.Snapshot) platform.Ack {
	return trip(j.tb, j.h.Directory(trip(j.tb, s)))
}

func (j jsonHost) Changed(u platform.Update) platform.Ack {
	return trip(j.tb, j.h.Changed(trip(j.tb, u)))
}

func (j jsonHost) States(u platform.StateUpdate) platform.Ack {
	return trip(j.tb, j.h.States(trip(j.tb, u)))
}

// ExecutorJSON returns an executor that passes every command to e, and every result back,
// through encoding/json, as the wire to an adapter in another process will; what does not
// come back the same is reported to tb, as with JSON. The deadline travels in UTC: e gets
// the same instant, without the zone and the monotonic reading of the clock. Nil and
// empty parameters stay apart, and every whole number up to 2^53 comes back bit for bit.
func ExecutorJSON(tb testing.TB, e platform.Executor) platform.Executor {
	return jsonExecutor{tb: tb, e: e}
}

type jsonExecutor struct {
	tb testing.TB
	e  platform.Executor
}

func (j jsonExecutor) Execute(ctx context.Context, c platform.Command) platform.Result {
	c.Deadline = c.Deadline.UTC()
	return trip(j.tb, j.e.Execute(ctx, trip(j.tb, c)))
}

// trip encodes v and decodes it into a new value, refusing unknown fields.
func trip[T any](tb testing.TB, v T) T {
	tb.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		tb.Errorf("JSON: %T cannot be encoded: %v", v, err)
		return v
	}
	var out T
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		tb.Errorf("JSON: %T cannot be decoded: %v", v, err)
		return v
	}
	if !reflect.DeepEqual(inUTC(v), inUTC(out)) {
		tb.Errorf("JSON: %T changes on the way:\n%+v\n%+v", v, v, out)
	}
	return out
}

// inUTC returns v with its times in UTC: JSON keeps the instant, not the zone or the
// monotonic reading.
func inUTC(v any) any {
	switch m := v.(type) {
	case platform.Snapshot:
		m.Started = m.Started.UTC()
		return m
	case platform.Update:
		m.Started = m.Started.UTC()
		return m
	}
	return v
}
