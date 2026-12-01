-- Share links can optionally allow the recipient to download the study as a
-- DICOM ZIP (in addition to viewing it).
--
-- allow_download: default false so every link created before this migration
-- (and every link created without the flag) stays view-only.
--
-- created_by_physician_id: the professional who created a physician share link.
-- Used to charge the weekly professional download quota (professional.weekly_download_limit)
-- when the recipient downloads. Patient-created links keep patient_id and have no quota.
-- ON DELETE SET NULL is fail-closed: a physician link (patient_id NULL) whose creator
-- was removed cannot be downloaded.
ALTER TABLE study_share_links
  ADD COLUMN IF NOT EXISTS allow_download boolean NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS created_by_physician_id uuid REFERENCES physicians(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_study_share_links_created_by_physician_id
  ON study_share_links(created_by_physician_id);
