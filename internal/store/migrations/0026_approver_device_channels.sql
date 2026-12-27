-- SPDX-License-Identifier: AGPL-3.0-or-later
-- The approvers' devices become channels of an adapter (gateway step 5b, #238): a device is
-- the adapter that delivers to it, the kind of channel and its address as the adapter knows
-- it (platform.Channel). Every device so far is a phone or another device with Home
-- Assistant's Companion App: adapter 'hass', kind 'push', and its notify service as address;
-- the switch for critical requests stays as it was. A person has a device once per adapter,
-- kind and address. SQLite cannot change a primary key, so the table is rebuilt; no table
-- refers to it.

-- +goose Up
CREATE TABLE approver_devices_new (
    user_id  TEXT NOT NULL REFERENCES approvers (user_id) ON DELETE CASCADE,
    adapter  TEXT NOT NULL DEFAULT 'hass' CHECK (adapter <> ''),
    kind     TEXT NOT NULL DEFAULT 'push' CHECK (kind <> ''),
    address  TEXT NOT NULL CHECK (address <> ''),
    critical INTEGER NOT NULL DEFAULT 1 CHECK (critical IN (0, 1)),
    PRIMARY KEY (user_id, adapter, kind, address)
) STRICT;
INSERT INTO approver_devices_new (user_id, adapter, kind, address, critical)
    SELECT user_id, 'hass', 'push', notify_service, critical FROM approver_devices;
DROP TABLE approver_devices;
ALTER TABLE approver_devices_new RENAME TO approver_devices;

-- Down is lossy: only the push channels of 'hass' fit the table of before; devices of any
-- other adapter or kind are dropped. The store never runs it (it refuses a database
-- newer than the binary instead), it is kept like the Down sections of the migrations
-- before.
-- +goose Down
CREATE TABLE approver_devices_old (
    user_id        TEXT NOT NULL REFERENCES approvers (user_id) ON DELETE CASCADE,
    notify_service TEXT NOT NULL,
    critical       INTEGER NOT NULL DEFAULT 1 CHECK (critical IN (0, 1)),
    PRIMARY KEY (user_id, notify_service)
) STRICT;
INSERT INTO approver_devices_old (user_id, notify_service, critical)
    SELECT user_id, address, critical FROM approver_devices WHERE adapter = 'hass' AND kind = 'push';
DROP TABLE approver_devices;
ALTER TABLE approver_devices_old RENAME TO approver_devices;
