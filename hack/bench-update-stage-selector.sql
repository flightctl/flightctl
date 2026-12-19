-- Run read-only on a representative PostgreSQL database:
-- psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -v org_id='<tenant UUID>' -f hack/bench-update-stage-selector.sql
-- Use a tenant with at least 50,000 non-deleted devices with specs. Compare
-- actual execution time, rows removed, and buffers for all three plans.
-- Run twice with a warm cache and keep the second set of plans in the PR.
\if :{?org_id}
\else
\echo 'Pass -v org_id=<tenant UUID>'
SELECT 'missing org_id'::integer;
\quit
\endif

SELECT COUNT(*) AS device_count,
       COUNT(*) >= 50000 AS enough_devices
FROM devices
WHERE org_id = :'org_id'::uuid AND deleted_at IS NULL AND spec IS NOT NULL
\gset
\if :enough_devices
\else
\echo 'This tenant has fewer than 50,000 eligible devices; choose another tenant.'
SELECT 'fewer than 50000 devices'::integer;
\quit
\endif

\echo 'Baseline: Updating and connected without stage filter'
EXPLAIN (ANALYZE, BUFFERS)
SELECT devices.name FROM devices
WHERE devices.org_id = :'org_id'::uuid
  AND devices.deleted_at IS NULL
  AND devices.spec IS NOT NULL
  AND devices.status->'updated'->>'status' = 'Updating'
  AND EXISTS (SELECT 1 FROM device_timestamps dt
    WHERE dt.org_id = devices.org_id AND dt.name = devices.name
      AND dt.last_seen >= now() - interval '5 minutes')
ORDER BY devices.name LIMIT 101;

\echo 'Staged filter: common indexed JSONB match plus one-active-condition check'
EXPLAIN (ANALYZE, BUFFERS)
SELECT devices.name FROM devices
WHERE devices.org_id = :'org_id'::uuid
  AND devices.deleted_at IS NULL
  AND devices.spec IS NOT NULL
  AND devices.status->'updated'->>'status' = 'Updating'
  AND (SELECT COUNT(*) FROM jsonb_array_elements(
    CASE WHEN jsonb_typeof(devices.status->'conditions') = 'array'
      THEN devices.status->'conditions' ELSE '[]'::jsonb END
    ) AS active(condition)
    WHERE active.condition->>'type' = 'Updating' AND active.condition->>'status' = 'True') = 1
  AND devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"ReadyToUpdate"}]}'::jsonb
  AND EXISTS (SELECT 1 FROM device_timestamps dt
    WHERE dt.org_id = devices.org_id AND dt.name = devices.name
      AND dt.last_seen >= now() - interval '5 minutes')
ORDER BY devices.name LIMIT 101;

\echo 'Unavailable filter: worst-case condition and reason scan'
EXPLAIN (ANALYZE, BUFFERS)
SELECT devices.name FROM devices
WHERE devices.org_id = :'org_id'::uuid
  AND devices.deleted_at IS NULL
  AND devices.spec IS NOT NULL
  AND devices.status->'updated'->>'status' = 'Updating'
  AND ((SELECT COUNT(*) FROM jsonb_array_elements(
    CASE WHEN jsonb_typeof(devices.status->'conditions') = 'array'
      THEN devices.status->'conditions' ELSE '[]'::jsonb END
    ) AS active(condition)
    WHERE active.condition->>'type' = 'Updating' AND active.condition->>'status' = 'True') <> 1
    OR NOT (
      devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"Preparing"}]}'::jsonb
      OR devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"ReadyToUpdate"}]}'::jsonb
      OR devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"ApplyingUpdate"}]}'::jsonb
      OR (devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"Rebooting"}]}'::jsonb
        AND devices.status @> '{"systemInfo":{"rebootDirectionSupported":true}}'::jsonb)
      OR devices.status @> '{"conditions":[{"type":"Updating","status":"True","reason":"RollingBack"}]}'::jsonb
    ))
  AND EXISTS (SELECT 1 FROM device_timestamps dt
    WHERE dt.org_id = devices.org_id AND dt.name = devices.name
      AND dt.last_seen >= now() - interval '5 minutes')
ORDER BY devices.name LIMIT 101;
