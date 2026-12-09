CREATE INDEX gateway_retained_holds_page ON delivery_upgrade_holds(workspace_id,delivery_id DESC)
WHERE gateway_partition IS NOT NULL AND purged_at IS NOT NULL AND settled_at IS NULL;
