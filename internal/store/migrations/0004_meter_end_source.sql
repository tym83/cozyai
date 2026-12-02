-- The safety valve preserves a pending close for independent reconciliation.
ALTER TABLE usage_intervals DROP CONSTRAINT usage_intervals_end_source_check;
ALTER TABLE usage_intervals ADD CONSTRAINT usage_intervals_end_source_check CHECK
 (end_source IN ('container-terminated','pod-deleted','finalizer-timeout','node-lost','reconciled','object-deleted','reconciled-later'));
