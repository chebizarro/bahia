-- The Hive CI result index has written image_repo, image_tag and image_digest
-- since results began carrying the built image, but no migration created the
-- columns: every result upsert failed with SQLSTATE 42703 on a fresh database.
ALTER TABLE hiveci_workflow_results
  ADD COLUMN IF NOT EXISTS image_repo TEXT,
  ADD COLUMN IF NOT EXISTS image_tag TEXT,
  ADD COLUMN IF NOT EXISTS image_digest TEXT;
