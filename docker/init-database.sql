-- Runs once, when the database is created. The gallery itself is no superuser,
-- so the extensions are added here.
\set ON_ERROR_STOP on
CREATE ROLE gallery LOGIN;
CREATE DATABASE gallery OWNER gallery TEMPLATE template0;
\connect gallery
CREATE EXTENSION vector;
CREATE EXTENSION postgis;
