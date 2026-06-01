package settingstore

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	_ "modernc.org/sqlite"
)

// Settings holds global application settings stored as a JSON blob.
// New fields get their zero-value default automatically when
// deserializing older rows — no DB migration needed.
type Settings struct {
	RigctldEnabled bool   `json:"rigctld_enabled"`
	RigctldAddr    string `json:"rigctld_addr"`
	StunURL        string `json:"stun_url"`
	TurnURL        string `json:"turn_url"`
	TurnUser       string `json:"turn_user"`
	TurnPass       string `json:"turn_pass"`
	QuickPollMs    int    `json:"quick_poll_ms"`
	SlowPollMs     int    `json:"slow_poll_ms"`

	CloudlogEnabled   bool   `json:"cloudlog_enabled"`
	CloudlogURL       string `json:"cloudlog_url"`
	CloudlogAPIKey    string `json:"cloudlog_api_key"`
	CloudlogStationID string `json:"cloudlog_station_id"`

	PanelLayout *PanelLayout `json:"panel_layout,omitempty"`
}

// PanelLayout stores the user's panel arrangement preference.
type PanelLayout struct {
	Columns int      `json:"columns"`
	Left    []string `json:"left"`
	Right   []string `json:"right"`
}

func Defaults() Settings {
	return Settings{
		RigctldEnabled: true,
		RigctldAddr:    ":4532",
		StunURL:     "stun:stun.cloudflare.com:3478",
		QuickPollMs: 1000,
		SlowPollMs:  5000,
	}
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
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		data       TEXT     NOT NULL DEFAULT '{}',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Get() Settings {
	var raw string
	err := s.db.QueryRow("SELECT data FROM app_settings WHERE id = 1").Scan(&raw)
	if err != nil {
		return Defaults()
	}
	st := Defaults()
	json.Unmarshal([]byte(raw), &st)
	return st
}

func (s *Store) Set(st Settings) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.db.Exec(`INSERT INTO app_settings (id, data, updated_at)
		VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		string(data), now,
	)
	return err
}

// RegisterRoutes registers GET/POST /api/settings.
func (s *Store) RegisterRoutes(mux *http.ServeMux, onSave func(Settings)) {
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			st := s.Get()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(st)

		case http.MethodPost:
			var st Settings
			if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON"})
				return
			}
			if err := s.Set(st); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			if onSave != nil {
				onSave(st)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"message": "Settings saved"})

		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
		}
	})
}
