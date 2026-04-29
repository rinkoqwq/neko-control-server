// Package eqstore provides SQLite-backed storage for mic EQ profiles.
package eqstore

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

// Profile represents one EQ preset row.
type Profile struct {
	ID        int64  `json:"id"`
	Settings  string `json:"settings"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database and ensures the table exists.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("eqstore: open %s: %w", path, err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS eq_profiles (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		settings   TEXT    NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("eqstore: create table: %w", err)
	}

	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	return s.db.Close()
}

// List returns all profiles.
func (s *Store) List() ([]Profile, error) {
	rows, err := s.db.Query("SELECT id, settings, created_at, updated_at FROM eq_profiles")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Profile
	for rows.Next() {
		var p Profile
		if err := rows.Scan(&p.ID, &p.Settings, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Get returns a single profile by ID.
func (s *Store) Get(id int64) (*Profile, error) {
	var p Profile
	err := s.db.QueryRow(
		"SELECT id, settings, created_at, updated_at FROM eq_profiles WHERE id = ?", id,
	).Scan(&p.ID, &p.Settings, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// Add inserts a new profile and returns the new ID.
func (s *Store) Add(settings string) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.Exec(
		"INSERT INTO eq_profiles (settings, created_at, updated_at) VALUES (?, ?, ?)",
		settings, now, now,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Update modifies an existing profile's settings.
func (s *Store) Update(id int64, settings string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.Exec(
		"UPDATE eq_profiles SET settings = ?, updated_at = ? WHERE id = ?",
		settings, now, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("profile %d not found", id)
	}
	return nil
}

// Delete removes a profile by ID.
func (s *Store) Delete(id int64) error {
	res, err := s.db.Exec("DELETE FROM eq_profiles WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("profile %d not found", id)
	}
	return nil
}

// ---------------------------------------------------------------------------
// HTTP handlers — mirrors the Node.js routes/user_setting.js API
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

// RegisterRoutes registers the EQ profile REST endpoints on the given mux.
//
//	GET  /api/eq/get       — list all profiles
//	GET  /api/eq/get/{id}  — get one profile
//	POST /api/eq/add       — create profile   {settings: "..."}
//	POST /api/eq/set       — update profile   {id: N, settings: "..."}
//	POST /api/eq/delete    — delete profile   {id: N}
func (s *Store) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/eq/get", s.handleList)
	mux.HandleFunc("/api/eq/get/", s.handleGetOne) // trailing slash catches /api/eq/get/123
	mux.HandleFunc("/api/eq/add", s.handleAdd)
	mux.HandleFunc("/api/eq/set", s.handleSet)
	mux.HandleFunc("/api/eq/delete", s.handleDelete)
}

// GET /api/eq/get
func (s *Store) handleList(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.List()
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if profiles == nil {
		profiles = []Profile{} // return [] not null
	}
	jsonOK(w, profiles)
}

// GET /api/eq/get/{id}
func (s *Store) handleGetOne(w http.ResponseWriter, r *http.Request) {
	// extract ID from path: /api/eq/get/123
	idStr := r.URL.Path[len("/api/eq/get/"):]
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}

	p, err := s.Get(id)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if p == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	jsonOK(w, p)
}

// POST /api/eq/add  body: {"settings": "..."}
func (s *Store) handleAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Settings string `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	id, err := s.Add(body.Settings)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[EQ] Added profile id=%d", id)
	jsonOK(w, map[string]interface{}{
		"message": "Profile added successfully",
		"id":      id,
	})
}

// POST /api/eq/set  body: {"id": N, "settings": "..."}
func (s *Store) handleSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID       int64  `json:"id"`
		Settings string `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if err := s.Update(body.ID, body.Settings); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[EQ] Updated profile id=%d", body.ID)
	jsonOK(w, map[string]string{"message": "Profile updated successfully"})
}

// POST /api/eq/delete  body: {"id": N}
func (s *Store) handleDelete(w http.ResponseWriter, r *http.Request) {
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
	if err := s.Delete(body.ID); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[EQ] Deleted profile id=%d", body.ID)
	jsonOK(w, map[string]string{"message": "Profile deleted successfully"})
}
