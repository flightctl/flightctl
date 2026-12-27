INSERT INTO fleet_repos (repository_org_id, repository_name, fleet_org_id, fleet_name) VALUES ('@ORG@', 'config', '@ORG@', 'edge');
INSERT INTO device_repos (repository_org_id, repository_name, device_org_id, device_name) VALUES
	('@ORG@', 'config', '@ORG@', 'member'), ('@ORG@', 'files', '@ORG@', 'member');
UPDATE device_labels SET label_sync_mapping_id = (SELECT id FROM label_sync_mappings WHERE org_id = '@ORG@' AND name = 'region')
	WHERE org_id = '@ORG@' AND label_key = 'region';
UPDATE devices SET
	rendered_config = '[{"path":"/etc/motd","content":"hello"},{"path":"/etc/a","content":"a"},{"path":"/etc/secret/password","content":"c2VjcmV0","contentEncoding":"base64"}]',
	rendered_config_resources = '[]',
	rendered_applications = spec -> 'applications',
	rendered_os = spec -> 'os',
	render_timestamp = '2026-01-02T00:00:00Z'
	WHERE org_id = '@ORG@' AND name IN ('member', 'standalone');
UPDATE device_timestamps SET last_seen = '2026-01-02T00:00:00Z' WHERE org_id = '@ORG@' AND name = 'member';
INSERT INTO device_endpoint_discoveries (org_id, device_name, type, attempt) VALUES ('@ORG@', 'member', 'registry', gen_random_uuid());
INSERT INTO device_endpoints (org_id, device_name, type, endpoint) VALUES
	('@ORG@', 'member', 'registry', 'registry.example.com'), ('@ORG@', 'member', 'registry', 'quay.io'), ('@ORG@', 'standalone', 'registry', 'registry.example.com');
INSERT INTO device_open_cve_events (org_id, device_name, cve_id, severity) VALUES ('@ORG@', 'member', 'CVE-2026-0001', 'Critical');
INSERT INTO enrollment_hook_notify_secrets (org_id, device_name, action_index, bearer_token, created_at) VALUES ('@ORG@', 'waiting', 0, 'token', now());
INSERT INTO updater_policy_targets (org_id, device_name, revision) VALUES ('@ORG@', 'member', 1), ('@ORG@', 'standalone', 1);
INSERT INTO dependency_refs (org_id, resource_key, fleet_name, device_name, ref_type, repository_name, revision) VALUES
	('@ORG@', 'git:config/main', 'edge', '', 'git', 'config', 'main'),
	('@ORG@', 'git:config/main', 'edge', 'member', 'git', 'config', 'main'),
	('@ORG@', 'git:config/v1', '', 'standalone', 'git', 'config', 'v1');
INSERT INTO sync_states (org_id, resource_key, fingerprint, last_checked_at) VALUES ('@ORG@', 'git:config/main', 'abc', now());
INSERT INTO delta_generations (org_id, image_repository, source_digest, target_digest, status, resource_version) VALUES
	('@ORG@', 'registry.example.com/os', 'sha256:1', 'sha256:2', 'Succeeded', 1);
INSERT INTO delta_prepares (id, org_id, kind, name, template_version, generation, source_resource_version, created_at, status, resource_version) VALUES
	(gen_random_uuid(), '@ORG@', 'Fleet', 'edge', 'v2', NULL, 1, now(), 'Completed', 1),
	(gen_random_uuid(), '@ORG@', 'Device', 'standalone', NULL, 1, 1, now(), 'Completed', 1),
	(gen_random_uuid(), '@ORG@', 'Device', 'deleted', NULL, 1, 1, now(), 'Completed', 1);
INSERT INTO delta_prepare_generations (prepare_id, org_id, image_repository, source_digest, target_digest, completed)
	SELECT id, org_id, 'registry.example.com/os', 'sha256:1', 'sha256:2', true FROM delta_prepares WHERE org_id = '@ORG@' AND name = 'edge';
