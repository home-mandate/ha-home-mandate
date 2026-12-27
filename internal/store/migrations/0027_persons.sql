-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Persons of the gateway and their logins (gateway step 6b, #238, S6-F3): a person is
-- the gateway's own, a login is an account of a source (an adapter's sign-in, e.g.
-- 'hass') that the person signs in or answers with. A login exists once per source and
-- subject and belongs to exactly one person; a person may have several. confirmed says
-- how the login came to the person (internal/people checks its values). Every approver
-- so far is a Home Assistant user: each becomes a person with the same ID (decision
-- G-E5: Home Assistant's people keep their IDs) and a login of 'hass' with that ID as
-- subject, confirmed by this migration. An approver is a person from now on, and
-- removing a person removes their logins, their approver entry and its devices.
-- SQLite cannot add a foreign key, so both approver tables are rebuilt (child table
-- first; renaming rewrites the foreign key of the devices, as in 0009). No other table
-- refers to them.

-- +goose Up
CREATE TABLE persons (
    id         TEXT PRIMARY KEY NOT NULL CHECK (id <> ''),
    created_at TEXT NOT NULL
) STRICT;

CREATE TABLE person_logins (
    person_id TEXT NOT NULL REFERENCES persons (id) ON DELETE CASCADE,
    source    TEXT NOT NULL CHECK (source <> ''),
    subject   TEXT NOT NULL CHECK (subject <> ''),
    since     TEXT NOT NULL,
    confirmed TEXT NOT NULL CHECK (confirmed <> ''),
    PRIMARY KEY (source, subject)
) STRICT;
CREATE INDEX person_logins_person ON person_logins (person_id);

INSERT INTO persons (id, created_at) SELECT user_id, created_at FROM approvers;
INSERT INTO person_logins (person_id, source, subject, since, confirmed)
    SELECT user_id, 'hass', user_id, created_at, 'migration' FROM approvers;

CREATE TABLE approvers_new (
    user_id     TEXT PRIMARY KEY NOT NULL REFERENCES persons (id) ON DELETE CASCADE,
    language    TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    ui          INTEGER NOT NULL DEFAULT 0 CHECK (ui IN (0, 1)),
    ui_critical INTEGER NOT NULL DEFAULT 0 CHECK (ui_critical IN (0, 1) AND ui_critical <= ui)
) STRICT;
INSERT INTO approvers_new (user_id, language, created_at, ui, ui_critical)
    SELECT user_id, language, created_at, ui, ui_critical FROM approvers;

CREATE TABLE approver_devices_new (
    user_id  TEXT NOT NULL REFERENCES approvers_new (user_id) ON DELETE CASCADE,
    adapter  TEXT NOT NULL DEFAULT 'hass' CHECK (adapter <> ''),
    kind     TEXT NOT NULL DEFAULT 'push' CHECK (kind <> ''),
    address  TEXT NOT NULL CHECK (address <> ''),
    critical INTEGER NOT NULL DEFAULT 1 CHECK (critical IN (0, 1)),
    PRIMARY KEY (user_id, adapter, kind, address)
) STRICT;
INSERT INTO approver_devices_new (user_id, adapter, kind, address, critical)
    SELECT user_id, adapter, kind, address, critical FROM approver_devices;

DROP TABLE approver_devices;
DROP TABLE approvers;
ALTER TABLE approvers_new RENAME TO approvers;
ALTER TABLE approver_devices_new RENAME TO approver_devices;

-- Down is lossy: the persons and their logins are dropped, also those of people who are
-- no approvers, and the approvers lose their foreign key. The store never runs it (it
-- refuses a database newer than the binary instead), it is kept like the Down sections
-- of the migrations before.
-- +goose Down
CREATE TABLE approvers_old (
    user_id     TEXT PRIMARY KEY NOT NULL,
    language    TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    ui          INTEGER NOT NULL DEFAULT 0 CHECK (ui IN (0, 1)),
    ui_critical INTEGER NOT NULL DEFAULT 0 CHECK (ui_critical IN (0, 1) AND ui_critical <= ui)
) STRICT;
INSERT INTO approvers_old (user_id, language, created_at, ui, ui_critical)
    SELECT user_id, language, created_at, ui, ui_critical FROM approvers;
CREATE TABLE approver_devices_old (
    user_id  TEXT NOT NULL REFERENCES approvers_old (user_id) ON DELETE CASCADE,
    adapter  TEXT NOT NULL DEFAULT 'hass' CHECK (adapter <> ''),
    kind     TEXT NOT NULL DEFAULT 'push' CHECK (kind <> ''),
    address  TEXT NOT NULL CHECK (address <> ''),
    critical INTEGER NOT NULL DEFAULT 1 CHECK (critical IN (0, 1)),
    PRIMARY KEY (user_id, adapter, kind, address)
) STRICT;
INSERT INTO approver_devices_old (user_id, adapter, kind, address, critical)
    SELECT user_id, adapter, kind, address, critical FROM approver_devices;
DROP TABLE approver_devices;
DROP TABLE approvers;
ALTER TABLE approvers_old RENAME TO approvers;
ALTER TABLE approver_devices_old RENAME TO approver_devices;
DROP TABLE person_logins;
DROP TABLE persons;
