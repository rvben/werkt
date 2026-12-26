-- Why a queued run waits for the runner. It is null for every other run,
-- including a queued one that only waits for a worker.
ALTER TABLE runs ADD COLUMN wait_reason TEXT
    CHECK (wait_reason IN ('runner_capacity', 'runner_unreachable'));

-- When a run stops waiting for a runner that cannot be reached. A run that waits
-- for capacity as well keeps capacity_deadline for that.
ALTER TABLE runs ADD COLUMN unreachable_deadline TIMESTAMPTZ;

-- The database ends the reason with the wait, because a release without this
-- column can serve the same database after a rollback and leaves it as it is.
CREATE FUNCTION clear_run_wait_reason() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.wait_reason := NULL;
    RETURN NEW;
END
$$;

CREATE TRIGGER clear_run_wait_reason BEFORE UPDATE ON runs
    FOR EACH ROW WHEN (NEW.status <> 'queued' AND NEW.wait_reason IS NOT NULL)
    EXECUTE FUNCTION clear_run_wait_reason();
