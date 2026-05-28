package recording

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	_ "modernc.org/sqlite"
)

// RecordingInfo describes a stored recording.
type RecordingInfo struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	DurationMs int64  `json:"duration_ms"`
	Size       int64  `json:"size"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// Store manages recordings in SQLite + filesystem.
type Store struct {
	db      *sql.DB
	dataDir string
}

// Open opens (or creates) the recordings store.
func Open(dbPath, dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("recording: create data dir: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("recording: open db: %w", err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS recordings (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		name        TEXT    NOT NULL,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		size        INTEGER NOT NULL DEFAULT 0,
		created_at  TEXT    NOT NULL DEFAULT (datetime('now')),
		updated_at  TEXT    NOT NULL DEFAULT (datetime('now'))
	)`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("recording: create table: %w", err)
	}

	return &Store{db: db, dataDir: dataDir}, nil
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// FilePath returns the absolute path for a recording's WAV file.
func (s *Store) FilePath(id int64) string {
	return filepath.Join(s.dataDir, fmt.Sprintf("%d.wav", id))
}

// List returns all recordings.
func (s *Store) List() ([]RecordingInfo, error) {
	rows, err := s.db.Query("SELECT id, name, duration_ms, size, created_at, updated_at FROM recordings ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RecordingInfo
	for rows.Next() {
		var r RecordingInfo
		if err := rows.Scan(&r.ID, &r.Name, &r.DurationMs, &r.Size, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get returns a single recording by ID.
func (s *Store) Get(id int64) (*RecordingInfo, error) {
	var r RecordingInfo
	err := s.db.QueryRow("SELECT id, name, duration_ms, size, created_at, updated_at FROM recordings WHERE id = ?", id).
		Scan(&r.ID, &r.Name, &r.DurationMs, &r.Size, &r.CreatedAt, &r.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("recording %d not found", id)
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Save validates and stores a WAV file, returning the new recording info.
func (s *Store) Save(name string, data []byte) (*RecordingInfo, error) {
	// Parse and validate WAV header
	header, err := parseWAVHeader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid WAV: %w", err)
	}
	if err := validateWAV(header); err != nil {
		return nil, fmt.Errorf("invalid WAV: %w", err)
	}

	durationMs := header.DurationMs()
	size := int64(len(data))

	// Insert DB record to get ID
	res, err := s.db.Exec(
		"INSERT INTO recordings (name, duration_ms, size) VALUES (?, ?, ?)",
		name, durationMs, size,
	)
	if err != nil {
		return nil, fmt.Errorf("insert recording: %w", err)
	}
	id, _ := res.LastInsertId()

	// Write file
	path := s.FilePath(id)
	if err := os.WriteFile(path, data, 0644); err != nil {
		// Rollback DB entry
		s.db.Exec("DELETE FROM recordings WHERE id = ?", id)
		return nil, fmt.Errorf("write file: %w", err)
	}

	log.Printf("[Recording] Saved: id=%d name=%q duration=%dms size=%d", id, name, durationMs, size)

	return &RecordingInfo{
		ID:         id,
		Name:       name,
		DurationMs: durationMs,
		Size:       size,
	}, nil
}

// Delete removes a recording (file + DB row).
func (s *Store) Delete(id int64) error {
	res, err := s.db.Exec("DELETE FROM recordings WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("recording %d not found", id)
	}

	path := s.FilePath(id)
	os.Remove(path) // best effort
	log.Printf("[Recording] Deleted: id=%d", id)
	return nil
}

// Rename updates a recording's name.
func (s *Store) Rename(id int64, name string) error {
	res, err := s.db.Exec(
		"UPDATE recordings SET name = ?, updated_at = datetime('now') WHERE id = ?",
		name, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("recording %d not found", id)
	}
	log.Printf("[Recording] Renamed: id=%d name=%q", id, name)
	return nil
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func recJsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func recJsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// RegisterRoutes registers the recording REST endpoints.
func (s *Store) RegisterRoutes(mux *http.ServeMux, playFn func(int64) error, stopFn func() error) {
	mux.HandleFunc("/api/recordings", s.handleList)
	mux.HandleFunc("/api/recordings/upload", s.handleUpload)
	mux.HandleFunc("/api/recordings/play", func(w http.ResponseWriter, r *http.Request) {
		s.handlePlay(w, r, playFn)
	})
	mux.HandleFunc("/api/recordings/stop", func(w http.ResponseWriter, r *http.Request) {
		s.handleStop(w, r, stopFn)
	})
	mux.HandleFunc("/api/recordings/", s.handleByID) // /api/recordings/{id}/audio or DELETE
}

func (s *Store) handleList(w http.ResponseWriter, r *http.Request) {
	recordings, err := s.List()
	if err != nil {
		recJsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if recordings == nil {
		recordings = []RecordingInfo{}
	}
	recJsonOK(w, recordings)
}

func (s *Store) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		recJsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Limit upload to 50MB
	r.Body = http.MaxBytesReader(w, r.Body, 50<<20)

	if err := r.ParseMultipartForm(50 << 20); err != nil {
		recJsonError(w, "failed to parse form: "+err.Error(), http.StatusBadRequest)
		return
	}

	name := r.FormValue("name")
	if name == "" {
		recJsonError(w, "name is required", http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		recJsonError(w, "file is required: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		recJsonError(w, "failed to read file: "+err.Error(), http.StatusBadRequest)
		return
	}

	info, err := s.Save(name, data)
	if err != nil {
		recJsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusCreated)
	recJsonOK(w, info)
}

func (s *Store) handlePlay(w http.ResponseWriter, r *http.Request, playFn func(int64) error) {
	if r.Method != http.MethodPost {
		recJsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID <= 0 {
		recJsonError(w, "invalid request: id is required", http.StatusBadRequest)
		return
	}

	if err := playFn(body.ID); err != nil {
		recJsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	recJsonOK(w, map[string]string{"status": "playing"})
}

func (s *Store) handleStop(w http.ResponseWriter, r *http.Request, stopFn func() error) {
	if r.Method != http.MethodPost {
		recJsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := stopFn(); err != nil {
		recJsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	recJsonOK(w, map[string]string{"status": "stopped"})
}

// handleByID routes /api/recordings/{id}/audio (GET) and /api/recordings/{id} (DELETE).
func (s *Store) handleByID(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	prefix := "/api/recordings/"

	rest := path[len(prefix):]
	if rest == "" {
		recJsonError(w, "missing id", http.StatusBadRequest)
		return
	}

	// Check if it's /api/recordings/{id}/audio
	var idStr string
	isAudio := false
	if idx := indexOf(rest, "/audio"); idx > 0 {
		idStr = rest[:idx]
		isAudio = true
	} else {
		idStr = rest
	}

	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		recJsonError(w, "invalid id", http.StatusBadRequest)
		return
	}

	if isAudio && r.Method == http.MethodGet {
		s.handleAudio(w, r, id)
		return
	}

	if r.Method == http.MethodDelete {
		s.handleDelete(w, r, id)
		return
	}

	if r.Method == http.MethodPut {
		s.handleRename(w, r, id)
		return
	}

	recJsonError(w, "not found", http.StatusNotFound)
}

func (s *Store) handleAudio(w http.ResponseWriter, r *http.Request, id int64) {
	path := s.FilePath(id)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		recJsonError(w, "recording not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "audio/wav")
	http.ServeFile(w, r, path)
}

func (s *Store) handleDelete(w http.ResponseWriter, _ *http.Request, id int64) {
	if err := s.Delete(id); err != nil {
		recJsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	recJsonOK(w, map[string]string{"status": "deleted"})
}

func (s *Store) handleRename(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		recJsonError(w, "name is required", http.StatusBadRequest)
		return
	}
	if err := s.Rename(id, body.Name); err != nil {
		recJsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	info, err := s.Get(id)
	if err != nil {
		recJsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	recJsonOK(w, info)
}

// indexOf returns the index of substr in s, or -1.
func indexOf(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}
