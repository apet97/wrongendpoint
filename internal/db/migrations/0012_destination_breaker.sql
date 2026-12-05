CREATE TABLE destination_breakers (
 destination_id uuid PRIMARY KEY REFERENCES destinations(id) ON DELETE CASCADE,
 threshold integer NOT NULL CHECK (threshold BETWEEN 1 AND 1000),
 cooldown integer NOT NULL CHECK (cooldown BETWEEN 1 AND 86400),
 streak integer NOT NULL DEFAULT 0,
 generation uuid NOT NULL,
 open_until timestamptz,
 probe_id uuid,
 probe_until timestamptz,
 CHECK ((probe_id IS NULL) = (probe_until IS NULL)),
 CHECK (probe_id IS NULL OR open_until IS NOT NULL)
);
