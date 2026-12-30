-- Whoever only adds photos may leave folders out while they add one of their own, but
-- not later. With many photos the choice takes effect in the background, where this
-- says that it was made while the folder was added.
ALTER TABLE carlina.source_selection_activation_work ADD COLUMN adding boolean NOT NULL DEFAULT false;
