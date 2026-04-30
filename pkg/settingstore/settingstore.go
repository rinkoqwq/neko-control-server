package settingstore

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	_ "modernc.org/sqlite"
)

type Settings struct {
	RigModel       int    `json:"rig_model"`
	SerialPort     string `json:"serial_port"`
	CaptureDevice  int    `json:"capture_device"`
	PlaybackDevice int    `json:"playback_device"`
	SampleRate     int    `json:"sample_rate"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (
		id              INTEGER PRIMARY KEY CHECK (id = 1),
		rig_model       INTEGER NOT NULL DEFAULT 1,
		serial_port     TEXT    NOT NULL DEFAULT '',
		capture_device  INTEGER NOT NULL DEFAULT -1,
		playback_device INTEGER NOT NULL DEFAULT -1,
		sample_rate     INTEGER NOT NULL DEFAULT 48000,
		updated_at      DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		db.Close()
		return nil, err
	}

	// Migration: add sample_rate column if missing
	db.Exec(`ALTER TABLE app_settings ADD COLUMN sample_rate INTEGER NOT NULL DEFAULT 48000`)

	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Get() (*Settings, error) {
	var st Settings
	err := s.db.QueryRow(
		"SELECT rig_model, serial_port, capture_device, playback_device, sample_rate, updated_at FROM app_settings WHERE id = 1",
	).Scan(&st.RigModel, &st.SerialPort, &st.CaptureDevice, &st.PlaybackDevice, &st.SampleRate, &st.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Store) Set(st Settings) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.Exec(`INSERT INTO app_settings (id, rig_model, serial_port, capture_device, playback_device, sample_rate, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			rig_model = excluded.rig_model,
			serial_port = excluded.serial_port,
			capture_device = excluded.capture_device,
			playback_device = excluded.playback_device,
			sample_rate = excluded.sample_rate,
			updated_at = excluded.updated_at`,
		st.RigModel, st.SerialPort, st.CaptureDevice, st.PlaybackDevice, st.SampleRate, now,
	)
	return err
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// RegisterRoutes registers GET /api/settings and POST /api/settings.
// onSave is called after a successful save with the new settings.
func (s *Store) RegisterRoutes(mux *http.ServeMux, onSave func(Settings)) {
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			st, err := s.Get()
			if err != nil {
				jsonError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if st == nil {
				st = &Settings{RigModel: 1, CaptureDevice: -1, PlaybackDevice: -1, SampleRate: 48000}
			}
			jsonOK(w, st)

		case http.MethodPost:
			var st Settings
			if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
				jsonError(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if err := s.Set(st); err != nil {
				jsonError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if onSave != nil {
				onSave(st)
			}
			jsonOK(w, map[string]string{"message": "Settings saved"})

		default:
			jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}
