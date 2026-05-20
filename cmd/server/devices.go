package main

import (
	"encoding/json"
	"net/http"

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
func handleDevicesSerial(w http.ResponseWriter, r *http.Request) {
	detailed, err := enumerator.GetDetailedPortsList()
	var ports []string
	if err == nil {
		for _, p := range detailed {
			ports = append(ports, p.Name)
		}
	}
	if ports == nil {
		ports = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ports)
}
