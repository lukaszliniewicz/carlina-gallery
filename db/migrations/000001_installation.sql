CREATE TABLE carlina.installation (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    installation_id uuid NOT NULL DEFAULT gen_random_uuid(),
    created_at timestamptz NOT NULL DEFAULT transaction_timestamp()
);

INSERT INTO carlina.installation (singleton)
VALUES (true)
ON CONFLICT (singleton) DO NOTHING;

COMMENT ON TABLE carlina.installation IS
    'Stable identity and creation time for this Carlina Gallery catalog';
