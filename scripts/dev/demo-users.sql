-- Prints what `make seed-demo` just loaded. Read-only.
-- A user id is the value for the X-Dev-User-ID header.
SELECT o.display_name AS organisatie, u.display_name AS persoon, u.email,
       u.id AS dev_user_id, string_agg(r.role, ',' ORDER BY r.role) AS roles
FROM users u
JOIN organizations o ON o.id = u.organization_id AND o.slug IN ('provincie-voorbeeld', 'ministerie-voorbeeld', 'gemeente-voorbeeld')
LEFT JOIN role_assignments r ON r.user_id = u.id AND r.revoked_at IS NULL
GROUP BY o.display_name, u.display_name, u.email, u.id
ORDER BY o.display_name, u.display_name;

SELECT name AS cluster, scope, state, base_domain FROM clusters ORDER BY name;

SELECT a.slug AS app, a.state,
       COALESCE(v.git_ref, '-') AS gepubliceerde_versie,
       (SELECT count(*) FROM deployments d WHERE d.app_id = a.id AND d.deleted_at IS NULL) AS deployments
FROM apps a
LEFT JOIN app_versions v ON v.id = a.current_published_version_id
WHERE a.deleted_at IS NULL
ORDER BY a.slug;
