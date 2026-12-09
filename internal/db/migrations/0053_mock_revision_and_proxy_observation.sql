ALTER TABLE mocks ADD COLUMN rules_revision bigint NOT NULL DEFAULT 1,
    ADD COLUMN rules_bytes bigint NOT NULL DEFAULT 0 CHECK (rules_bytes >= 0);
ALTER TABLE mock_rules ADD COLUMN revision bigint NOT NULL DEFAULT 1,
    ADD COLUMN configuration_bytes integer GENERATED ALWAYS AS (
        256 + octet_length(name) + octet_length(path) + octet_length(method)
        + octet_length(conditions::text) + octet_length(responses::text)
        + coalesce(octet_length(transition::text),0)
    ) STORED;

UPDATE mocks m SET rules_bytes=r.bytes FROM (
    SELECT workspace_id,mock_id,sum(configuration_bytes) AS bytes FROM mock_rules GROUP BY workspace_id,mock_id
) r WHERE (r.workspace_id,r.mock_id)=(m.workspace_id,m.id);

CREATE FUNCTION advance_mock_rule_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision + 1;
    RETURN NEW;
END;
$$;
CREATE TRIGGER advance_mock_rule_revision BEFORE UPDATE OF name,enabled,priority,method,path,conditions,responses,sequence_mode,transition
    ON mock_rules FOR EACH ROW EXECUTE FUNCTION advance_mock_rule_revision();

CREATE FUNCTION revise_mock_rules() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ws uuid;
DECLARE mock uuid;
DECLARE delta integer;
BEGIN
    IF TG_OP='INSERT' THEN
        ws:=NEW.workspace_id; mock:=NEW.mock_id; delta:=NEW.configuration_bytes;
    ELSIF TG_OP='DELETE' THEN
        ws:=OLD.workspace_id; mock:=OLD.mock_id; delta:=-OLD.configuration_bytes;
    ELSE
        ws:=NEW.workspace_id; mock:=NEW.mock_id; delta:=NEW.configuration_bytes-OLD.configuration_bytes;
    END IF;
    UPDATE mocks SET rules_revision=rules_revision+1,rules_bytes=rules_bytes+delta
    WHERE workspace_id=ws AND id=mock AND (delta<=0 OR rules_bytes+delta<=8388608);
    IF NOT FOUND AND delta>0 THEN
        RAISE EXCEPTION 'mock rule configuration limit exceeded' USING ERRCODE='23514',CONSTRAINT='mock_rules_bytes_limit';
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER revise_mock_rules AFTER INSERT OR DELETE OR UPDATE OF name,enabled,priority,method,path,conditions,responses,sequence_mode,transition
    ON mock_rules FOR EACH ROW EXECUTE FUNCTION revise_mock_rules();

-- Existing evidence has no capture-time projection of opaque credentials.
-- Keep its receipt and retention deadline. Only projected evidence is revealable.
ALTER TABLE proxy_exchanges ADD COLUMN platform_filtered boolean NOT NULL DEFAULT false,
    ADD COLUMN client_body_flushed boolean NOT NULL DEFAULT false,
    ADD COLUMN client_confirmed_at timestamptz;
