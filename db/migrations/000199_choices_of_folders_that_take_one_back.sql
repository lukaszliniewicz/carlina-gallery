-- Another choice of folders can take a while, also one that takes back what a program
-- has chosen. This is the entry in the log of changes that is done when it takes
-- effect. It does not refer to the log, from which old entries go.
ALTER TABLE carlina.source_selection_activation_work ADD COLUMN takes_back uuid;
