-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Idempotency keys of direct actions (an allow, no confirmation; SPEC-v0 section 11.1
-- item 12): the same key of the same agent within 24 hours returns the outcome of the
-- first call and sends nothing again. Approval requests keep their key in
-- approval_journal; one key names one call in either table.
--
-- params_digest is the fingerprint of the effective call, as in approval_journal. A row
-- is written as running and committed before Home Assistant is called, and gets the
-- outcome when the execution has ended: status as the agent was told (executed, failed,
-- denied, unavailable) and error, the code after it. At start a row still running is set
-- to failed/outcome_unknown: the command may have reached Home Assistant. Rows are
-- deleted 24 hours after created_at, and with their agent when it is removed.

-- +goose Up
CREATE TABLE direct_keys (
    client_id       TEXT NOT NULL,
    idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) BETWEEN 8 AND 64),
    entity_id       TEXT NOT NULL,
    params_digest   TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('running', 'executed', 'failed', 'denied', 'unavailable')),
    error           TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    ended_at        TEXT,
    PRIMARY KEY (client_id, idempotency_key),
    CHECK ((status = 'running') = (ended_at IS NULL))
) STRICT;
CREATE INDEX direct_keys_created ON direct_keys (created_at);

-- +goose Down
DROP INDEX direct_keys_created;
DROP TABLE direct_keys;
