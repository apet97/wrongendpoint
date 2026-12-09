ALTER TABLE deliveries
    ADD COLUMN synchronous_uses_mapping boolean NOT NULL DEFAULT false,
    ADD COLUMN automation_content_type text,
    ADD CHECK (NOT synchronous_uses_mapping OR
        (trigger='synchronous' AND synchronous_action IN ('http_client.run','proxy.forward','proxy.mirror'))),
    ADD CHECK (automation_content_type IS NULL OR (trigger='workflow' AND
        automation_content_type IN ('application/json','application/xml','text/csv','application/x-www-form-urlencoded')));
