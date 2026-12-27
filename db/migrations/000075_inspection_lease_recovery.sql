INSERT INTO carlina.domain_recovered_job_kinds(queue, kind)
VALUES ('media', 'media.inspect')
ON CONFLICT DO NOTHING;
