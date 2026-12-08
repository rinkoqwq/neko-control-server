package rigprofile

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

)

// CustomButton defines a user-configured button that sends a raw serial command.
type CustomButton struct {
	Label   string `json:"label"`
	Command string `json:"command"`
}

// ProfileData holds all rig configuration stored as a JSON blob.
// New fields get zero-value defaults automatically — no DB migration needed.
type ProfileData struct {
	RigModel         int            `json:"rig_model"`
	SerialPort       string         `json:"serial_port"`
	BaudRate         int            `json:"baud_rate"`
	StopBits         int            `json:"stop_bits"`
	NetUsername      string         `json:"net_username,omitempty"`
	NetPassword      string         `json:"net_password,omitempty"`
	NetControlPort   int            `json:"net_control_port,omitempty"`
	NetRadioIndex    *int           `json:"net_radio_index,omitempty"`
	NetRadioName     string         `json:"net_radio_name,omitempty"`
	NetTXEnable      *bool          `json:"net_tx_enable,omitempty"`
	NetAutoReconnect bool           `json:"net_auto_reconnect,omitempty"`
	AudioSource      string         `json:"audio_source,omitempty"` // "" / "local" / "rig"
	CaptureDevice    int            `json:"capture_device"`
	PlaybackDevice   int            `json:"playback_device"`
	SampleRate       int            `json:"sample_rate"`
	SpectrumSource   string         `json:"spectrum_source,omitempty"` // "" / "auto" / "none" / "icom" / "mock" / future yaesu
	SpectrumPort     string         `json:"spectrum_port,omitempty"`
	SpectrumBaud     int            `json:"spectrum_baud,omitempty"`
	SpectrumSpanHz   int            `json:"spectrum_span_hz,omitempty"`
	Funcs            []string       `json:"funcs"`
	Levels           []string       `json:"levels"`
	CustomButtons    []CustomButton `json:"custom_buttons"`
	PlayPTTDelayMs   int            `json:"play_ptt_delay_ms"`
}

// Profile is a saved rig configuration.
type Profile struct {
	ID        int64       `json:"id"`
	Name      string      `json:"name"`
	Data      ProfileData `json:"data"`
	IsActive  bool        `json:"isActive"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

// Store wraps the SQLite database for rig profiles.
type Store struct {
	db *sql.DB
}

// Open creates the store using a shared *sql.DB and ensures the table exists.
func Open(db *sql.DB) (*Store, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS rig_profiles (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		name       TEXT    NOT NULL,
		data       TEXT    NOT NULL DEFAULT '{}',
		is_active  INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return nil, fmt.Errorf("rigprofile: create table: %w", err)
	}

	return &Store{db: db}, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanProfile(sc scanner) (*Profile, error) {
	var p Profile
	var dataJSON string
	var isActive int
	err := sc.Scan(&p.ID, &p.Name, &dataJSON, &isActive, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(dataJSON), &p.Data)
	if p.Data.Funcs == nil {
		p.Data.Funcs = []string{}
	}
	if p.Data.Levels == nil {
		p.Data.Levels = []string{}
	}
	if p.Data.CustomButtons == nil {
		p.Data.CustomButtons = []CustomButton{}
	}
	p.IsActive = isActive != 0
	return &p, nil
}

const selectCols = "id, name, data, is_active, created_at, updated_at"

func (s *Store) List() ([]Profile, error) {
	rows, err := s.db.Query("SELECT " + selectCols + " FROM rig_profiles ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Profile
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *Store) Get(id int64) (*Profile, error) {
	p, err := scanProfile(s.db.QueryRow("SELECT "+selectCols+" FROM rig_profiles WHERE id = ?", id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// GetActive returns the currently active profile, or nil if none.
func (s *Store) GetActive() (*Profile, error) {
	p, err := scanProfile(s.db.QueryRow("SELECT " + selectCols + " FROM rig_profiles WHERE is_active = 1"))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

func (s *Store) Add(p *Profile) (int64, error) {
	dataJSON, _ := json.Marshal(p.Data)
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.Exec(
		`INSERT INTO rig_profiles (name, data, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		p.Name, string(dataJSON), now, now,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) Update(p *Profile) error {
	dataJSON, _ := json.Marshal(p.Data)
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.Exec(
		`UPDATE rig_profiles SET name = ?, data = ?, updated_at = ? WHERE id = ?`,
		p.Name, string(dataJSON), now, p.ID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("profile %d not found", p.ID)
	}
	return nil
}

// Delete removes a profile. Returns true if the deleted profile was active.
func (s *Store) Delete(id int64) (wasActive bool, err error) {
	var isActive int
	s.db.QueryRow("SELECT is_active FROM rig_profiles WHERE id = ?", id).Scan(&isActive)

	res, err := s.db.Exec("DELETE FROM rig_profiles WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, fmt.Errorf("profile %d not found", id)
	}
	return isActive != 0, nil
}

// Activate sets the given profile as active (deactivating any other).
// id=0 deactivates all. Returns the newly active profile or nil.
func (s *Store) Activate(id int64) (*Profile, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	tx.Exec("UPDATE rig_profiles SET is_active = 0 WHERE is_active = 1")

	if id > 0 {
		res, err := tx.Exec("UPDATE rig_profiles SET is_active = 1 WHERE id = ?", id)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil, fmt.Errorf("profile %d not found", id)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	if id > 0 {
		return s.Get(id)
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// RegisterRoutes registers the rig profile REST endpoints.
// onActivate is called whenever the active profile changes (nil = deactivated).
func (s *Store) RegisterRoutes(mux *http.ServeMux, onActivate func(*Profile)) {
	mux.HandleFunc("/api/rig-profiles", s.handleList)
	mux.HandleFunc("/api/rig-profiles/add", func(w http.ResponseWriter, r *http.Request) {
		s.handleAdd(w, r, onActivate)
	})
	mux.HandleFunc("/api/rig-profiles/set", func(w http.ResponseWriter, r *http.Request) {
		s.handleSet(w, r, onActivate)
	})
	mux.HandleFunc("/api/rig-profiles/delete", func(w http.ResponseWriter, r *http.Request) {
		s.handleDelete(w, r, onActivate)
	})
	mux.HandleFunc("/api/rig-profiles/activate", func(w http.ResponseWriter, r *http.Request) {
		s.handleActivate(w, r, onActivate)
	})
}

func (s *Store) handleList(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.List()
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if profiles == nil {
		profiles = []Profile{}
	}
	jsonOK(w, profiles)
}

func (s *Store) handleAdd(w http.ResponseWriter, r *http.Request, onActivate func(*Profile)) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body Profile
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	id, err := s.Add(&body)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[RigProfile] Added profile id=%d name=%q", id, body.Name)
	jsonOK(w, map[string]interface{}{"message": "Profile added", "id": id})
}

func (s *Store) handleSet(w http.ResponseWriter, r *http.Request, onActivate func(*Profile)) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body Profile
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if err := s.Update(&body); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[RigProfile] Updated profile id=%d name=%q", body.ID, body.Name)

	if p, _ := s.Get(body.ID); p != nil && p.IsActive && onActivate != nil {
		onActivate(p)
	}

	jsonOK(w, map[string]string{"message": "Profile updated"})
}

func (s *Store) handleDelete(w http.ResponseWriter, r *http.Request, onActivate func(*Profile)) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	wasActive, err := s.Delete(body.ID)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[RigProfile] Deleted profile id=%d", body.ID)

	if wasActive && onActivate != nil {
		onActivate(nil)
	}

	jsonOK(w, map[string]string{"message": "Profile deleted"})
}

func (s *Store) handleActivate(w http.ResponseWriter, r *http.Request, onActivate func(*Profile)) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	profile, err := s.Activate(body.ID)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if body.ID > 0 {
		log.Printf("[RigProfile] Activated profile id=%d", body.ID)
	} else {
		log.Printf("[RigProfile] Deactivated all profiles")
	}

	if onActivate != nil {
		onActivate(profile)
	}

	jsonOK(w, map[string]string{"message": "Profile activated"})
}
