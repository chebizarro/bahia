ALTER TABLE hiveci_workflow_results
  DROP COLUMN IF EXISTS image_digest,
  DROP COLUMN IF EXISTS image_tag,
  DROP COLUMN IF EXISTS image_repo;
