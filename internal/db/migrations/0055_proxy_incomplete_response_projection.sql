-- Incomplete responses from older writers lack a trailer-aware projection.
-- Keep their receipts and retention deadlines, and deny reveal of their bytes.
ALTER TABLE proxy_exchanges ADD COLUMN incomplete_response_projected boolean NOT NULL DEFAULT false;
