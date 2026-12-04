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

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/settingstore"
)

// CloudlogService handles synchronization with the Cloudlog logging platform.
// It subscribes to events and never needs to be called directly by other services.
type CloudlogService struct {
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

// NewCloudlogService creates the service and subscribes to events.
func NewCloudlogService(bus *eventbus.Bus) *CloudlogService {
	cs := &CloudlogService{
		client: &http.Client{Timeout: 10 * time.Second},
	}

	// Subscribe: sync freq/mode on rig state updates
	eventbus.Subscribe(bus, func(e eventbus.RigStateUpdated) {
		cs.sync(uint64(e.Freq), e.Mode)
	})

	// Subscribe: update radio name on profile change
	eventbus.Subscribe(bus, func(e eventbus.ProfileChanged) {
		if e.Disconnected {
			cs.setRadioName("")
		} else {
			cs.setRadioName(e.RigModelName)
		}
	})

	// Subscribe: update settings on settings change
	eventbus.Subscribe(bus, func(e eventbus.SettingsChanged) {
		if s, ok := e.Settings.(settingstore.Settings); ok {
			cs.UpdateSettings(s)
		}
	})

	return cs
}

// UpdateSettings updates the Cloudlog connection settings.
func (cs *CloudlogService) UpdateSettings(s settingstore.Settings) {
	url := strings.TrimRight(s.CloudlogURL, "/")

	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.enabled == s.CloudlogEnabled &&
		cs.url == url &&
		cs.apiKey == s.CloudlogAPIKey &&
		cs.stationID == s.CloudlogStationID {
		return
	}
	cs.enabled = s.CloudlogEnabled
	cs.url = url
	cs.apiKey = s.CloudlogAPIKey
	cs.stationID = s.CloudlogStationID
	cs.lastFreq = 0
	cs.lastMode = ""
}

func (cs *CloudlogService) setRadioName(name string) {
	cs.mu.Lock()
	cs.radioName = name
	cs.mu.Unlock()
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
func (cs *CloudlogService) sync(freq uint64, mode string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if freq > 0 {
		cs.currentFreq = freq
	}
	if mode != "" {
		cs.currentMode = mode
	}

	if !cs.enabled || cs.url == "" || cs.apiKey == "" {
		return
	}
	if cs.currentFreq == 0 || cs.currentMode == "" {
		return
	}
	if cs.currentFreq == cs.lastFreq && cs.currentMode == cs.lastMode {
		return
	}

	cs.lastFreq = cs.currentFreq
	cs.lastMode = cs.currentMode

	payload := cloudlogRadioPayload{
		Key:       cs.apiKey,
		Radio:     cs.radioName,
		Frequency: cs.currentFreq,
		Mode:      cs.currentMode,
	}
	if cs.stationID != "" {
		payload.StationProfileID = cs.stationID
	}

	go cs.doPost(cs.url+"/index.php/api/radio", payload)
}

func (cs *CloudlogService) doPost(url string, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[Cloudlog] marshal error: %v", err)
		return
	}

	resp, err := cs.client.Post(url, "application/json", bytes.NewReader(data))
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

func (cs *CloudlogService) testConnection(url, apiKey, stationID string) error {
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
	resp, err := cs.client.Post(url+"/index.php/api/radio", "application/json", bytes.NewReader(data))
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

func (cs *CloudlogService) getStationInfo(url, apiKey string) ([]cloudlogStationInfo, error) {
	url = strings.TrimRight(url, "/") + "/index.php/api/station_info/" + apiKey
	resp, err := cs.client.Get(url)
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

// HandleTest handles POST /api/cloudlog/test.
func (cs *CloudlogService) HandleTest(w http.ResponseWriter, r *http.Request) {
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

	err := cs.testConnection(body.URL, body.APIKey, body.StationID)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"message": "OK"})
}

// HandleStations handles POST /api/cloudlog/stations.
func (cs *CloudlogService) HandleStations(w http.ResponseWriter, r *http.Request) {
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

	stations, err := cs.getStationInfo(body.URL, body.APIKey)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(stations)
}
