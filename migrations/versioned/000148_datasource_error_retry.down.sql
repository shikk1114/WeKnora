-- Migration: 000148_datasource_error_retry (down)
ALTER TABLE data_sources DROP COLUMN error_retry_at;
ALTER TABLE data_sources DROP COLUMN error_retry_count;
