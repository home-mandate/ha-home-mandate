// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// State is an entity state from get_states.
type State struct {
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	Attributes  map[string]any `json:"attributes"`
	LastChanged time.Time      `json:"last_changed"`
	LastUpdated time.Time      `json:"last_updated"`
	Context     EventContext   `json:"context"`
}

// EntityEntry is an entry of the entity registry.
type EntityEntry struct {
	ID             string   `json:"id"`
	EntityID       string   `json:"entity_id"`
	DeviceID       string   `json:"device_id"`
	AreaID         string   `json:"area_id"`
	Platform       string   `json:"platform"`
	Name           string   `json:"name"`
	EntityCategory string   `json:"entity_category"`
	DisabledBy     string   `json:"disabled_by"`
	HiddenBy       string   `json:"hidden_by"`
	HasEntityName  bool     `json:"has_entity_name"`
	Labels         []string `json:"labels"`
}

// RegistryClass is the device class an entry of the entity registry gives its entity,
// as config/entity_registry/get_entries returns it (config/entity_registry/list leaves it
// out): DeviceClass is what the user set in Home Assistant, OriginalDeviceClass what the
// integration gave it; "" for none (null).
type RegistryClass struct {
	EntityID            string `json:"entity_id"`
	DeviceClass         string `json:"device_class"`
	OriginalDeviceClass string `json:"original_device_class"`
}

// Class is the class of the entity: the user's setting, else the integration's.
func (r RegistryClass) Class() string {
	if r.DeviceClass != "" {
		return r.DeviceClass
	}
	return r.OriginalDeviceClass
}

// Device is an entry of the device registry.
type Device struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	NameByUser   string   `json:"name_by_user"`
	AreaID       string   `json:"area_id"`
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	DisabledBy   string   `json:"disabled_by"`
	Labels       []string `json:"labels"`
	// Identifiers are the integrations' own IDs of the device, e.g. ["mobile_app", <the
	// app's ID of the phone>] for a device of the Companion App.
	Identifiers Identifiers `json:"identifiers"`
}

// Identifiers are pairs of an integration's domain and its ID of a device. One of another
// form is left out, and a list of another form is none: an odd integration must not fail
// the device registry, and a device without the identifier sought is simply not one.
type Identifiers [][2]string

// UnmarshalJSON reads the pairs of strings of data and leaves out everything else.
func (ids *Identifiers) UnmarshalJSON(data []byte) error {
	*ids = nil
	var list []json.RawMessage
	if json.Unmarshal(data, &list) != nil {
		return nil
	}
	for _, raw := range list {
		var pair []string
		if json.Unmarshal(raw, &pair) == nil && len(pair) == 2 {
			*ids = append(*ids, [2]string{pair[0], pair[1]})
		}
	}
	return nil
}

// Area is an entry of the area registry.
type Area struct {
	AreaID  string   `json:"area_id"`
	Name    string   `json:"name"`
	FloorID string   `json:"floor_id"`
	Aliases []string `json:"aliases"`
	Labels  []string `json:"labels"`
}

// Floor is an entry of the floor registry.
type Floor struct {
	FloorID string   `json:"floor_id"`
	Name    string   `json:"name"`
	Level   *int     `json:"level"`
	Aliases []string `json:"aliases"`
}

// Label is an entry of the label registry.
type Label struct {
	LabelID string `json:"label_id"`
	Name    string `json:"name"`
}

// HAConfig is the part of get_config Home-Mandate uses: household time zone, language,
// units, and whether Home Assistant has finished starting.
type HAConfig struct {
	// State is Home Assistant's core state: NOT_RUNNING, STARTING, RUNNING, STOPPING,
	// FINAL_WRITE or STOPPED.
	State        string            `json:"state"`
	Version      string            `json:"version"`
	LocationName string            `json:"location_name"`
	TimeZone     string            `json:"time_zone"`
	Language     string            `json:"language"`
	Country      string            `json:"country"`
	UnitSystem   map[string]string `json:"unit_system"`
}

// KnownState reports whether State is one of Home Assistant's core states.
func (c HAConfig) KnownState() bool {
	switch c.State {
	case "NOT_RUNNING", "STARTING", "RUNNING", "STOPPING", "FINAL_WRITE", "STOPPED":
		return true
	}
	return false
}

// Starting reports whether Home Assistant is still starting: its integrations, and so
// its entities, may not all be loaded yet. One that does not say counts as started.
func (c HAConfig) Starting() bool {
	return c.State == "NOT_RUNNING" || c.State == "STARTING"
}

// Event is an event delivered to a subscription.
type Event struct {
	EventType string          `json:"event_type"`
	Data      json.RawMessage `json:"data"`
	Origin    string          `json:"origin"`
	TimeFired time.Time       `json:"time_fired"`
	Context   EventContext    `json:"context"`
}

// EventContext identifies who caused a state change or event. UserID is how approval
// answers are attributed to a human (ARCHITECTURE section 7).
type EventContext struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
	UserID   string `json:"user_id"`
}

// GetStates returns all entity states.
func (c *Client) GetStates(ctx context.Context) ([]State, error) {
	return call[[]State](ctx, c, "get_states")
}

// ListEntities returns the entity registry.
func (c *Client) ListEntities(ctx context.Context) ([]EntityEntry, error) {
	return call[[]EntityEntry](ctx, c, "config/entity_registry/list")
}

// cmdGetEntries reads entries of the entity registry with their device classes.
const cmdGetEntries = "config/entity_registry/get_entries"

// maxClassesPerCall bounds the entities of one get_entries call, so that neither the
// request nor the answer (about a kilobyte per entry) comes near the read limit.
const maxClassesPerCall = 256

// EntityClasses returns the registry classes of entityIDs, read with get_entries in
// calls of at most maxClassesPerCall entities. An entity without a registry entry has
// none in the map. An answer that names an entity not asked for, gives an entry of
// another entity, or is no map of entries fails the read (ErrProtocol).
func (c *Client) EntityClasses(ctx context.Context, entityIDs []string) (map[string]RegistryClass, error) {
	out := make(map[string]RegistryClass, len(entityIDs))
	for batch := range slices.Chunk(entityIDs, maxClassesPerCall) {
		if err := c.entityClasses(ctx, batch, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// entityClasses reads the classes of the entities of one batch into out.
func (c *Client) entityClasses(ctx context.Context, batch []string, out map[string]RegistryClass) error {
	raw, err := c.request(ctx, command{Type: cmdGetEntries, Fields: map[string]any{"entity_ids": batch}})
	if err != nil {
		return err
	}
	var entries map[string]*RegistryClass
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return fmt.Errorf("%w: %s result: not a map of entries", ErrProtocol, cmdGetEntries)
	}
	asked := make(map[string]bool, len(batch))
	for _, id := range batch {
		asked[id] = true
	}
	for id, e := range entries {
		switch {
		case !asked[id]:
			return fmt.Errorf("%w: %s result: an entity not asked for", ErrProtocol, cmdGetEntries)
		case e == nil:
			// No registry entry.
		case e.EntityID != id:
			return fmt.Errorf("%w: %s result: an entry of another entity", ErrProtocol, cmdGetEntries)
		default:
			out[id] = *e
		}
	}
	return nil
}

// ListDevices returns the device registry.
func (c *Client) ListDevices(ctx context.Context) ([]Device, error) {
	return call[[]Device](ctx, c, "config/device_registry/list")
}

// ListAreas returns the area registry.
func (c *Client) ListAreas(ctx context.Context) ([]Area, error) {
	return call[[]Area](ctx, c, "config/area_registry/list")
}

// ListFloors returns the floor registry.
func (c *Client) ListFloors(ctx context.Context) ([]Floor, error) {
	return call[[]Floor](ctx, c, "config/floor_registry/list")
}

// ListLabels returns the label registry.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	return call[[]Label](ctx, c, "config/label_registry/list")
}

// GetConfig returns the Home Assistant configuration.
func (c *Client) GetConfig(ctx context.Context) (HAConfig, error) {
	return call[HAConfig](ctx, c, "get_config")
}

func call[T any](ctx context.Context, c *Client, typ string) (T, error) {
	var out T
	raw, err := c.request(ctx, command{Type: typ})
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("%w: %s result: %w", ErrProtocol, typ, err)
	}
	return out, nil
}
