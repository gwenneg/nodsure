-- +goose Up
-- The commit a review compared the PR's head with: the merge base of the base branch and the head
-- when the review started. `make continue` builds the review's package again from it. Empty for a
-- review from before review packages, which ran in the code at its head alone.
ALTER TABLE reviews ADD COLUMN base_sha TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE reviews DROP COLUMN base_sha;
