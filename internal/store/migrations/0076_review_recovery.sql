CREATE TABLE review_recoveries (
    pull_request_id uuid NOT NULL REFERENCES pull_requests (id) ON DELETE CASCADE,
    account_id uuid NOT NULL REFERENCES accounts (id),
    head_sha text NOT NULL,
    request_id text NOT NULL,
    requested_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (pull_request_id, head_sha)
);

ALTER TABLE review_recoveries ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_isolation ON review_recoveries
    USING      (account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
