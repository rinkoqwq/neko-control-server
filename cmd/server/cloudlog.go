package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"go-rig-control/pkg/settingstore"
)

type cloudlogSync struct {
	mu        sync.Mutex
	enabled   bool
	url       string
	apiKey    string
	stationID string
	radioName string

	currentFreq uint64
	currentMode string
	lastFreq    uint64
	lastMode    string

	client *http.Client
}

func newCloudlogSync() *cloudlogSync {
	return &cloudlogSync{
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *cloudlogSync) updateSettings(s settingstore.Settings) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabled = s.CloudlogEnabled
	c.url = strings.TrimRight(s.CloudlogURL, "/")
	c.apiKey = s.CloudlogAPIKey
	c.stationID = s.CloudlogStationID
	c.lastFreq = 0
	c.lastMode = ""
}

func (c *cloudlogSync) setRadioName(name string) {
	c.mu.Lock()
	c.radioName = name
	c.mu.Unlock()
}

type cloudlogRadioPayload struct {
	Key              string `json:"key"`
	Radio            string `json:"radio"`
	Frequency        uint64 `json:"frequency"`
	Mode             string `json:"mode"`
	StationProfileID string `json:"station_profile_id,omitempty"`
}

// sync is called after each poll with the latest known freq/mode.
// It posts to Cloudlog only when state has actually changed.
func (c *cloudlogSync) sync(freq uint64, mode string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if freq > 0 {
		c.currentFreq = freq
	}
	if mode != "" {
		c.currentMode = mode
	}

	if !c.enabled || c.url == "" || c.apiKey == "" {
		return
	}
	if c.currentFreq == 0 || c.currentMode == "" {
		return
	}
	if c.currentFreq == c.lastFreq && c.currentMode == c.lastMode {
		return
	}

	c.lastFreq = c.currentFreq
	c.lastMode = c.currentMode

	payload := cloudlogRadioPayload{
		Key:       c.apiKey,
		Radio:     c.radioName,
		Frequency: c.currentFreq,
		Mode:      c.currentMode,
	}
	if c.stationID != "" {
		payload.StationProfileID = c.stationID
	}

	go c.doPost(c.url+"/index.php/api/radio", payload)
}

func (c *cloudlogSync) doPost(url string, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[Cloudlog] marshal error: %v", err)
		return
	}

	resp, err := c.client.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		log.Printf("[Cloudlog] POST error: %v", err)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	if resp.StatusCode >= 400 {
		log.Printf("[Cloudlog] POST returned HTTP %d", resp.StatusCode)
	}
}

func (c *cloudlogSync) testConnection(url, apiKey, stationID string) error {
	url = strings.TrimRight(url, "/")
	payload := cloudlogRadioPayload{
		Key:       apiKey,
		Radio:     "neko-control",
		Frequency: 14074000,
		Mode:      "USB",
	}
	if stationID != "" {
		payload.StationProfileID = stationID
	}

	data, _ := json.Marshal(payload)
	resp, err := c.client.Post(url+"/index.php/api/radio", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	if resp.StatusCode >= 400 {
		return fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type cloudlogStationInfo struct {
	StationID          string `json:"station_id"`
	StationProfileName string `json:"station_profile_name"`
	StationGridsquare  string `json:"station_gridsquare"`
	StationCallsign    string `json:"station_callsign"`
	StationActive      string `json:"station_active"`
}

func (c *cloudlogSync) getStationInfo(url, apiKey string) ([]cloudlogStationInfo, error) {
	url = strings.TrimRight(url, "/") + "/index.php/api/station_info/" + apiKey
	resp, err := c.client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body failed: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}

	var stations []cloudlogStationInfo
	if err := json.Unmarshal(body, &stations); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	return stations, nil
}

func (s *server) handleCloudlogStations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON"})
		return
	}

	stations, err := s.cloudlog.getStationInfo(body.URL, body.APIKey)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(stations)
}

func (s *server) handleCloudlogTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		URL       string `json:"url"`
		APIKey    string `json:"api_key"`
		StationID string `json:"station_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON"})
		return
	}

	err := s.cloudlog.testConnection(body.URL, body.APIKey, body.StationID)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"message": "OK"})
}
