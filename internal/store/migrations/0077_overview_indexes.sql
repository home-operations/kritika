-- The overview lists what finished last, which is not what started last: a
-- whole repository's index can take hours beside the short builds of others.
CREATE INDEX reviews_account_finished_idx ON reviews (account_id, finished_at DESC, id DESC) WHERE finished_at IS NOT NULL;
CREATE INDEX index_runs_account_finished_idx ON index_runs (account_id, finished_at DESC, id DESC) WHERE finished_at IS NOT NULL;
