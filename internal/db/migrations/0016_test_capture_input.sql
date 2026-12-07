-- NULL on a capture-derived case means its original input and assertions
-- predate representation tracking. Keep these available for audited review.
ALTER TABLE test_cases ADD COLUMN capture_input text
    CHECK (capture_input IS NULL OR (capture_input IN ('original', 'projected') AND source_event_id IS NOT NULL));
