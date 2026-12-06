ALTER TABLE endpoints ADD COLUMN ip_allowlist text[] NOT NULL DEFAULT '{}', ADD CONSTRAINT endpoint_ip_allowlist_size CHECK (cardinality(ip_allowlist)<=128);
