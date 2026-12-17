package core

import "database/sql"

func migrate28(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE graph_revisions(
 id TEXT PRIMARY KEY, project_id INTEGER NOT NULL REFERENCES projects(id), label TEXT NOT NULL,
 input_sha256 TEXT NOT NULL, sha256 TEXT NOT NULL, size INTEGER NOT NULL, counts TEXT NOT NULL,
 current INTEGER NOT NULL DEFAULT 0 CHECK(current IN(0,1)), created INTEGER NOT NULL,
 pending_delete INTEGER NOT NULL DEFAULT 0 CHECK(pending_delete IN(0,1)), UNIQUE(project_id,label));
CREATE UNIQUE INDEX graph_current ON graph_revisions(project_id) WHERE current=1;
CREATE TABLE project_graphs(project_id INTEGER PRIMARY KEY REFERENCES projects(id), generation INTEGER NOT NULL DEFAULT 0);`)
	return err
}

const graphDDL = `
PRAGMA foreign_keys=ON;
PRAGMA journal_mode=DELETE;
PRAGMA max_page_count=65536;
CREATE TABLE entities(key TEXT PRIMARY KEY, kind TEXT NOT NULL, label TEXT NOT NULL, payload TEXT NOT NULL);
CREATE INDEX entity_labels ON entities(label,key);
CREATE TABLE sources(id TEXT PRIMARY KEY, payload TEXT NOT NULL);
CREATE TABLE evidence(id TEXT PRIMARY KEY, source TEXT NOT NULL REFERENCES sources(id), payload TEXT NOT NULL);
CREATE TABLE edges(id TEXT PRIMARY KEY, source TEXT NOT NULL REFERENCES entities(key), target TEXT NOT NULL,
 external_project TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL);
CREATE INDEX edges_source ON edges(source,id);
CREATE INDEX edges_target ON edges(target,id);
CREATE TABLE edge_evidence(edge TEXT NOT NULL REFERENCES edges(id), evidence TEXT NOT NULL REFERENCES evidence(id), PRIMARY KEY(edge,evidence));
CREATE TABLE entity_values(id INTEGER PRIMARY KEY, entity TEXT NOT NULL REFERENCES entities(key), property TEXT NOT NULL,
 valid_from TEXT NOT NULL, valid_to TEXT, multiple INTEGER NOT NULL, payload TEXT NOT NULL);
CREATE INDEX values_entity ON entity_values(entity,property,valid_from);
CREATE TABLE value_evidence(value INTEGER NOT NULL REFERENCES entity_values(id), evidence TEXT NOT NULL REFERENCES evidence(id));
CREATE TABLE findings(id TEXT PRIMARY KEY, entity TEXT REFERENCES entities(key), edge TEXT REFERENCES edges(id), payload TEXT NOT NULL);
CREATE TABLE finding_evidence(finding TEXT NOT NULL REFERENCES findings(id), evidence TEXT NOT NULL REFERENCES evidence(id));
PRAGMA user_version=1;`
