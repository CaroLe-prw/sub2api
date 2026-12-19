ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS siwc_estimate_cache_write BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN groups.siwc_estimate_cache_write IS
    'Whether SIWC requests in this group estimate cache write tokens from the uncached prompt';
