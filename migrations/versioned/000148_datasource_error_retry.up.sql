-- Migration: 000148_datasource_error_retry
-- Description: Persist the automatic retry backoff for failed data sources
ALTER TABLE data_sources ADD COLUMN error_retry_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE data_sources ADD COLUMN error_retry_at TIMESTAMP NULL;
