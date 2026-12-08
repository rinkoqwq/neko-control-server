package spectrum

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultIdleGrace = 2 * time.Second
	clientQueueSize  = 2
	writeTimeout     = 5 * time.Second
)

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// HubStatus is returned by GET /api/spectrum/status.
type HubStatus struct {
	Available   bool        `json:"available"`
	Running     bool        `json:"running"`
	Source      string      `json:"source"`
	Clients     int         `json:"clients"`
	FPS         float64     `json:"fps"`
	LastBins    int         `json:"lastBins"`
	FramesTotal uint64      `json:"framesTotal"`
	DropsTotal  uint64      `json:"dropsTotal"`
	Caps        Caps        `json:"caps"`
	State       SourceState `json:"state"`
}

type wsClient struct {
	conn     *websocket.Conn
	binCh    chan []byte
	txtCh    chan []byte
	done     chan struct{}
	closeOnce sync.Once

	decimate   int
	minGapNs   int64
	lastSentNs int64
}

func newWSClient(conn *websocket.Conn, maxFPS float64, decimate int) *wsClient {
	if decimate < 1 {
		decimate = 1
	}
	if decimate > 8 {
		decimate = 8
	}
	var minGap int64
	if maxFPS > 0 && maxFPS <= 120 {
		minGap = int64(float64(time.Second) / maxFPS)
	}
	c := &wsClient{
		conn:     conn,
		binCh:    make(chan []byte, clientQueueSize),
		txtCh:    make(chan []byte, 8),
		done:     make(chan struct{}),
		decimate: decimate,
		minGapNs: minGap,
	}
	go c.writeLoop()
	return c
}

func (c *wsClient) sendBinaryDropOldest(payload []byte) (dropped bool) {
	select {
	case <-c.done:
		return false
	default:
	}

	// Fast path
	select {
	case c.binCh <- payload:
		return false
	default:
	}

	// Drop oldest queued frame so the client always receives the freshest spectrum line.
	select {
	case <-c.binCh:
		dropped = true
	default:
	}
	select {
	case c.binCh <- payload:
	default:
		dropped = true
	}
	return dropped
}

func (c *wsClient) sendText(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case <-c.done:
		return
	default:
	}
	select {
	case c.txtCh <- data:
	default:
		// Drop oldest control message if client stalled
		select {
		case <-c.txtCh:
		default:
		}
		select {
		case c.txtCh <- data:
		default:
		}
	}
}

func (c *wsClient) writeLoop() {
	defer c.close()
	for {
		// Prioritize control/hello text messages over binary frames.
		select {
		case <-c.done:
			return
		case msg := <-c.txtCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
			continue
		default:
		}

		select {
		case <-c.done:
			return
		case msg := <-c.txtCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case frame := <-c.binCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		}
	}
}

func (c *wsClient) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

// Hub manages spectrum WebSocket clients and starts/stops the active Source on demand.
type Hub struct {
	mu          sync.Mutex
	clients     map[*wsClient]struct{}
	source      Source
	running     bool
	runCancel   context.CancelFunc
	runDone     chan struct{}
	idleTimer   *time.Timer
	idleGrace   time.Duration
	stopped     bool
	lastBins    int
	lastFrameAt time.Time
	fpsEMA      float64

	framesTotal atomic.Uint64
	dropsTotal  atomic.Uint64
}

// NewHub creates a new spectrum Hub with default 2-second idle grace period.
func NewHub() *Hub {
	return &Hub{
		clients:   make(map[*wsClient]struct{}),
		idleGrace: defaultIdleGrace,
	}
}

// SetIdleGrace overrides the zero-subscriber stop delay (useful in tests).
func (h *Hub) SetIdleGrace(d time.Duration) {
	h.mu.Lock()
	h.idleGrace = d
	h.mu.Unlock()
}

// SetSource replaces the active spectrum source.
// Any currently running source is cleanly stopped before swapping.
// If clients are currently connected, the new source starts immediately.
func (h *Hub) SetSource(src Source) {
	h.mu.Lock()
	h.cancelIdleTimerLocked()
	prevCancel, prevDone := h.stopRunnerLocked()
	h.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
		<-prevDone
	}

	h.mu.Lock()
	if prevObs, ok := h.source.(StateObservable); ok {
		prevObs.SetStateObserver(nil)
	}
	h.source = src
	if obs, ok := src.(StateObservable); ok {
		obs.SetStateObserver(func(st SourceState) {
			h.broadcastState(st)
		})
	}
	h.lastBins = 0
	h.fpsEMA = 0
	h.lastFrameAt = time.Time{}

	hello := h.helloLocked()
	clients := h.snapshotClientsLocked()
	if !h.stopped && h.source != nil && len(h.clients) > 0 {
		h.startRunnerLocked()
	}
	h.mu.Unlock()

	for _, c := range clients {
		c.sendText(hello)
	}
}

// Stop halts the active source and closes all connected WebSocket clients.
func (h *Hub) Stop() {
	h.mu.Lock()
	h.stopped = true
	h.cancelIdleTimerLocked()
	prevCancel, prevDone := h.stopRunnerLocked()
	clients := h.snapshotClientsLocked()
	h.clients = make(map[*wsClient]struct{})
	h.mu.Unlock()

	for _, c := range clients {
		c.close()
	}
	if prevCancel != nil {
		prevCancel()
		<-prevDone
	}
}

// OnPTT forwards rig PTT transitions to the active source if it implements PTTListener.
func (h *Hub) OnPTT(tx bool) {
	h.mu.Lock()
	src := h.source
	h.mu.Unlock()
	if l, ok := src.(PTTListener); ok {
		l.OnPTT(tx)
	}
}

// OnFreq forwards CAT frequency updates to the active source if it implements FreqListener.
func (h *Hub) OnFreq(freqHz float64) {
	h.mu.Lock()
	src := h.source
	h.mu.Unlock()
	if l, ok := src.(FreqListener); ok {
		l.OnFreq(freqHz)
	}
}

// Status returns a snapshot of hub and source runtime statistics.
func (h *Hub) Status() HubStatus {
	h.mu.Lock()
	defer h.mu.Unlock()

	st := HubStatus{
		Available:   h.source != nil,
		Running:     h.running,
		Clients:     len(h.clients),
		FPS:         h.fpsEMA,
		LastBins:    h.lastBins,
		FramesTotal: h.framesTotal.Load(),
		DropsTotal:  h.dropsTotal.Load(),
	}
	if h.source != nil {
		st.Source = h.source.Name()
		st.Caps = h.source.Caps()
		if ctrl, ok := h.source.(Controller); ok {
			st.State = ctrl.State()
		}
	}
	return st
}

// HandleStatus serves GET /api/spectrum/status.
func (h *Hub) HandleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.Status())
}

// HandleWS upgrades and serves the /spectrum WebSocket endpoint.
func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[Spectrum] ws upgrade error: %v", err)
		return
	}

	var maxFPS float64
	if q := r.URL.Query().Get("fps"); q != "" {
		if v, err := strconv.ParseFloat(q, 64); err == nil && v > 0 {
			maxFPS = v
		}
	}
	decimate := 1
	if q := r.URL.Query().Get("decimate"); q != "" {
		if v, err := strconv.Atoi(q); err == nil && v > 1 {
			decimate = v
		}
	}

	c := newWSClient(conn, maxFPS, decimate)

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		c.close()
		return
	}
	h.clients[c] = struct{}{}
	h.cancelIdleTimerLocked()
	if h.source != nil && !h.running {
		h.startRunnerLocked()
	}
	hello := h.helloLocked()
	clientCount := len(h.clients)
	h.mu.Unlock()

	log.Printf("[Spectrum] client connected (%s), total=%d", r.RemoteAddr, clientCount)
	c.sendText(hello)

	defer func() {
		c.close()
		h.mu.Lock()
		delete(h.clients, c)
		rem := len(h.clients)
		if rem == 0 && h.running && !h.stopped {
			h.scheduleIdleStopLocked()
		}
		h.mu.Unlock()
		log.Printf("[Spectrum] client disconnected (%s), remaining=%d", r.RemoteAddr, rem)
	}()

	for {
		msgType, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var cmd ControlCmd
		if err := json.Unmarshal(raw, &cmd); err != nil {
			c.sendText(ErrorMsg{Type: "error", Message: "invalid control JSON"})
			continue
		}
		h.handleControl(c, cmd)
	}
}

func (h *Hub) handleControl(sender *wsClient, cmd ControlCmd) {
	h.mu.Lock()
	src := h.source
	h.mu.Unlock()

	ctrl, ok := src.(Controller)
	if !ok || ctrl == nil {
		sender.sendText(ErrorMsg{Type: "error", Message: "active spectrum source does not support control"})
		return
	}

	state, err := ctrl.ApplyControl(cmd)
	if err != nil {
		sender.sendText(ErrorMsg{Type: "error", Message: err.Error()})
		return
	}

	h.broadcastState(state)
}

func (h *Hub) broadcastState(state SourceState) {
	h.mu.Lock()
	clients := h.snapshotClientsLocked()
	h.mu.Unlock()
	msg := StateMsg{Type: "state", State: state}
	for _, c := range clients {
		c.sendText(msg)
	}
}

func (h *Hub) broadcastFrame(f Frame) {
	now := time.Now()
	nowNs := now.UnixNano()
	h.framesTotal.Add(1)

	h.mu.Lock()
	h.lastBins = len(f.Bins)
	if !h.lastFrameAt.IsZero() {
		dt := now.Sub(h.lastFrameAt).Seconds()
		if dt > 0.001 && dt < 5 {
			inst := 1.0 / dt
			if h.fpsEMA == 0 {
				h.fpsEMA = inst
			} else {
				h.fpsEMA = h.fpsEMA*0.85 + inst*0.15
			}
		}
	}
	h.lastFrameAt = now
	clients := h.snapshotClientsLocked()
	h.mu.Unlock()

	if len(clients) == 0 {
		return
	}

	var fullEncoded []byte
	for _, c := range clients {
		if c.minGapNs > 0 && nowNs-c.lastSentNs < c.minGapNs {
			continue
		}
		c.lastSentNs = nowNs

		var payload []byte
		if c.decimate <= 1 {
			if fullEncoded == nil {
				fullEncoded = EncodeFrame(f)
			}
			payload = fullEncoded
		} else {
			df := f
			df.Bins = DecimateBins(f.Bins, c.decimate)
			payload = EncodeFrame(df)
		}

		if c.sendBinaryDropOldest(payload) {
			h.dropsTotal.Add(1)
		}
	}
}

func (h *Hub) helloLocked() HelloMsg {
	if h.source == nil {
		return HelloMsg{Type: "hello", Active: false}
	}
	var st SourceState
	if ctrl, ok := h.source.(Controller); ok {
		st = ctrl.State()
	}
	return HelloMsg{
		Type:   "hello",
		Active: true,
		Caps:   h.source.Caps(),
		State:  st,
	}
}

func (h *Hub) snapshotClientsLocked() []*wsClient {
	out := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		out = append(out, c)
	}
	return out
}

func (h *Hub) startRunnerLocked() {
	if h.running || h.source == nil {
		return
	}
	src := h.source
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.running = true
	h.runCancel = cancel
	h.runDone = done

	log.Printf("[Spectrum] Starting source %q", src.Name())
	go func() {
		defer close(done)
		err := src.Run(ctx, h.broadcastFrame)
		if err != nil && ctx.Err() == nil {
			log.Printf("[Spectrum] Source %q exited with error: %v", src.Name(), err)
		} else {
			log.Printf("[Spectrum] Source %q stopped", src.Name())
		}

		h.mu.Lock()
		if h.runDone == done {
			h.running = false
			h.runCancel = nil
			h.runDone = nil
		}
		h.mu.Unlock()
	}()
}

func (h *Hub) stopRunnerLocked() (context.CancelFunc, chan struct{}) {
	if !h.running || h.runCancel == nil {
		return nil, nil
	}
	cancel := h.runCancel
	done := h.runDone
	h.running = false
	h.runCancel = nil
	h.runDone = nil
	return cancel, done
}

func (h *Hub) cancelIdleTimerLocked() {
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
}

func (h *Hub) scheduleIdleStopLocked() {
	h.cancelIdleTimerLocked()
	grace := h.idleGrace
	if grace <= 0 {
		cancel, _ := h.stopRunnerLocked()
		if cancel != nil {
			cancel()
		}
		return
	}
	h.idleTimer = time.AfterFunc(grace, func() {
		h.mu.Lock()
		h.idleTimer = nil
		if len(h.clients) > 0 || !h.running {
			h.mu.Unlock()
			return
		}
		cancel, _ := h.stopRunnerLocked()
		h.mu.Unlock()
		if cancel != nil {
			log.Printf("[Spectrum] No subscribers for %v — pausing source", grace)
			cancel()
		}
	})
}
