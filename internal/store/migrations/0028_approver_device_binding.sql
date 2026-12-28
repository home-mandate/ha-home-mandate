-- SPDX-License-Identifier: AGPL-3.0-or-later
-- An approver's device keeps the adapter's binding of its device (#297, gateway step
-- 6c-1): an opaque, lasting identity the adapter gave it, for Home Assistant the ID of the
-- device registry of the phone behind the notify service (platform.Channel.Binding). The
-- address stays the notify service. Every device so far has none: the gateway binds it at
-- its first resolution after the update if exactly one phone has its service; otherwise
-- needs_choice is set, and only an administrator's choice binds it from then on. Empty is no binding: NULL.

-- +goose Up
ALTER TABLE approver_devices ADD COLUMN binding TEXT CHECK (binding IS NULL OR binding <> '');
ALTER TABLE approver_devices ADD COLUMN needs_choice INTEGER NOT NULL DEFAULT 0
    CHECK (needs_choice IN (0, 1) AND (needs_choice = 0 OR binding IS NULL));

-- Down is lossy: the bindings and the marks are dropped, and the gateway of before sends to the notify
-- services without them. The store never runs it (it refuses a database newer than the
-- binary instead), it is kept like the Down sections of the migrations before.
-- +goose Down
ALTER TABLE approver_devices DROP COLUMN needs_choice;
ALTER TABLE approver_devices DROP COLUMN binding;
