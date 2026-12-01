package jobs

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/net/websocket"
)

const (
	DefaultMonitorTimeout    = 5 * time.Minute
	MaxMonitorTimeout        = 30 * time.Minute
	MaxMonitorTimeoutOneshot = 10 * time.Minute

	defaultMonitorMaxQueue     = 64
	defaultMonitorDedupWindow  = 30 * time.Second
	defaultMonitorRateInterval = 1500 * time.Millisecond
	defaultMonitorBurst        = 4
	defaultMonitorMaxRawBytes  = 32 << 20 // 32 MiB hard raw log/output flood cap
	maxMonitorLineBytes        = 64 << 10 // 64 KiB max line scan buffer
	maxMonitorEventInline      = 1024     // inline event preview length
	maxWSMessageBytes          = 1 << 20  // 1 MiB WebSocket frame limit
	monitorHandoffGrace        = 500 * time.Millisecond
)

// MonitorConfig configures a background event-observation monitor inside Registry.
type MonitorConfig struct {
	Command     string        // shell script emitting line-delimited events on stdout (mutually exclusive with WSURL)
	Cwd         string        // working directory for Command
	WSURL       string        // optional ws:// or wss:// endpoint (mutually exclusive with Command)
	WSProtocols []string      // optional WebSocket subprotocol tokens
	Description string        // concise human label for UI markers/status
	Timeout     time.Duration // watch deadline (default 5m; capped by caller)
	LogPath     string        // optional 0600 file path to persist raw output stream
	MaxQueue    int           // max buffered unread events before backpressure coalescing (default 64)
	DedupWindow time.Duration // window to suppress repeated identical event lines (<0 disables, 0 → 30s)
	RateMinGap  time.Duration // min interval between wakeups after initial burst (<0 disables, 0 → 1.5s)
	Burst       int           // immediate unthrottled wakeups before RateMinGap applies (0 → 4)
	MaxRawBytes int64         // hard raw output ceiling before stopping a runaway flooder (0 → 32 MiB)
	OnWake      func()        // optional non-blocking callback invoked when actionable events or terminal state arrive

	// AllowPrivateWS permits loopback/private WebSocket targets in unit tests only;
	// production callers leave this false so RFC1918/loopback/link-local/metadata IPs are denied.
	AllowPrivateWS bool
}

// MonitorBatch is a drained, exact-once batch of actionable events and/or terminal
// lifecycle transition from one monitor.
type MonitorBatch struct {
	ID              int
	Description     string
	Command         string
	LogPath         string
	Events          []string
	Coalesced       int    // intermediate lines dropped from inline batch due to backpressure
	SuppressedDupes int    // duplicate lines suppressed since the previous drain
	Done            bool   // monitor reached a terminal state (Exited, Failed, TimedOut)
	Status          Status // Running while active, or Exited/Failed/TimedOut when Done
	Exit            int
	TerminalNote    string // deadline, WebSocket close, flood-stop, or stderr failure summary
}

type monitorState struct {
	mu              sync.Mutex
	logFile         *os.File
	logPath         string
	rawBytes        int64
	maxRawBytes     int64
	floodExceeded   bool
	killed          bool
	pending         []string
	maxQueue        int
	coalesced       int
	batchCoalesced  int
	totalEvents     int
	suppressedDupes int
	batchDupes      int
	dedupWindow     time.Duration
	recentSeen      map[string]time.Time
	rateMinGap      time.Duration
	burst           int
	burstUsed       int
	lastWake        time.Time
	wakeTimer       *time.Timer
	onWake          func()
	terminalReady   bool
	terminalSent    bool
	terminalStatus  Status
	terminalExit    int
	terminalNote    string
	leaseEnd        func()
	leaseTimer      *time.Timer
	leaseOnce       sync.Once
}

func newMonitorState(cfg MonitorConfig) (*monitorState, error) {
	maxQ := cfg.MaxQueue
	if maxQ <= 0 {
		maxQ = defaultMonitorMaxQueue
	}
	dedup := cfg.DedupWindow
	if dedup == 0 {
		dedup = defaultMonitorDedupWindow
	} else if dedup < 0 {
		dedup = 0
	}
	gap := cfg.RateMinGap
	if gap == 0 {
		gap = defaultMonitorRateInterval
	} else if gap < 0 {
		gap = 0
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = defaultMonitorBurst
	}
	maxRaw := cfg.MaxRawBytes
	if maxRaw <= 0 {
		maxRaw = defaultMonitorMaxRawBytes
	}

	var lf *os.File
	if cfg.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.LogPath), 0o700); err != nil {
			return nil, err
		}
		_ = os.Chmod(filepath.Dir(cfg.LogPath), 0o700)
		f, err := os.OpenFile(cfg.LogPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		lf = f
	}

	return &monitorState{
		logFile:     lf,
		logPath:     cfg.LogPath,
		maxRawBytes: maxRaw,
		maxQueue:    maxQ,
		dedupWindow: dedup,
		recentSeen:  make(map[string]time.Time),
		rateMinGap:  gap,
		burst:       burst,
		onWake:      cfg.OnWake,
	}, nil
}

func (m *monitorState) writeRaw(p []byte) bool {
	if len(p) == 0 {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.floodExceeded {
		return false
	}
	remain := m.maxRawBytes - m.rawBytes
	if int64(len(p)) > remain {
		if remain > 0 && m.logFile != nil {
			_, _ = m.logFile.Write(p[:remain])
		}
		m.rawBytes = m.maxRawBytes
		m.floodExceeded = true
		return false
	}
	m.rawBytes += int64(len(p))
	if m.logFile != nil {
		_, _ = m.logFile.Write(p)
	}
	return true
}

func (m *monitorState) pushEvent(rawLine string, now time.Time) {
	line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
	if line == "" {
		return
	}
	if len(line) > maxMonitorEventInline {
		line = line[:maxMonitorEventInline] + " …[truncated inline; full line in monitor log]"
	}

	m.mu.Lock()
	if m.killed || m.terminalSent {
		m.mu.Unlock()
		return
	}
	if m.dedupWindow > 0 {
		if prev, ok := m.recentSeen[line]; ok && now.Sub(prev) < m.dedupWindow {
			m.suppressedDupes++
			m.batchDupes++
			m.mu.Unlock()
			return
		}
		if len(m.recentSeen) >= 128 {
			// Evict expired or arbitrary entries to bound dedup map memory.
			for k, ts := range m.recentSeen {
				if now.Sub(ts) >= m.dedupWindow {
					delete(m.recentSeen, k)
				}
			}
			if len(m.recentSeen) >= 128 {
				for k := range m.recentSeen {
					delete(m.recentSeen, k)
					break
				}
			}
		}
		m.recentSeen[line] = now
	}

	m.totalEvents++
	if len(m.pending) >= m.maxQueue {
		// Bounded backpressure: preserve the earliest unread context (first quarter)
		// and roll the oldest middle item off so both onset and latest state survive.
		dropIdx := max(m.maxQueue/4, 1)
		if dropIdx >= len(m.pending) {
			dropIdx = 0
		}
		copy(m.pending[dropIdx:], m.pending[dropIdx+1:])
		m.pending[len(m.pending)-1] = line
		m.coalesced++
		m.batchCoalesced++
	} else {
		m.pending = append(m.pending, line)
	}
	wakeNow := m.scheduleWakeLocked(now, false)
	onWake := m.onWake
	m.mu.Unlock()

	if wakeNow && onWake != nil {
		onWake()
	}
}

func (m *monitorState) releaseLease() {
	m.leaseOnce.Do(func() {
		m.mu.Lock()
		t := m.leaseTimer
		m.leaseTimer = nil
		end := m.leaseEnd
		m.leaseEnd = nil
		m.mu.Unlock()
		if t != nil {
			t.Stop()
		}
		if end != nil {
			end()
		}
	})
}

func (m *monitorState) finish(st Status, exit int, note string) {
	m.mu.Lock()
	if m.wakeTimer != nil {
		m.wakeTimer.Stop()
		m.wakeTimer = nil
	}
	if m.logFile != nil {
		_ = m.logFile.Close()
		m.logFile = nil
	}
	if m.killed || st == Killed {
		m.killed = true
		m.pending = nil
		m.mu.Unlock()
		m.releaseLease()
		return
	}
	m.terminalReady = true
	m.terminalStatus = st
	m.terminalExit = exit
	m.terminalNote = note
	onWake := m.onWake
	// If a wakeup consumer is wired, hold the sleep lease briefly until the
	// terminal batch is drained (preserving the sleep assertion across the
	// monitor-exit -> wakeup-turn handoff), bounded by monitorHandoffGrace so a
	// blocked modal never holds sleep indefinitely. Without a wakeup consumer,
	// release immediately on exit.
	if onWake != nil && m.leaseEnd != nil && m.leaseTimer == nil {
		m.leaseTimer = time.AfterFunc(monitorHandoffGrace, m.releaseLease)
	}
	m.mu.Unlock()

	if onWake == nil {
		m.releaseLease()
		return
	}
	onWake()
}

func (m *monitorState) markKilled() {
	m.mu.Lock()
	m.killed = true
	m.pending = nil
	if m.wakeTimer != nil {
		m.wakeTimer.Stop()
		m.wakeTimer = nil
	}
	if m.logFile != nil {
		_ = m.logFile.Close()
		m.logFile = nil
	}
	m.mu.Unlock()
	m.releaseLease()
}

func (m *monitorState) scheduleWakeLocked(now time.Time, force bool) bool {
	if m.onWake == nil {
		return false
	}
	if force || m.rateMinGap <= 0 {
		m.lastWake = now
		return true
	}
	if now.Sub(m.lastWake) >= m.rateMinGap {
		m.burstUsed = 1
		m.lastWake = now
		return true
	}
	if m.burstUsed < m.burst {
		m.burstUsed++
		m.lastWake = now
		return true
	}
	if m.wakeTimer == nil {
		wait := m.rateMinGap - now.Sub(m.lastWake)
		if wait < 10*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		onWake := m.onWake
		m.wakeTimer = time.AfterFunc(wait, func() {
			m.mu.Lock()
			m.wakeTimer = nil
			hasWork := !m.killed && (len(m.pending) > 0 || (m.terminalReady && !m.terminalSent))
			if hasWork {
				m.lastWake = time.Now()
				m.burstUsed = 0
			}
			m.mu.Unlock()
			if hasWork && onWake != nil {
				onWake()
			}
		})
	}
	return false
}

func (m *monitorState) drain(j *job) (MonitorBatch, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.killed {
		return MonitorBatch{}, false
	}
	hasEvents := len(m.pending) > 0
	hasTerminal := m.terminalReady && !m.terminalSent
	if !hasEvents && !hasTerminal {
		return MonitorBatch{}, false
	}
	ev := m.pending
	m.pending = nil
	coal := m.batchCoalesced
	m.batchCoalesced = 0
	dupes := m.batchDupes
	m.batchDupes = 0

	done := false
	st := Running
	exit := 0
	note := ""
	if hasTerminal {
		m.terminalSent = true
		done = true
		st = m.terminalStatus
		exit = m.terminalExit
		note = m.terminalNote
	}

	return MonitorBatch{
		ID:              j.id,
		Description:     j.desc,
		Command:         j.command,
		LogPath:         m.logPath,
		Events:          ev,
		Coalesced:       coal,
		SuppressedDupes: dupes,
		Done:            done,
		Status:          st,
		Exit:            exit,
		TerminalNote:    note,
	}, true
}

// StartMonitor launches a generic line-delimited shell monitor or WebSocket
// monitor inside Registry, bounded by cfg.Timeout and ctx.
func StartMonitor(r *Registry, ctx context.Context, cfg MonitorConfig) (View, error) {
	hasCmd := strings.TrimSpace(cfg.Command) != ""
	hasWS := strings.TrimSpace(cfg.WSURL) != ""
	if hasCmd == hasWS {
		return View{}, errors.New("monitor requires exactly one of `command` or `ws`")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultMonitorTimeout
	}
	if hasWS {
		return startWSMonitor(r, ctx, cfg, timeout)
	}
	return startShellMonitor(r, ctx, cfg, timeout)
}

func startShellMonitor(r *Registry, ctx context.Context, cfg MonitorConfig, timeout time.Duration) (View, error) {
	mon, err := newMonitorState(cfg)
	if err != nil {
		return View{}, err
	}
	c := shellCommand(cfg.Command)
	c.Dir = cfg.Cwd
	setProcessGroup(c)

	stdoutPipe, err := c.StdoutPipe()
	if err != nil {
		mon.markKilled()
		return View{}, err
	}
	stderrPipe, err := c.StderrPipe()
	if err != nil {
		mon.markKilled()
		return View{}, err
	}

	started := time.Now()
	deadline := started.Add(timeout)
	if err := c.Start(); err != nil {
		mon.markKilled()
		return View{}, err
	}

	watchCtx, cancel := context.WithCancel(ctx)
	tailRing := &ring{cap: ringCap}
	errRing := &ring{cap: 8 * 1024}

	r.mu.Lock()
	r.next++
	desc := strings.TrimSpace(cfg.Description)
	if desc == "" {
		desc = cfg.Command
	}
	j := &job{
		id:       r.next,
		kind:     KindMonitor,
		command:  cfg.Command,
		desc:     desc,
		cwd:      cfg.Cwd,
		started:  started,
		deadline: deadline,
		status:   Running,
		cmd:      c,
		cancelFn: cancel,
		out:      tailRing,
		mon:      mon,
	}
	r.jobs[j.id] = j
	hook := r.monitorHook
	v := view(j)
	r.mu.Unlock()
	if hook != nil {
		end := hook(j.id)
		mon.mu.Lock()
		mon.leaseEnd = end
		killed := mon.killed
		mon.mu.Unlock()
		if killed {
			mon.releaseLease()
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	floodCh := make(chan struct{}, 1)

	// Stdout reader: persists raw stream and scans line-delimited events.
	go func() {
		defer ioWG.Done()
		scanMonitorLines(stdoutPipe, tailRing, mon, floodCh)
	}()
	// Stderr reader: captured to ring + persistent log without emitting stdout events.
	go func() {
		defer ioWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := stderrPipe.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				_, _ = errRing.Write(chunk)
				_, _ = tailRing.Write(chunk)
				if !mon.writeRaw(chunk) {
					select {
					case floodCh <- struct{}{}:
					default:
					}
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	done := make(chan error, 1)
	go func() {
		ioWG.Wait()
		done <- c.Wait()
	}()

	go func() {
		defer cancel()
		timer := time.NewTimer(timeout)
		defer timer.Stop()

		select {
		case werr := <-done:
			werr = waitErr(werr)
			r.mu.Lock()
			if j.status == Killed {
				r.mu.Unlock()
				return
			}
			st := Exited
			code := 0
			note := ""
			if werr != nil {
				st = Failed
				code = exitCode(c)
				if et := strings.TrimSpace(errRing.String()); et != "" {
					note = et
				}
			}
			j.status = st
			j.exit = code
			j.ended = time.Now()
			r.mu.Unlock()
			mon.finish(st, code, note)

		case <-floodCh:
			killGroup(c)
			<-done
			r.mu.Lock()
			if j.status == Killed {
				r.mu.Unlock()
				return
			}
			j.status = TimedOut
			j.exit = -1
			j.ended = time.Now()
			r.mu.Unlock()
			mon.finish(TimedOut, -1, fmt.Sprintf("monitor stopped after exceeding %d MiB raw output ceiling", mon.maxRawBytes>>20))

		case <-timer.C:
			killGroup(c)
			<-done
			r.mu.Lock()
			if j.status == Killed {
				r.mu.Unlock()
				return
			}
			j.status = TimedOut
			j.exit = -1
			j.ended = time.Now()
			r.mu.Unlock()
			mon.finish(TimedOut, -1, fmt.Sprintf("monitor reached its %s deadline and was stopped — start a new monitor if watching is still needed", timeout.Round(time.Second)))

		case <-watchCtx.Done():
			killGroup(c)
			<-done
			r.mu.Lock()
			j.status = Killed
			j.ended = time.Now()
			r.mu.Unlock()
			mon.markKilled()
		}
	}()

	return v, nil
}

func scanMonitorLines(rc io.Reader, tailRing *ring, mon *monitorState, floodCh chan<- struct{}) {
	buf := make([]byte, 4096)
	var lineBuf bytes.Buffer
	truncatedLine := false

	emitLine := func() {
		if lineBuf.Len() == 0 && !truncatedLine {
			return
		}
		s := lineBuf.String()
		if truncatedLine {
			s += " …[line exceeded 64KiB]"
		}
		lineBuf.Reset()
		truncatedLine = false
		mon.pushEvent(s, time.Now())
	}

	for {
		n, err := rc.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = tailRing.Write(chunk)
			if !mon.writeRaw(chunk) {
				select {
				case floodCh <- struct{}{}:
				default:
				}
				return
			}
			rem := chunk
			for len(rem) > 0 {
				nl := bytes.IndexByte(rem, '\n')
				if nl < 0 {
					if !truncatedLine {
						space := maxMonitorLineBytes - lineBuf.Len()
						if len(rem) <= space {
							lineBuf.Write(rem)
						} else {
							if space > 0 {
								lineBuf.Write(rem[:space])
							}
							truncatedLine = true
						}
					}
					break
				}
				part := rem[:nl]
				if !truncatedLine {
					space := maxMonitorLineBytes - lineBuf.Len()
					if len(part) <= space {
						lineBuf.Write(part)
					} else {
						if space > 0 {
							lineBuf.Write(part[:space])
						}
						truncatedLine = true
					}
				}
				emitLine()
				rem = rem[nl+1:]
			}
		}
		if err != nil {
			emitLine()
			return
		}
	}
}

func startWSMonitor(r *Registry, ctx context.Context, cfg MonitorConfig, timeout time.Duration) (View, error) {
	u, dialAddr, _, err := validateAndResolveWSURL(ctx, cfg.WSURL, cfg.WSProtocols, cfg.AllowPrivateWS)
	if err != nil {
		return View{}, err
	}
	mon, err := newMonitorState(cfg)
	if err != nil {
		return View{}, err
	}

	watchCtx, cancel := context.WithCancel(ctx)
	dialCtx, dialCancel := context.WithTimeout(watchCtx, 15*time.Second)
	defer dialCancel()

	originScheme := "http"
	if u.Scheme == "wss" {
		originScheme = "https"
	}
	wsCfg, err := websocket.NewConfig(u.String(), originScheme+"://"+u.Host)
	if err != nil {
		cancel()
		mon.markKilled()
		return View{}, fmt.Errorf("websocket config failed: %w", err)
	}
	wsCfg.Protocol = cfg.WSProtocols

	var nd net.Dialer
	rawConn, err := nd.DialContext(dialCtx, "tcp", dialAddr) // pin verified IP to defeat DNS rebinding
	if err != nil {
		cancel()
		mon.markKilled()
		return View{}, fmt.Errorf("websocket dial failed: %w", err)
	}
	netConn := rawConn
	if u.Scheme == "wss" {
		tlsConn := tls.Client(rawConn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			cancel()
			mon.markKilled()
			return View{}, fmt.Errorf("websocket tls handshake failed: %w", err)
		}
		netConn = tlsConn
	}
	conn, err := websocket.NewClient(wsCfg, netConn)
	if err != nil {
		_ = netConn.Close()
		cancel()
		mon.markKilled()
		return View{}, fmt.Errorf("websocket connect failed: %w", err)
	}
	conn.MaxPayloadBytes = maxWSMessageBytes

	started := time.Now()
	deadline := started.Add(timeout)
	tailRing := &ring{cap: ringCap}
	desc := strings.TrimSpace(cfg.Description)
	if desc == "" {
		desc = u.String()
	}

	r.mu.Lock()
	r.next++
	j := &job{
		id:       r.next,
		kind:     KindMonitor,
		command:  u.String(),
		desc:     desc,
		started:  started,
		deadline: deadline,
		status:   Running,
		cancelFn: cancel,
		out:      tailRing,
		mon:      mon,
	}
	r.jobs[j.id] = j
	hook := r.monitorHook
	v := view(j)
	r.mu.Unlock()
	if hook != nil {
		end := hook(j.id)
		mon.mu.Lock()
		mon.leaseEnd = end
		killed := mon.killed
		mon.mu.Unlock()
		if killed {
			mon.releaseLease()
		}
	}

	go func() {
		defer cancel()
		timer := time.NewTimer(timeout)
		defer timer.Stop()

		closedCh := make(chan struct{})
		defer close(closedCh)
		go func() {
			select {
			case <-watchCtx.Done():
				_ = conn.Close()
			case <-timer.C:
				_ = conn.Close()
			case <-closedCh:
			}
		}()

		for {
			var frame wsRawFrame
			rerr := wsFrameCodec.Receive(conn, &frame)
			if rerr != nil {
				_ = conn.Close()
				r.mu.Lock()
				if j.status == Killed {
					r.mu.Unlock()
					return
				}
				if watchCtx.Err() != nil {
					j.status = Killed
					j.ended = time.Now()
					r.mu.Unlock()
					mon.markKilled()
					return
				}
				if time.Now().After(deadline.Add(-50 * time.Millisecond)) {
					j.status = TimedOut
					j.exit = -1
					j.ended = time.Now()
					r.mu.Unlock()
					mon.finish(TimedOut, -1, fmt.Sprintf("websocket monitor reached its %s deadline and was stopped", timeout.Round(time.Second)))
					return
				}
				st := Exited
				code := 0
				note := "websocket closed"
				if errors.Is(rerr, websocket.ErrFrameTooLarge) {
					st = Failed
					code = -1
					note = "websocket message exceeded 1 MiB limit — watch stopped"
				} else if !errors.Is(rerr, io.EOF) {
					st = Failed
					code = -1
					note = "websocket error: " + rerr.Error()
				}
				j.status = st
				j.exit = code
				j.ended = time.Now()
				r.mu.Unlock()
				mon.finish(st, code, note)
				return
			}

			var evLine string
			if frame.payloadType == websocket.BinaryFrame {
				evLine = fmt.Sprintf("[binary frame, %d bytes]", len(frame.data))
			} else {
				evLine = strings.ReplaceAll(strings.TrimSpace(string(frame.data)), "\n", " ⏎ ")
			}
			raw := []byte(evLine + "\n")
			_, _ = tailRing.Write(raw)
			if !mon.writeRaw(raw) {
				_ = conn.Close()
				r.mu.Lock()
				j.status = TimedOut
				j.exit = -1
				j.ended = time.Now()
				r.mu.Unlock()
				mon.finish(TimedOut, -1, "websocket monitor exceeded raw output ceiling")
				return
			}
			mon.pushEvent(evLine, time.Now())
		}
	}()

	return v, nil
}

type wsRawFrame struct {
	payloadType byte
	data        []byte
}

var wsFrameCodec = websocket.Codec{
	Marshal: func(v any) ([]byte, byte, error) {
		f := v.(wsRawFrame)
		return f.data, f.payloadType, nil
	},
	Unmarshal: func(data []byte, payloadType byte, v any) error {
		f := v.(*wsRawFrame)
		f.payloadType = payloadType
		f.data = append([]byte(nil), data...)
		return nil
	},
}

func validateAndResolveWSURL(ctx context.Context, raw string, protocols []string, allowPrivate bool) (*url.URL, string, string, error) {
	if raw == "" {
		return nil, "", "", errors.New("empty websocket url")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] > 0x7e || unicode.IsSpace(rune(raw[i])) {
			return nil, "", "", errors.New("websocket url must contain printable ASCII characters with no whitespace")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid websocket url: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, "", "", fmt.Errorf("websocket url scheme must be ws:// or wss:// (got %q)", u.Scheme)
	}
	if u.User != nil {
		return nil, "", "", errors.New("websocket url must not contain embedded credentials")
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", "", errors.New("websocket url missing host")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}

	seenProto := map[string]bool{}
	for _, p := range protocols {
		if p == "" || !isValidToken(p) {
			return nil, "", "", fmt.Errorf("invalid websocket subprotocol token %q", p)
		}
		if seenProto[p] {
			return nil, "", "", fmt.Errorf("duplicate websocket subprotocol %q", p)
		}
		seenProto[p] = true
	}

	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(rctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, "", "", fmt.Errorf("could not resolve websocket host %q: %v", host, err)
	}
	var chosen netip.Addr
	for _, ia := range addrs {
		addr, ok := netip.AddrFromSlice(ia.IP)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if !allowPrivate && isDeniedMonitorAddr(addr) {
			return nil, "", "", fmt.Errorf("websocket address %s (%s) is private, loopback, link-local, or cloud-metadata and is denied", host, addr)
		}
		if !chosen.IsValid() {
			chosen = addr
		}
	}
	if !chosen.IsValid() {
		return nil, "", "", fmt.Errorf("no usable IP address resolved for %q", host)
	}
	return u, net.JoinHostPort(chosen.String(), port), u.Host, nil
}

func isDeniedMonitorAddr(a netip.Addr) bool {
	return a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified()
}

func isValidToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || strings.ContainsRune(`()<>@,;:\"/[]?={}`, rune(c)) {
			return false
		}
	}
	return true
}

// ListMonitors returns snapshots of all monitors in the registry (running first, then newest).
func (r *Registry) ListMonitors() []View {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []View
	for _, j := range r.jobs {
		if j.kind == KindMonitor {
			out = append(out, view(j))
		}
	}
	sortViews(out)
	return out
}

// RunningMonitors returns the count of active monitors (for the footer "N monitors").
func (r *Registry) RunningMonitors() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, j := range r.jobs {
		if j.kind == KindMonitor && j.status == Running {
			n++
		}
	}
	return n
}

// GetMonitor returns a snapshot of monitor id.
func (r *Registry) GetMonitor(id int) (View, bool) {
	if r == nil {
		return View{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok || j.kind != KindMonitor {
		return View{}, false
	}
	return view(j), true
}

// HasPendingMonitorBatches reports whether any monitor has unread events or an
// undrained terminal transition awaiting delivery.
func (r *Registry) HasPendingMonitorBatches() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	var mons []*monitorState
	for _, j := range r.jobs {
		if j.kind == KindMonitor && j.mon != nil {
			mons = append(mons, j.mon)
		}
	}
	r.mu.Unlock()
	for _, m := range mons {
		m.mu.Lock()
		ready := !m.killed && (len(m.pending) > 0 || (m.terminalReady && !m.terminalSent))
		m.mu.Unlock()
		if ready {
			return true
		}
	}
	return false
}

// DrainMonitorBatches drains unread event batches and terminal notices across all
// monitors in deterministic ID order. Each emitted event and terminal transition
// is returned at most once.
func (r *Registry) DrainMonitorBatches() []MonitorBatch {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	var mons []*job
	for _, j := range r.jobs {
		if j.kind == KindMonitor && j.mon != nil {
			mons = append(mons, j)
		}
	}
	r.mu.Unlock()

	// Sort ascending by ID for deterministic FIFO monitor ordering.
	for i := 1; i < len(mons); i++ {
		for k := i; k > 0 && mons[k].id < mons[k-1].id; k-- {
			mons[k], mons[k-1] = mons[k-1], mons[k]
		}
	}

	var out []MonitorBatch
	for _, j := range mons {
		if batch, ok := j.mon.drain(j); ok {
			if batch.Done {
				j.mon.releaseLease()
			}
			out = append(out, batch)
		}
	}
	return out
}
