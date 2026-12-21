-- What a forge refused kritika, for the dashboard: a review that completed
-- while its inline comments, commit status, approval or commit of fixes did
-- not land, and an account whose repositories could not be listed or polled.
-- Recording is best effort, so a problem is not proof of what the forge
-- holds. A row of a review keeps its pull request, and an account's has
-- neither. The leader sweeps the rows with the model calls.
CREATE TABLE problems (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      uuid        NOT NULL REFERENCES accounts (id),
    kind            text        NOT NULL,
    pull_request_id uuid        REFERENCES pull_requests (id),
    review_id       uuid        REFERENCES reviews (id),
    error           text        NOT NULL,
    count           bigint      NOT NULL DEFAULT 1 CHECK (count > 0),
    first_seen_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (account_id, kind, pull_request_id, review_id)
);
CREATE INDEX problems_account_seen_idx ON problems (account_id, last_seen_at DESC);
CREATE INDEX problems_last_seen_idx ON problems (last_seen_at);

ALTER TABLE problems ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_isolation ON problems
    USING      (account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
