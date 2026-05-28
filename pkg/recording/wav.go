package recording

import (
	"encoding/binary"
	"fmt"
	"io"
)

// WAVHeader represents the standard 44-byte WAV file header.
type WAVHeader struct {
	SampleRate    uint32
	NumChannels   uint16
	BitsPerSample uint16
	DataSize      uint32
}

// DurationMs returns the duration of the audio in milliseconds.
func (h *WAVHeader) DurationMs() int64 {
	bytesPerSample := int64(h.BitsPerSample) / 8
	bytesPerSecond := int64(h.SampleRate) * int64(h.NumChannels) * bytesPerSample
	if bytesPerSecond == 0 {
		return 0
	}
	return int64(h.DataSize) * 1000 / bytesPerSecond
}

// parseWAVHeader reads and parses a standard WAV header from the reader.
func parseWAVHeader(r io.Reader) (*WAVHeader, error) {
	var buf [44]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return nil, fmt.Errorf("failed to read WAV header: %w", err)
	}

	// Validate header check
	if string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WAVE" || string(buf[12:16]) != "fmt " {
		return nil, fmt.Errorf("invalid WAV file header")
	}

	audioFormat := binary.LittleEndian.Uint16(buf[20:22])
	if audioFormat != 1 {
		return nil, fmt.Errorf("not PCM format (got %d)", audioFormat)
	}

	numChannels := binary.LittleEndian.Uint16(buf[22:24])
	sampleRate := binary.LittleEndian.Uint32(buf[24:28])
	bitsPerSample := binary.LittleEndian.Uint16(buf[34:36])

	// Validate data chunk
	if string(buf[36:40]) != "data" {
		return nil, fmt.Errorf("missing data chunk")
	}
	dataSize := binary.LittleEndian.Uint32(buf[40:44])

	return &WAVHeader{
		SampleRate:    sampleRate,
		NumChannels:   numChannels,
		BitsPerSample: bitsPerSample,
		DataSize:      dataSize,
	}, nil
}

// Maximum recording duration in milliseconds.
const MaxDurationMs = 20000

// validateWAV checks that the WAV header describes mono 16-bit PCM within duration limits.
func validateWAV(h *WAVHeader) error {
	if h.NumChannels != 1 {
		return fmt.Errorf("expected mono audio, got %d channels", h.NumChannels)
	}
	if h.BitsPerSample != 16 {
		return fmt.Errorf("expected 16-bit audio, got %d-bit", h.BitsPerSample)
	}
	if dur := h.DurationMs(); dur > MaxDurationMs {
		return fmt.Errorf("recording too long: %dms (max %dms)", dur, MaxDurationMs)
	}
	return nil
}
