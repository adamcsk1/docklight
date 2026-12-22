package main

import (
	"errors"

	"github.com/google/uuid"
)

func (app *App) initDB() error {
	if _, err := app.db.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		return err
	}
	tx, err := app.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Validate all existing tables before adding any missing ones.
	expected := map[string]string{
		"sessions":                "id_hash,expires_at", // Legacy only; never load persisted sessions.
		"maintenance":             "key,value",
		"output_acknowledgements": "host,endpoint,job",
		"image_updates":           "id,value",
	}
	rows, err := tx.Query(`SELECT t.name, (SELECT group_concat(name, ',' ORDER BY cid) FROM pragma_table_info(t.name))
		FROM sqlite_schema AS t WHERE t.type='table' AND t.name NOT GLOB 'sqlite_*'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, columns string
		if err := rows.Scan(&name, &columns); err != nil {
			return err
		}
		if expected[name] != columns {
			return errors.New("unsupported UI database schema: set DB_PATH to a fresh UI database (default /data/sessions.db); existing data has not been changed")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS maintenance (key TEXT PRIMARY KEY NOT NULL, value TEXT NOT NULL)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS output_acknowledgements (host TEXT NOT NULL, endpoint TEXT NOT NULL, job TEXT NOT NULL, PRIMARY KEY(host,endpoint,job))`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS image_updates (id INTEGER PRIMARY KEY CHECK(id=1), value TEXT NOT NULL)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO maintenance(key,value) VALUES('coordinator',?)`, uuid.NewString()); err != nil {
		return err
	}
	var coordinator string
	if err := tx.QueryRow(`SELECT value FROM maintenance WHERE key='coordinator'`).Scan(&coordinator); err != nil {
		return err
	}
	if id, err := uuid.Parse(coordinator); err != nil || id.String() != coordinator {
		return errors.New("invalid persisted coordinator identity; restore the UI database backup")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	app.coordinator = coordinator
	if app.cfg.FleetInterval > 0 {
		return app.restoreFleetAgents()
	}
	return nil
}
