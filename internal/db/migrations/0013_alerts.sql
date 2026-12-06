CREATE TABLE alert_rules (
 id uuid PRIMARY KEY,
 workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 name text NOT NULL,
 kind text NOT NULL CHECK(kind IN ('destination_failing','dead_letters_over','queue_oldest_due_over')),
 threshold integer NOT NULL CHECK(threshold >= 0),
 subject_destination_id uuid,
 destination_id uuid NOT NULL,
 format text NOT NULL CHECK(format IN ('generic','slack')),
 cooldown_seconds integer NOT NULL CHECK(cooldown_seconds BETWEEN 1 AND 604800),
 enabled boolean NOT NULL DEFAULT true,
 next_check timestamptz NOT NULL DEFAULT now(),
 last_fired_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(workspace_id,destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE,
 FOREIGN KEY(workspace_id,subject_destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE,
 CHECK((subject_destination_id IS NOT NULL) = (kind='destination_failing')),
 CHECK(kind<>'destination_failing' OR threshold>0)
);
CREATE INDEX alert_rules_due ON alert_rules(next_check,id) WHERE enabled;
CREATE INDEX alert_rules_workspace ON alert_rules(workspace_id,id DESC);
CREATE TABLE alert_firings (
 id uuid PRIMARY KEY,
 workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 rule_id uuid NOT NULL,
 subject_destination_id uuid,
 kind text NOT NULL,
 destination_id uuid NOT NULL,
 observed bigint NOT NULL,
 threshold integer NOT NULL,
 fired_at timestamptz NOT NULL DEFAULT now(),
 outcome text NOT NULL DEFAULT 'reserved',
 response_status integer
);
CREATE INDEX alert_firings_workspace ON alert_firings(workspace_id,id DESC);
CREATE INDEX deliveries_workspace_due ON deliveries(workspace_id,next_attempt_at) WHERE status='pending';
