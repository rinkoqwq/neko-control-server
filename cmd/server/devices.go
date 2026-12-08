package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"go.bug.st/serial/enumerator"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/hamlib"
)

// handleDevicesRigs returns the list of supported rig models.
func handleDevicesRigs(w http.ResponseWriter, r *http.Request) {
	rigs := hamlib.ListRigs()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rigs)
}

// handleDevicesAudio returns the list of capture and playback audio devices.
func handleDevicesAudio(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "true"
	capture, playback, err := audio.ListDevicesJSON(refresh)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if capture == nil {
		capture = []audio.AudioDeviceInfo{}
	}
	if playback == nil {
		playback = []audio.AudioDeviceInfo{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"capture":  capture,
		"playback": playback,
	})
}

// handleDevicesSerial returns the list of available serial ports.
// On Linux, stable /dev/serial/by-id/* symlinks are appended alongside raw /dev/tty* names.
func handleDevicesSerial(w http.ResponseWriter, r *http.Request) {
	seen := make(map[string]bool)
	var ports []string

	if detailed, err := enumerator.GetDetailedPortsList(); err == nil {
		for _, p := range detailed {
			if p.Name != "" && !seen[p.Name] {
				seen[p.Name] = true
				ports = append(ports, p.Name)
			}
		}
	}

	if entries, err := os.ReadDir("/dev/serial/by-id"); err == nil {
		var byID []string
		for _, e := range entries {
			full := filepath.Join("/dev/serial/by-id", e.Name())
			if !seen[full] {
				seen[full] = true
				byID = append(byID, full)
			}
		}
		sort.Strings(byID)
		ports = append(ports, byID...)
	}

	if ports == nil {
		ports = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ports)
}
