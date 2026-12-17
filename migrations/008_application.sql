-- +goose Up
-- Existing timestamp values keep their original representation. No backfill.
ALTER TABLE event ALTER COLUMN reg_open_date DROP NOT NULL;
ALTER TABLE event ADD COLUMN revision bigint NOT NULL DEFAULT 1;
ALTER TABLE feed ADD COLUMN revision bigint NOT NULL DEFAULT 1;
ALTER TABLE member ADD COLUMN revision bigint NOT NULL DEFAULT 1;
ALTER TABLE club ADD COLUMN revision bigint NOT NULL DEFAULT 1;
ALTER TABLE club ADD COLUMN album_revision bigint NOT NULL DEFAULT 1;

CREATE TABLE app_session (
    digest bytea PRIMARY KEY CHECK(octet_length(digest)=32),
    member_id integer NOT NULL REFERENCES member(id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL
);
CREATE INDEX app_session_member_idx ON app_session(member_id);
CREATE INDEX app_session_expiry_idx ON app_session(expires_at);

-- A reservation survives failures after the object upload but before SQL commit.
-- Never treat a reservation or its age alone as permission to delete an object.
CREATE TABLE upload_reservation (
    bucket text NOT NULL,
    object_key text NOT NULL,
    started_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (bucket,object_key)
);
CREATE INDEX event_public_date_idx ON event(date,id) WHERE approved;
CREATE INDEX feed_public_date_idx ON feed(created_at DESC,id DESC) WHERE approved;
CREATE INDEX club_org_member_idx ON club_org(member_id,club_id);
CREATE INDEX club_org_club_idx ON club_org(club_id);
CREATE INDEX club_parent_idx ON club(parent_id);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'Forward-only migration. Restore a verified backup before accepting writes.';
END $$;
-- +goose StatementEnd
