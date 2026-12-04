package settingstore

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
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
		StunURL:        "stun:stun.cloudflare.com:3478",
		QuickPollMs:    1000,
		SlowPollMs:     5000,
	}
}

// Normalize applies safe defaults and trims whitespace on user-provided settings.
func (s Settings) Normalize() Settings {
	def := Defaults()
	s.RigctldAddr = strings.TrimSpace(s.RigctldAddr)
	s.StunURL = strings.TrimSpace(s.StunURL)
	s.TurnURL = strings.TrimSpace(s.TurnURL)
	s.TurnUser = strings.TrimSpace(s.TurnUser)
	s.CloudlogURL = strings.TrimSpace(s.CloudlogURL)
	s.CloudlogAPIKey = strings.TrimSpace(s.CloudlogAPIKey)
	s.CloudlogStationID = strings.TrimSpace(s.CloudlogStationID)

	if s.QuickPollMs <= 0 {
		s.QuickPollMs = def.QuickPollMs
	} else if s.QuickPollMs < 50 {
		s.QuickPollMs = 50
	}
	if s.SlowPollMs <= 0 {
		s.SlowPollMs = def.SlowPollMs
	} else if s.SlowPollMs < 100 {
		s.SlowPollMs = 100
	}
	return s
}

type Store struct {
	db *sql.DB
}

func Open(db *sql.DB) (*Store, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		data       TEXT     NOT NULL DEFAULT '{}',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return nil, fmt.Errorf("settingstore: create table: %w", err)
	}

	return &Store{db: db}, nil
}

func (s *Store) Get() Settings {
	var raw string
	err := s.db.QueryRow("SELECT data FROM app_settings WHERE id = 1").Scan(&raw)
	if err != nil {
		return Defaults()
	}
	st := Defaults()
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		log.Printf("[Settings] Failed to parse stored settings, using defaults: %v", err)
		return Defaults()
	}
	return st.Normalize()
}

func (s *Store) Set(st Settings) error {
	st = st.Normalize()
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
			st := Defaults()
			if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON"})
				return
			}
			st = st.Normalize()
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
