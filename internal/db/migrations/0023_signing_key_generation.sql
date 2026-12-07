-- A generation is allocated by PostgreSQL at key insertion, including
-- overlapping rotations and older writers. It never depends on clock order.
ALTER TABLE endpoint_secrets ADD COLUMN generation bigint GENERATED ALWAYS AS IDENTITY;
ALTER TABLE endpoint_secrets ADD UNIQUE (generation);
