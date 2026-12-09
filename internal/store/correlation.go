package store

import "context"

type CorrelationLink struct {
	Kind  string `json:"kind" enum:"capture,workflow,delivery,connector,publication,incident,replay"`
	ID    string `json:"id" format:"uuid"`
	ViaID string `json:"via_id" format:"uuid"`
}
type CorrelationResult struct {
	Links     []CorrelationLink `json:"links"`
	Truncated bool              `json:"truncated"`
}

type CorrelationGrants struct {
	Captures, Workflows, Deliveries, Publications, Incidents bool
	ConnectorActions                                         []string
}

func (s *Store) Correlation(ctx context.Context, ws, kind, id string, g CorrelationGrants) (CorrelationResult, error) {
	result := CorrelationResult{Links: []CorrelationLink{}}
	var exists bool
	err := s.Pool.QueryRow(ctx, `SELECT CASE $2 WHEN 'capture' THEN EXISTS(
		SELECT FROM events WHERE (workspace_id,id)=($1,$3))
		WHEN 'workflow' THEN EXISTS(SELECT FROM workflow_runs WHERE (workspace_id,id)=($1,$3))
		END`, ws, kind, id).Scan(&exists)
	if err != nil {
		return result, err
	}
	if !exists {
		return result, ErrNotFound
	}
	rows, err := queryAll[CorrelationLink](ctx, s.Pool, `WITH
		runs AS MATERIALIZED (
			SELECT id,source_event_id FROM workflow_runs WHERE workspace_id=$1 AND $4
			AND (($2='workflow' AND root_id=(SELECT root_id FROM workflow_runs WHERE (workspace_id,id)=($1,$3)))
				OR ($2='capture' AND (source_event_id=$3 OR root_id IN (SELECT id FROM workflow_runs
				WHERE workspace_id=$1 AND source_event_id=$3))))
			ORDER BY id LIMIT 101
		), steps AS MATERIALIZED (
			SELECT s.run_id,s.delivery_id,s.publication_id FROM workflow_steps s JOIN runs r ON r.id=s.run_id
			WHERE s.workspace_id=$1 AND (s.delivery_id IS NOT NULL OR s.publication_id IS NOT NULL)
		), effects AS MATERIALIZED (
			SELECT d.id,d.replay_id,$3::uuid AS via_id FROM deliveries d
			WHERE d.workspace_id=$1 AND $5 AND $2='capture' AND event_id=$3 AND d.connector_id IS NULL AND d.destination_id IS NOT NULL
			UNION
			SELECT d.id,d.replay_id,s.run_id FROM steps s JOIN deliveries d ON (d.workspace_id,d.id)=($1,s.delivery_id) WHERE $5 AND d.event_id IS NOT NULL AND d.connector_id IS NULL AND d.destination_id IS NOT NULL
		), links AS (
			SELECT 'workflow' AS kind,r.id,$3::uuid AS via_id FROM runs r WHERE r.id<>$3
			UNION
			SELECT 'capture',r.source_event_id,r.id FROM runs r WHERE $2='workflow' AND $6
			  AND EXISTS(SELECT FROM events e WHERE (e.workspace_id,e.id)=($1,r.source_event_id))
			UNION
			SELECT 'delivery',e.id,e.via_id FROM effects e
			UNION
			SELECT 'connector',b.id,s.run_id FROM steps s
			JOIN deliveries d ON (d.workspace_id,d.id)=($1,s.delivery_id)
			JOIN connector_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
			WHERE b.action=ANY($7::text[])
			UNION
			SELECT 'publication',p.id,s.run_id FROM steps s JOIN publications p ON (p.workspace_id,p.id)=($1,s.publication_id) WHERE $8
			UNION
			SELECT 'incident',t.incident_id,r.id FROM runs r JOIN monitor_observations o ON (o.workspace_id,o.workflow_run_id)=($1,r.id)
			    JOIN incident_timeline t ON (t.workspace_id,t.observation_id)=($1,o.id) WHERE $9
			UNION
			SELECT 'replay',e.replay_id,e.id FROM effects e WHERE e.replay_id IS NOT NULL
			UNION
			SELECT 'replay',i.replay_id,$3::uuid FROM sequence_replay_items i
			WHERE i.workspace_id=$1 AND $5 AND $2='capture' AND i.event_id=$3
		)
		SELECT kind,id,via_id FROM links ORDER BY kind,id,via_id LIMIT 101`, ws, kind, id,
		g.Workflows, g.Deliveries, g.Captures, g.ConnectorActions, g.Publications, g.Incidents)
	if err != nil {
		return result, err
	}
	result.Truncated = len(rows) > 100
	result.Links = rows[:min(100, len(rows))]
	return result, nil
}
