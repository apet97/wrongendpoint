-- A previously bounded observation can omit a platform cookie carrier or
-- content encoding. Keep historical receipts and retention deadlines, and
-- require pre-limit classification before disclosing any retained evidence.
ALTER TABLE proxy_exchanges ADD COLUMN receiver_fields_classified boolean NOT NULL DEFAULT false;
