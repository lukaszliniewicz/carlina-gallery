-- A version of the list of tags is checked when it is committed, and nothing can be
-- added to it after that. Every single tag checked the whole list again, which took
-- more than a second for 260 of them.
DROP TRIGGER taxonomy_version_nodes_complete ON carlina.taxonomy_version_nodes;
