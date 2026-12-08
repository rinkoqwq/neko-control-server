package spectrum

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestEncodeDecodeFrameRoundTrip(t *testing.T) {
	in := Frame{
		Seq:  42,
		TsMs: 123456,
		Meta: FrameMeta{
			ScopeID:   1,
			AxisKnown: true,
			FixedMode: true,
			TXPaused:  false,
			FreqA:     7000000,
			FreqB:     7200000,
		},
		Bins: []byte{0, 10, 128, 255},
	}

	raw := EncodeFrame(in)
	if len(raw) != WireHeaderSize+len(in.Bins) {
		t.Fatalf("unexpected encoded length: got %d, want %d", len(raw), WireHeaderSize+len(in.Bins))
	}

	out, err := DecodeFrame(raw)
	if err != nil {
		t.Fatalf("DecodeFrame failed: %v", err)
	}
	if out.Seq != in.Seq || out.TsMs != in.TsMs {
		t.Fatalf("header mismatch: got seq=%d ts=%d", out.Seq, out.TsMs)
	}
	if out.Meta.ScopeID != 1 || !out.Meta.AxisKnown || !out.Meta.FixedMode || out.Meta.TXPaused {
		t.Fatalf("flags mismatch: %+v", out.Meta)
	}
	if out.Meta.FreqA != in.Meta.FreqA || out.Meta.FreqB != in.Meta.FreqB {
		t.Fatalf("freq mismatch: got (%v,%v) want (%v,%v)", out.Meta.FreqA, out.Meta.FreqB, in.Meta.FreqA, in.Meta.FreqB)
	}
	for i, b := range in.Bins {
		if out.Bins[i] != b {
			t.Fatalf("bin[%d] = %d, want %d", i, out.Bins[i], b)
		}
	}
}

func TestNormalizeSpectrumLine(t *testing.T) {
	raw := []byte{0, 80, 160, 200}
	norm := normalizeSpectrumLine(raw, 0, 160)
	if norm[0] != 0 || norm[1] != 127 || norm[2] != 255 || norm[3] != 255 {
		t.Fatalf("unexpected normalized values: %v", norm)
	}
}

func TestDecimateBinsPeakHold(t *testing.T) {
	out := DecimateBins([]byte{10, 80, 20, 30, 200}, 2)
	want := []byte{80, 30, 200}
	if len(out) != len(want) {
		t.Fatalf("len=%d want %d", len(out), len(want))
	}
	for i := range want {
		if out[i] != want[i] {
			t.Fatalf("out[%d]=%d want %d", i, out[i], want[i])
		}
	}
}

func TestHubOnDemandStartStopAndControl(t *testing.T) {
	hub := NewHub()
	hub.SetIdleGrace(100 * time.Millisecond)
	hub.SetSource(NewMockSource(14074000))
	defer hub.Stop()

	if st := hub.Status(); st.Running {
		t.Fatalf("expected source stopped with 0 clients")
	}

	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	// First message should be JSON hello.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	if mt != websocket.TextMessage || !strings.Contains(string(data), `"type":"hello"`) {
		t.Fatalf("expected hello text msg, got type=%d data=%q", mt, string(data))
	}

	// Next should be binary spectrum frames.
	gotFrame := false
	for i := 0; i < 10; i++ {
		mt, data, err = conn.ReadMessage()
		if err != nil {
			t.Fatalf("read frame failed: %v", err)
		}
		if mt == websocket.BinaryMessage {
			f, err := DecodeFrame(data)
			if err != nil {
				t.Fatalf("decode frame failed: %v", err)
			}
			if len(f.Bins) != 475 || f.Meta.FreqA != 14074000 {
				t.Fatalf("unexpected frame: bins=%d freqA=%v", len(f.Bins), f.Meta.FreqA)
			}
			gotFrame = true
			break
		}
	}
	if !gotFrame {
		t.Fatalf("never received binary spectrum frame")
	}

	// Send control command to change span.
	if err := conn.WriteJSON(ControlCmd{Type: "setSpan", SpanHz: 50000}); err != nil {
		t.Fatalf("write control failed: %v", err)
	}

	gotState := false
	for i := 0; i < 20; i++ {
		mt, data, err = conn.ReadMessage()
		if err != nil {
			t.Fatalf("read after control failed: %v", err)
		}
		if mt == websocket.TextMessage && strings.Contains(string(data), `"spanHz":50000`) {
			gotState = true
			break
		}
	}
	if !gotState {
		t.Fatalf("expected state broadcast with spanHz=50000")
	}

	// Disconnect client and verify idle auto-stop.
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !hub.Status().Running {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected source to auto-stop after idle grace")
}
