package spectrum

import (
	"encoding/binary"
	"fmt"
	"math"
)

const (
	// WireMagic identifies a neko-control binary spectrum frame ("DX" in LE = 0x5844).
	WireMagic uint16 = 0x5844
	// WireVersion is the binary frame header version.
	WireVersion uint8 = 1
	// WireHeaderSize is the fixed binary header size in bytes.
	// Layout (little-endian):
	//   [0:2]   uint16  magic (0x5844)
	//   [2]     uint8   version (1)
	//   [3]     uint8   flags (bit0=axisKnown, bit1=fixedMode, bit2=txPaused, bits4..5=scopeId)
	//   [4:6]   uint16  seq
	//   [6:8]   uint16  bins
	//   [8:12]  uint32  tsMs
	//   [12:20] float64 freqA (centerHz in center mode, lowEdgeHz in fixed mode)
	//   [20:28] float64 freqB (spanHz in center mode, highEdgeHz in fixed mode)
	//   [28:]   uint8[] amplitude bins (0..255, 255 = strongest)
	WireHeaderSize = 28

	FlagAxisKnown uint8 = 1 << 0
	FlagFixedMode uint8 = 1 << 1
	FlagTXPaused  uint8 = 1 << 2
)

// HelloMsg is sent as JSON when a client connects or the active source changes.
type HelloMsg struct {
	Type   string      `json:"type"`
	Active bool        `json:"active"`
	Caps   Caps        `json:"caps"`
	State  SourceState `json:"state"`
}

// StateMsg broadcasts updated source control state to all connected clients.
type StateMsg struct {
	Type  string      `json:"type"`
	State SourceState `json:"state"`
}

// ErrorMsg reports a control error back to the requesting client.
type ErrorMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// EncodeFrame serializes a Frame into the 28-byte header + payload wire format.
func EncodeFrame(f Frame) []byte {
	n := len(f.Bins)
	if n > math.MaxUint16 {
		n = math.MaxUint16
	}
	buf := make([]byte, WireHeaderSize+n)

	var flags uint8
	if f.Meta.AxisKnown {
		flags |= FlagAxisKnown
	}
	if f.Meta.FixedMode {
		flags |= FlagFixedMode
	}
	if f.Meta.TXPaused {
		flags |= FlagTXPaused
	}
	flags |= (f.Meta.ScopeID & 0x03) << 4

	binary.LittleEndian.PutUint16(buf[0:2], WireMagic)
	buf[2] = WireVersion
	buf[3] = flags
	binary.LittleEndian.PutUint16(buf[4:6], f.Seq)
	binary.LittleEndian.PutUint16(buf[6:8], uint16(n))
	binary.LittleEndian.PutUint32(buf[8:12], f.TsMs)
	binary.LittleEndian.PutUint64(buf[12:20], math.Float64bits(f.Meta.FreqA))
	binary.LittleEndian.PutUint64(buf[20:28], math.Float64bits(f.Meta.FreqB))
	copy(buf[WireHeaderSize:], f.Bins[:n])
	return buf
}

// DecodeFrame parses a wire-encoded binary spectrum frame.
func DecodeFrame(buf []byte) (Frame, error) {
	if len(buf) < WireHeaderSize {
		return Frame{}, fmt.Errorf("spectrum: short frame (%d < %d)", len(buf), WireHeaderSize)
	}
	magic := binary.LittleEndian.Uint16(buf[0:2])
	if magic != WireMagic {
		return Frame{}, fmt.Errorf("spectrum: bad magic 0x%04x", magic)
	}
	if buf[2] != WireVersion {
		return Frame{}, fmt.Errorf("spectrum: unsupported version %d", buf[2])
	}
	binsLen := int(binary.LittleEndian.Uint16(buf[6:8]))
	if len(buf) < WireHeaderSize+binsLen {
		return Frame{}, fmt.Errorf("spectrum: truncated payload (%d < %d)", len(buf)-WireHeaderSize, binsLen)
	}

	flags := buf[3]
	bins := make([]byte, binsLen)
	copy(bins, buf[WireHeaderSize:WireHeaderSize+binsLen])

	return Frame{
		Seq:  binary.LittleEndian.Uint16(buf[4:6]),
		TsMs: binary.LittleEndian.Uint32(buf[8:12]),
		Meta: FrameMeta{
			AxisKnown: (flags & FlagAxisKnown) != 0,
			FixedMode: (flags & FlagFixedMode) != 0,
			TXPaused:  (flags & FlagTXPaused) != 0,
			ScopeID:   (flags >> 4) & 0x03,
			FreqA:     math.Float64frombits(binary.LittleEndian.Uint64(buf[12:20])),
			FreqB:     math.Float64frombits(binary.LittleEndian.Uint64(buf[20:28])),
		},
		Bins: bins,
	}, nil
}

// DecimateBins downsamples bins by factor using peak-hold (max pooling) so narrow signals stay visible.
func DecimateBins(src []byte, factor int) []byte {
	if factor <= 1 || len(src) == 0 {
		return src
	}
	outLen := (len(src) + factor - 1) / factor
	out := make([]byte, outLen)
	for i := 0; i < outLen; i++ {
		start := i * factor
		end := start + factor
		if end > len(src) {
			end = len(src)
		}
		var peak byte
		for j := start; j < end; j++ {
			if src[j] > peak {
				peak = src[j]
			}
		}
		out[i] = peak
	}
	return out
}
