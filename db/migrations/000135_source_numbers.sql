-- What the page of the sources shows. A worker counts.
ALTER TABLE carlina.source_bindings
    ADD COLUMN photos integer NOT NULL DEFAULT 0 CHECK (photos >= 0),
    ADD COLUMN waiting integer NOT NULL DEFAULT 0 CHECK (waiting >= 0),
    ADD COLUMN failed integer NOT NULL DEFAULT 0 CHECK (failed >= 0),
    ADD COLUMN skipped jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(skipped) = 'array');
