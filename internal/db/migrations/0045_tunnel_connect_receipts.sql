-- Keep a bounded set of spent connect identities for the current enrollment.
-- Session tokens are derived from authenticated input and are never stored.
CREATE TABLE tunnel_connect_receipts (
    workspace_id uuid NOT NULL,
    tunnel_id uuid NOT NULL,
    nonce_hash text NOT NULL,
    request_hash text NOT NULL,
    generation bigint NOT NULL CHECK (generation > 0),
    PRIMARY KEY (workspace_id,tunnel_id,nonce_hash),
    FOREIGN KEY (workspace_id,tunnel_id) REFERENCES named_tunnels(workspace_id,id) ON DELETE CASCADE
);
