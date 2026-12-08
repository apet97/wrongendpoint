ALTER TABLE destinations ADD COLUMN operator_proof_expires_at timestamptz,
    ADD COLUMN operator_proof_issuer text;

CREATE FUNCTION destination_proven(verified timestamptz, method text, proof bigint, revision bigint, operator_expires timestamptz)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT CASE WHEN method='operator_test' THEN verified IS NOT NULL AND proof IS NOT NULL AND proof=revision
        AND verified<=statement_timestamp() AND operator_expires>statement_timestamp()
        ELSE destination_proven(verified,method,proof,revision) END
$$;
