-- The first person who opens a new gallery creates its administrator. The
-- one-time proof that the installer handed out for this is gone.

ALTER TABLE carlina.bootstrap_proofs DROP CONSTRAINT bootstrap_proofs_pre_auth_session_fk;
DROP TABLE carlina.bootstrap_sessions;
DROP TABLE carlina.bootstrap_proofs;
