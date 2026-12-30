-- Existing Error Hub tables keep their original layout.
CREATE TABLE IF NOT EXISTS accounts(username TEXT PRIMARY KEY, password BLOB NOT NULL, project TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(digest BLOB PRIMARY KEY, username TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(expires);
CREATE TABLE IF NOT EXISTS projects(
 id TEXT PRIMARY KEY, name TEXT NOT NULL, environment TEXT NOT NULL, kind TEXT NOT NULL,
 enabled INTEGER NOT NULL, token_hash BLOB, UNIQUE(name,environment)
);

CREATE TABLE IF NOT EXISTS audit_log(
 seq INTEGER PRIMARY KEY, at INTEGER NOT NULL, actor TEXT NOT NULL,
 action TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, detail TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_log_by_time ON audit_log(at);

-- Only a device's latest validated profile is retained. The digest is project scoped.
CREATE TABLE IF NOT EXISTS client_profile(
 project_id TEXT NOT NULL REFERENCES projects(id), device_hash BLOB NOT NULL, device_ref TEXT NOT NULL DEFAULT '',
 device_name TEXT NOT NULL DEFAULT '', deployment_mode TEXT NOT NULL, channel TEXT NOT NULL, version TEXT NOT NULL,
 os TEXT NOT NULL, os_version TEXT NOT NULL, arch TEXT NOT NULL,
 component_versions TEXT NOT NULL, toolchains TEXT NOT NULL, hardware TEXT NOT NULL DEFAULT '{}',
 first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL, window_start INTEGER NOT NULL,
 refreshed INTEGER NOT NULL, PRIMARY KEY(project_id,device_hash)
);
CREATE INDEX IF NOT EXISTS client_profile_by_seen ON client_profile(project_id,last_seen);
CREATE INDEX IF NOT EXISTS client_profile_expiry ON client_profile(last_seen);
CREATE TABLE IF NOT EXISTS client_profile_daily(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 deployment_mode TEXT NOT NULL, version TEXT NOT NULL, os TEXT NOT NULL, devices INTEGER NOT NULL,
 PRIMARY KEY(project_id,day,deployment_mode,version,os)
);
CREATE INDEX IF NOT EXISTS client_profile_daily_expiry ON client_profile_daily(day);

-- Free text and opt-in context stay out of audit records and aggregates.
CREATE TABLE IF NOT EXISTS feedback(
 project_id TEXT NOT NULL REFERENCES projects(id), id TEXT NOT NULL,
 created_at INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'open'
 CHECK(status IN ('open','triaged','planned','resolved','closed')),
 category TEXT NOT NULL CHECK(category IN ('bug','feature','experience','performance','other')),
 content TEXT NOT NULL, contact TEXT NOT NULL, context TEXT,
 account_issuer TEXT NOT NULL, account_subject TEXT NOT NULL, account_name TEXT NOT NULL,
 PRIMARY KEY(project_id,id)
);
CREATE INDEX IF NOT EXISTS feedback_by_time ON feedback(project_id,created_at DESC,id);
CREATE INDEX IF NOT EXISTS feedback_by_status ON feedback(project_id,status,created_at DESC);
CREATE INDEX IF NOT EXISTS feedback_expiry ON feedback(created_at);
CREATE TABLE IF NOT EXISTS feedback_history(
 seq INTEGER PRIMARY KEY, project_id TEXT NOT NULL, feedback_id TEXT NOT NULL,
 changed_at INTEGER NOT NULL, actor TEXT NOT NULL, previous TEXT NOT NULL, status TEXT NOT NULL,
 FOREIGN KEY(project_id,feedback_id) REFERENCES feedback(project_id,id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS feedback_history_by_id ON feedback_history(project_id,feedback_id,seq);

-- The only per-installation field is a short-lived, day-scoped digest.
CREATE TABLE IF NOT EXISTS usage_device_dedup(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL, device_hash BLOB NOT NULL,
 PRIMARY KEY(project_id,day,device_hash)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_dedup_expiry ON usage_device_dedup(day);
CREATE TABLE IF NOT EXISTS usage_daily(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 deployment_mode TEXT NOT NULL, version TEXT NOT NULL, os TEXT NOT NULL,
 metric_type TEXT NOT NULL, metric_key TEXT NOT NULL, events INTEGER NOT NULL, devices INTEGER NOT NULL,
 PRIMARY KEY(project_id,day,metric_type,metric_key,deployment_mode,version,os)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_daily_expiry ON usage_daily(day);

-- Editable drafts and a bounded, append-only publication history.
CREATE TABLE IF NOT EXISTS rollout_flag(
 project_id TEXT NOT NULL REFERENCES projects(id), key TEXT NOT NULL, body TEXT NOT NULL,
 PRIMARY KEY(project_id,key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS rollout_channel(
 project_id TEXT NOT NULL REFERENCES projects(id), key TEXT NOT NULL, body TEXT NOT NULL,
 PRIMARY KEY(project_id,key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS rollout_snapshot(
 project_id TEXT NOT NULL REFERENCES projects(id), version INTEGER NOT NULL,
 created_at INTEGER NOT NULL, actor TEXT NOT NULL, restored_from INTEGER NOT NULL,
 payload BLOB NOT NULL, signature BLOB NOT NULL,
 PRIMARY KEY(project_id,version)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS catalog_meta(
 key TEXT PRIMARY KEY, value TEXT NOT NULL
) WITHOUT ROWID;

-- Per-day, per-version deduplicated installation receipts for version quality comparisons.
CREATE TABLE IF NOT EXISTS client_profile_version_seen(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 version TEXT NOT NULL, device_hash BLOB NOT NULL,
 PRIMARY KEY(project_id,day,version,device_hash)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS client_profile_version_seen_expiry ON client_profile_version_seen(day);
CREATE INDEX IF NOT EXISTS client_profile_version_seen_query ON client_profile_version_seen(project_id,day,version);

-- Paired startup attempts and ready counts bucketed by each reported version.
CREATE TABLE IF NOT EXISTS usage_startup_daily(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 deployment_mode TEXT NOT NULL, version TEXT NOT NULL, os TEXT NOT NULL,
 attempts INTEGER NOT NULL, ready INTEGER NOT NULL, samples INTEGER NOT NULL,
 PRIMARY KEY(project_id,day,deployment_mode,version,os)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_startup_daily_expiry ON usage_startup_daily(day);

-- Organization directory, effective-dated membership history, and trusted SSO bindings.
CREATE TABLE IF NOT EXISTS org_department(
 id TEXT PRIMARY KEY, parent_id TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL, updated_at INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS org_department_parent ON org_department(parent_id);

CREATE TABLE IF NOT EXISTS org_user(
 id TEXT PRIMARY KEY, name TEXT NOT NULL,
 department_id TEXT NOT NULL REFERENCES org_department(id),
 sso_issuer TEXT NOT NULL, sso_subject TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('active','inactive')),
 updated_at INTEGER NOT NULL,
 UNIQUE(sso_issuer,sso_subject)
);
CREATE INDEX IF NOT EXISTS org_user_department ON org_user(department_id);

CREATE TABLE IF NOT EXISTS org_user_history(
 seq INTEGER PRIMARY KEY, user_id TEXT NOT NULL REFERENCES org_user(id),
 department_id TEXT NOT NULL REFERENCES org_department(id),
 status TEXT NOT NULL CHECK(status IN ('active','inactive')),
 effective_from INTEGER NOT NULL, effective_to INTEGER
);
CREATE INDEX IF NOT EXISTS org_user_history_lookup ON org_user_history(user_id,effective_from DESC);

CREATE TABLE IF NOT EXISTS installation_binding(
 seq INTEGER PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id),
 device_hash BLOB NOT NULL, sso_issuer TEXT NOT NULL, sso_subject TEXT NOT NULL,
 source TEXT NOT NULL, bound_at INTEGER NOT NULL, unbound_at INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS installation_binding_active ON installation_binding(project_id,device_hash) WHERE unbound_at IS NULL;
CREATE INDEX IF NOT EXISTS installation_binding_subject ON installation_binding(sso_issuer,sso_subject,unbound_at);

-- Separate opt-in, SSO-authenticated organization feature usage with explicit coverage.
CREATE TABLE IF NOT EXISTS org_usage_batch(
 project_id TEXT NOT NULL REFERENCES projects(id), batch_id TEXT NOT NULL,
 day TEXT NOT NULL, received_at INTEGER NOT NULL,
 PRIMARY KEY(project_id,batch_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS org_usage_batch_expiry ON org_usage_batch(day);

CREATE TABLE IF NOT EXISTS org_usage_report(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 user_id TEXT NOT NULL, department_id TEXT NOT NULL,
 sso_issuer TEXT NOT NULL, sso_subject TEXT NOT NULL,
 device_hash BLOB NOT NULL, deployment_mode TEXT NOT NULL,
 version TEXT NOT NULL, desktop_version TEXT NOT NULL,
 os TEXT NOT NULL, os_version TEXT NOT NULL, arch TEXT NOT NULL,
 PRIMARY KEY(project_id,day,user_id,department_id,sso_issuer,sso_subject,device_hash,deployment_mode,version,desktop_version,os,os_version,arch)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS org_usage_report_query ON org_usage_report(project_id,day,department_id);
CREATE INDEX IF NOT EXISTS org_usage_report_expiry ON org_usage_report(day);

CREATE TABLE IF NOT EXISTS org_usage_daily(
 project_id TEXT NOT NULL REFERENCES projects(id), day TEXT NOT NULL,
 user_id TEXT NOT NULL, department_id TEXT NOT NULL,
 sso_issuer TEXT NOT NULL, sso_subject TEXT NOT NULL,
 device_hash BLOB NOT NULL, deployment_mode TEXT NOT NULL,
 version TEXT NOT NULL, desktop_version TEXT NOT NULL,
 os TEXT NOT NULL, os_version TEXT NOT NULL, arch TEXT NOT NULL,
 feature TEXT NOT NULL, uses INTEGER NOT NULL,
 PRIMARY KEY(project_id,day,user_id,department_id,sso_issuer,sso_subject,device_hash,deployment_mode,version,desktop_version,os,os_version,arch,feature)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS org_usage_daily_query ON org_usage_daily(project_id,day,feature,department_id);
CREATE INDEX IF NOT EXISTS org_usage_daily_expiry ON org_usage_daily(day);

CREATE TABLE IF NOT EXISTS notice(
 id INTEGER PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id),
 revision INTEGER NOT NULL DEFAULT 1,
 content TEXT NOT NULL,
 starts INTEGER NOT NULL,
 ends INTEGER NOT NULL,
 published INTEGER NOT NULL DEFAULT 0,
 actor TEXT NOT NULL DEFAULT '',
 test INTEGER NOT NULL DEFAULT 0,
 revoked INTEGER NOT NULL DEFAULT 0,
 archived INTEGER NOT NULL DEFAULT 0,
 shown INTEGER NOT NULL DEFAULT 0,
 confirmed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS notice_page ON notice(project_id,id);
CREATE INDEX IF NOT EXISTS notice_active ON notice(project_id,ends,starts)
 WHERE published>0 AND revoked=0;

CREATE TABLE IF NOT EXISTS notice_receipt(
 notice_id INTEGER NOT NULL REFERENCES notice(id),
 installation BLOB NOT NULL,
 confirmed INTEGER NOT NULL,
 PRIMARY KEY(notice_id,installation)
);
