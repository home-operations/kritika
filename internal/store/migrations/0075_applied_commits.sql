-- What kritika's suggested fixes did to the pull request: applied_onto are
-- the heads that it committed fixes onto, each recorded before it commits,
-- and applied_commits the commits that it made. A pull request with any is
-- one that kritika does not approve unless review.approve.applied allows it,
-- even after a later push removed them. A head among applied_onto moved on
-- to the fixes, or may have, so it is not approved.
ALTER TABLE pull_requests
    ADD COLUMN applied_onto    text[] NOT NULL DEFAULT '{}',
    ADD COLUMN applied_commits text[] NOT NULL DEFAULT '{}';
