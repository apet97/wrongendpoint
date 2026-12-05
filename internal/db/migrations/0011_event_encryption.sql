ALTER TABLE workspaces ADD COLUMN encrypt_events boolean NOT NULL DEFAULT false;
ALTER TABLE events ADD COLUMN sealed_meta bytea, ADD COLUMN sealed_details bytea;
ALTER TABLE events ADD CONSTRAINT sealed_event_shape CHECK (
    (sealed_meta IS NULL AND sealed_details IS NULL) OR
    (sealed_meta IS NOT NULL AND sealed_details IS NOT NULL AND headers = '[]'::jsonb AND query = '' AND user_agent = '' AND host = '' AND remote_addr = '' AND request_id = '' AND content_type = '' AND verification IS NULL AND schema_errors IS NULL)
) NOT VALID;
