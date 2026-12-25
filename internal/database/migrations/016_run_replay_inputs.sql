ALTER TABLE runs
    ADD COLUMN replay_state JSONB CHECK (jsonb_typeof(replay_state) = 'object'),
    ADD COLUMN replay_state_version BIGINT CHECK (replay_state_version >= 0),
    ADD CHECK ((replay_state IS NULL) = (replay_state_version IS NULL));
