package eybondrelay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config configures a Relay instance.
type Config struct {
	ListenAddr        string            // TCP listener for DNAT'd dongle dials (default ":5025")
	APIAddr           string            // HTTP control API listener (default ":5026")
	LogDir            string            // Directory for <name>.jsonl + heartbeat ("" disables disk files)
	DongleNames       map[string]string // Dongle source IPv4 -> logical name (e.g. "192.168.110.4" -> "I1")
	BindUpstreamSrc   string            // Optional local source IPv4 for upstream cloud dials
	CloudFallback     string            // Fallback host:port when SO_ORIGINAL_DST is unavailable
	RefusePrefixes    []string          // Destination IPv4 prefixes refused to prevent DNAT loops
	FrameLog          bool              // Log every raw Eybond frame to stdout/JSONL
	FrameLogDays      int               // Rotate <name>.jsonl daily and delete archives older than N days (0 = single ever-growing file)
	InjectTimeout     time.Duration     // Timeout waiting for injected read/write reply (default 8s)
	HeartbeatInterval time.Duration     // Heartbeat file write period (default 30s)
	DialTimeout       time.Duration     // Upstream cloud TCP dial timeout (default 10s)

	// Optional test hook overriding SO_ORIGINAL_DST lookup.
	OrigDstFn func(net.Conn) (string, int, error)
	// Optional stdout writer for Logger (defaults to os.Stdout).
	Stdout io.Writer
}

// DefaultConfig returns defaults matching tproxy_relay.py v5.1.
func DefaultConfig() Config {
	return Config{
		ListenAddr:        ":5025",
		APIAddr:           ":5026",
		LogDir:            "",
		DongleNames:       map[string]string{},
		CloudFallback:     "8.218.126.236:502",
		RefusePrefixes:    []string{"192.168.110.", "127."},
		FrameLog:          true,
		FrameLogDays:      7,
		InjectTimeout:     8 * time.Second,
		HeartbeatInterval: 30 * time.Second,
		DialTimeout:       10 * time.Second,
	}
}

// RegBlock is one cached passive register read response in GET /registers/<name>.
type RegBlock struct {
	TS   string `json:"ts"`
	Regs []int  `json:"regs"`
}

// SessionStatus is one entry in GET /status.
type SessionStatus struct {
	Alive         bool     `json:"alive"`
	BornAgeS      int64    `json:"born_age_s"`
	Frames        int64    `json:"frames"`
	LastFrameAgeS *float64 `json:"last_frame_age_s"`
	LastCloudTxn  *string  `json:"last_cloud_txn"`
}

// StatusResponse is the JSON payload returned by GET /status.
type StatusResponse struct {
	Sessions map[string]SessionStatus `json:"sessions"`
	Pending  int                      `json:"pending"`
}

type injectResult struct {
	txn    uint16
	typ    uint16
	rsp    *ReadRsp
	info   string
	raw    string
	closed bool
}

// Session holds the two TCP legs and framing state for one connected dongle.
type Session struct {
	name     string
	client   net.Conn
	upstream net.Conn
	born     time.Time

	clientWriteMu sync.Mutex
	upWriteMu     sync.Mutex

	mu            sync.Mutex
	alive         bool
	frames        int64
	lastFrame     time.Time
	hasLastC2D    bool
	lastC2DTxn    uint16
	hasLastInject bool
	lastInjectTxn uint16
	pending       map[uint16]chan injectResult
}

func newSession(name string, client, upstream net.Conn) *Session {
	return &Session{
		name:     name,
		client:   client,
		upstream: upstream,
		born:     time.Now(),
		alive:    true,
		pending:  map[uint16]chan injectResult{},
	}
}

func (s *Session) writeClient(b []byte) error {
	s.clientWriteMu.Lock()
	defer s.clientWriteMu.Unlock()
	_, err := s.client.Write(b)
	return err
}

func (s *Session) writeUpstream(b []byte) error {
	s.upWriteMu.Lock()
	defer s.upWriteMu.Unlock()
	_, err := s.upstream.Write(b)
	return err
}

// NextTxn picks the next valid transaction ID for an injected frame.
// Dongles enforce txn == prev_seen + 1 (mod 65536). Using a signed 16-bit
// delta fixes Python's max() wraparound bug across 0xFFFF -> 0x0000.
func NextTxn(hasC2D bool, lastC2D uint16, hasInject bool, lastInject uint16) uint16 {
	var base uint16 = 0x28f3
	switch {
	case hasC2D && hasInject:
		base = lastC2D
		if int16(lastInject-base) > 0 {
			base = lastInject
		}
	case hasC2D:
		base = lastC2D
	case hasInject:
		base = lastInject
	}
	return base + 1
}

func (s *Session) registerPending(txnOverride *uint16) (uint16, chan injectResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.alive {
		return 0, nil, false
	}
	var txn uint16
	if txnOverride != nil {
		txn = *txnOverride
	} else {
		txn = NextTxn(s.hasLastC2D, s.lastC2DTxn, s.hasLastInject, s.lastInjectTxn)
		s.lastInjectTxn = txn
		s.hasLastInject = true
	}
	ch := make(chan injectResult, 1)
	s.pending[txn] = ch
	return txn, ch, true
}

func (s *Session) popPending(txn uint16) (chan injectResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.pending[txn]
	if ok {
		delete(s.pending, txn)
	}
	return ch, ok
}

func (s *Session) clearPending(txn uint16, ch chan injectResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.pending[txn]; ok && cur == ch {
		delete(s.pending, txn)
	}
}

func (s *Session) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

func (s *Session) kill() {
	s.mu.Lock()
	s.alive = false
	for txn, ch := range s.pending {
		delete(s.pending, txn)
		select {
		case ch <- injectResult{txn: txn, closed: true}:
		default:
		}
	}
	s.mu.Unlock()
	_ = s.client.Close()
	_ = s.upstream.Close()
}

func (s *Session) statusSnapshot(now time.Time) SessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := SessionStatus{
		Alive:    s.alive,
		BornAgeS: int64(math.Round(now.Sub(s.born).Seconds())),
		Frames:   s.frames,
	}
	if !s.lastFrame.IsZero() {
		age := math.Round(now.Sub(s.lastFrame).Seconds()*10) / 10
		st.LastFrameAgeS = &age
	}
	if s.hasLastC2D {
		h := fmt.Sprintf("%04x", s.lastC2DTxn)
		st.LastCloudTxn = &h
	}
	return st
}

// Relay manages dongle TCP sessions, cloud forwarding, register caching,
// and local injected Modbus reads/writes.
type Relay struct {
	cfg        Config
	log        *Logger
	origDstFn  func(net.Conn) (string, int, error)
	knownNames map[string]bool
	knownList  []string

	sessionsMu sync.Mutex
	sessions   map[string]*Session

	regMu    sync.Mutex
	regcache map[string]map[string]RegBlock
}

// New constructs a Relay from cfg.
func New(cfg Config) *Relay {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":5025"
	}
	if cfg.APIAddr == "" {
		cfg.APIAddr = ":5026"
	}
	if cfg.CloudFallback == "" {
		cfg.CloudFallback = "8.218.126.236:502"
	}
	if cfg.InjectTimeout <= 0 {
		cfg.InjectTimeout = 8 * time.Second
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 30 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if cfg.DongleNames == nil {
		cfg.DongleNames = map[string]string{}
	}
	origFn := cfg.OrigDstFn
	if origFn == nil {
		origFn = OriginalDst
	}
	knownNames := map[string]bool{}
	for _, n := range cfg.DongleNames {
		if n != "" {
			knownNames[n] = true
		}
	}
	knownList := make([]string, 0, len(knownNames))
	for n := range knownNames {
		knownList = append(knownList, n)
	}
	sort.Strings(knownList)
	return &Relay{
		cfg:        cfg,
		log:        NewLogger(cfg.LogDir, cfg.FrameLog, cfg.FrameLogDays, cfg.Stdout),
		origDstFn:  origFn,
		knownNames: knownNames,
		knownList:  knownList,
		sessions:   map[string]*Session{},
		regcache:   map[string]map[string]RegBlock{},
	}
}

// Logger returns the relay's structured logger.
func (r *Relay) Logger() *Logger { return r.log }

// KnownDongles returns the sorted list of configured logical dongle names.
func (r *Relay) KnownDongles() []string {
	out := make([]string, len(r.knownList))
	copy(out, r.knownList)
	return out
}

// IsKnownDongle reports whether name is a configured logical dongle name.
func (r *Relay) IsKnownDongle(name string) bool { return r.knownNames[name] }

// Close shuts down active sessions and log file handles.
func (r *Relay) Close() {
	r.sessionsMu.Lock()
	active := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		active = append(active, s)
	}
	r.sessions = map[string]*Session{}
	r.sessionsMu.Unlock()
	for _, s := range active {
		s.kill()
	}
	r.log.Close()
}

// ServeTCP accepts dongle connections on ln until ctx is canceled or ln is closed.
func (r *Relay) ServeTCP(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go r.HandleConn(conn)
	}
}

// RunHeartbeat periodically updates <LogDir>/heartbeat until ctx is canceled.
func (r *Relay) RunHeartbeat(ctx context.Context) {
	if r.cfg.LogDir == "" || r.cfg.HeartbeatInterval <= 0 {
		return
	}
	r.log.WriteHeartbeat()
	tk := time.NewTicker(r.cfg.HeartbeatInterval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			r.log.WriteHeartbeat()
		}
	}
}

func (r *Relay) isRefusedDst(ip string) bool {
	for _, pref := range r.cfg.RefusePrefixes {
		if pref != "" && strings.HasPrefix(ip, pref) {
			return true
		}
	}
	return false
}

func (r *Relay) registerSession(sess *Session) *Session {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	old := r.sessions[sess.name]
	r.sessions[sess.name] = sess
	return old
}

func (r *Relay) closeSession(sess *Session) {
	sess.kill()
	r.sessionsMu.Lock()
	if r.sessions[sess.name] == sess {
		delete(r.sessions, sess.name)
	}
	r.sessionsMu.Unlock()
}

func (r *Relay) getSession(name string) *Session {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	return r.sessions[name]
}

// HandleConn handles one accepted dongle TCP connection end-to-end.
func (r *Relay) HandleConn(client net.Conn) {
	peerIP := ""
	peerStr := ""
	if ra := client.RemoteAddr(); ra != nil {
		peerStr = ra.String()
		if host, _, err := net.SplitHostPort(peerStr); err == nil {
			peerIP = host
		}
	}
	name := peerIP
	if mapped, ok := r.cfg.DongleNames[peerIP]; ok && mapped != "" {
		name = mapped
	}

	origIP, origPort, err := r.origDstFn(client)
	var origAddr string
	if err != nil || origIP == "" || origIP == "0.0.0.0" {
		origAddr = r.cfg.CloudFallback
		if h, _, splitErr := net.SplitHostPort(origAddr); splitErr == nil {
			origIP = h
		}
		r.log.Event(name, "no_original_dst", map[string]any{"using_fallback": true})
	} else {
		origAddr = net.JoinHostPort(origIP, fmt.Sprintf("%d", origPort))
	}

	if r.isRefusedDst(origIP) {
		r.log.Event(name, "local_dst_refused", map[string]any{
			"peer":     peerStr,
			"orig_dst": origAddr,
		})
		_ = client.Close()
		return
	}

	r.log.Event(name, "accept", map[string]any{
		"peer":     peerStr,
		"orig_dst": origAddr,
	})

	dialer := &net.Dialer{Timeout: r.cfg.DialTimeout}
	if r.cfg.BindUpstreamSrc != "" {
		ip := net.ParseIP(r.cfg.BindUpstreamSrc)
		if ip == nil {
			r.log.Event(name, "upstream_fail", map[string]any{
				"dst": origAddr,
				"err": fmt.Sprintf("invalid bind_upstream_src %q", r.cfg.BindUpstreamSrc),
			})
			_ = client.Close()
			return
		}
		dialer.LocalAddr = &net.TCPAddr{IP: ip, Port: 0}
	}

	up, err := dialer.Dial("tcp4", origAddr)
	if err != nil {
		r.log.Event(name, "upstream_fail", map[string]any{
			"dst": origAddr,
			"err": err.Error(),
		})
		_ = client.Close()
		return
	}

	configureTCP(client)
	configureTCP(up)
	r.log.Event(name, "upstream_ok", nil)

	sess := newSession(name, client, up)
	if old := r.registerSession(sess); old != nil {
		old.mu.Lock()
		wasAlive := old.alive
		old.mu.Unlock()
		if wasAlive {
			r.log.Event(name, "superseded_session", nil)
			old.kill()
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.pumpD2C(sess)
	}()
	go func() {
		defer wg.Done()
		r.pumpC2D(sess)
	}()
	wg.Wait()
	r.closeSession(sess)
	r.log.Event(name, "closed", nil)
}

func configureTCP(c net.Conn) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetNoDelay(true)
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(30 * time.Second)
}

func shutdownWrite(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
}

func (r *Relay) pumpD2C(sess *Session) {
	var df Deframer
	buf := make([]byte, 65536)
	for {
		n, err := sess.client.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			now := time.Now()
			sess.mu.Lock()
			sess.frames++
			sess.lastFrame = now
			sess.mu.Unlock()

			for _, fr := range df.Feed(chunk) {
				rawFrame := packFrame(fr.Txn, fr.Type, fr.Payload)
				r.log.Event(sess.name, "frame", map[string]any{
					"dir":    "d2c",
					"length": len(rawFrame),
					"hex":    hex.EncodeToString(rawFrame),
				})
				if ch, ok := sess.popPending(fr.Txn); ok {
					rsp, info := DecodeReadRsp(fr.Payload)
					select {
					case ch <- injectResult{
						txn:  fr.Txn,
						typ:  fr.Type,
						rsp:  rsp,
						info: info,
						raw:  hex.EncodeToString(fr.Payload),
					}:
					default:
					}
					continue // intercept: cloud must not see it
				}
				r.updateRegCache(sess.name, fr.Payload)
				if werr := sess.writeUpstream(rawFrame); werr != nil {
					r.log.Event(sess.name, "err", map[string]any{"dir": "d2c", "err": werr.Error()})
					sess.kill()
					return
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				r.log.Event(sess.name, "fin", map[string]any{"dir": "d2c"})
				shutdownWrite(sess.upstream)
				return
			}
			r.log.Event(sess.name, "err", map[string]any{"dir": "d2c", "err": err.Error()})
			sess.kill()
			return
		}
	}
}

func (r *Relay) pumpC2D(sess *Session) {
	var df Deframer
	buf := make([]byte, 65536)
	for {
		n, err := sess.upstream.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			now := time.Now()
			sess.mu.Lock()
			sess.frames++
			sess.lastFrame = now
			sess.mu.Unlock()

			for _, fr := range df.Feed(chunk) {
				sess.mu.Lock()
				sess.lastC2DTxn = fr.Txn
				sess.hasLastC2D = true
				sess.mu.Unlock()
				rawFrame := packFrame(fr.Txn, fr.Type, fr.Payload)
				r.log.Event(sess.name, "frame", map[string]any{
					"dir":    "c2d",
					"length": len(rawFrame),
					"hex":    hex.EncodeToString(rawFrame),
				})
			}
			if werr := sess.writeClient(chunk); werr != nil {
				r.log.Event(sess.name, "err", map[string]any{"dir": "c2d", "err": werr.Error()})
				sess.kill()
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				r.log.Event(sess.name, "fin", map[string]any{"dir": "c2d"})
				shutdownWrite(sess.client)
				return
			}
			r.log.Event(sess.name, "err", map[string]any{"dir": "c2d", "err": err.Error()})
			sess.kill()
			return
		}
	}
}

func (r *Relay) updateRegCache(name string, payload []byte) {
	if len(payload) < 8 || payload[0] != 0xFF || payload[1] != 0x04 {
		return
	}
	body := payload[:len(payload)-2]
	if len(body) < 5 {
		return
	}
	bc := int(body[4])
	if bc == 0 || bc%2 != 0 || 5+bc > len(body) {
		return
	}
	data := body[5 : 5+bc]
	regs := make([]int, 0, bc/2)
	for i := 0; i < bc; i += 2 {
		regs = append(regs, int(binary.BigEndian.Uint16(data[i:i+2])))
	}
	key := fmt.Sprintf("%s_%d", hex.EncodeToString(body[2:4]), bc)
	r.regMu.Lock()
	c, ok := r.regcache[name]
	if !ok {
		c = map[string]RegBlock{}
		r.regcache[name] = c
	}
	c[key] = RegBlock{TS: time.Now().Format("15:04:05"), Regs: regs}
	r.regMu.Unlock()
}

// Status returns the GET /status snapshot.
func (r *Relay) Status() StatusResponse {
	now := time.Now()
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	out := StatusResponse{
		Sessions: make(map[string]SessionStatus, len(r.sessions)),
	}
	for name, s := range r.sessions {
		out.Sessions[name] = s.statusSnapshot(now)
		out.Pending += s.pendingCount()
	}
	return out
}

// Registers returns a copy of cached passive register blocks for name.
func (r *Relay) Registers(name string) map[string]RegBlock {
	r.regMu.Lock()
	defer r.regMu.Unlock()
	src := r.regcache[name]
	out := make(map[string]RegBlock, len(src))
	for k, v := range src {
		regsCopy := append([]int(nil), v.Regs...)
		out[k] = RegBlock{TS: v.TS, Regs: regsCopy}
	}
	return out
}

// DoLocalRead injects a Modbus read into name's live dongle socket and awaits
// the intercepted reply (up to Config.InjectTimeout).
func (r *Relay) DoLocalRead(name string, addr4 uint32, cnt int, txnOverride *uint16) map[string]any {
	sess := r.getSession(name)
	if sess == nil {
		return map[string]any{"error": fmt.Sprintf("no_active_session_for_%s", name)}
	}
	txn, ch, ok := sess.registerPending(txnOverride)
	if !ok {
		return map[string]any{"error": fmt.Sprintf("no_active_session_for_%s", name)}
	}

	effAddr, slave, rewrote := PrepareReadAddr(addr4)
	if rewrote {
		r.log.Event(name, "fn_rewrite_04_to_03", map[string]any{"reg": fmt.Sprintf("%04x", uint16(addr4))})
	}
	frame := BuildReadReq(txn, effAddr, cnt, slave)
	r.log.Event(name, "inject_read", map[string]any{
		"txn":   fmt.Sprintf("%04x", txn),
		"addr":  fmt.Sprintf("%08x", effAddr),
		"cnt":   cnt,
		"slave": fmt.Sprintf("%02x", slave),
	})

	if err := sess.writeClient(frame); err != nil {
		sess.clearPending(txn, ch)
		return map[string]any{"error": "send_failed", "detail": err.Error()}
	}

	timer := time.NewTimer(r.cfg.InjectTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if res.closed {
			return map[string]any{"error": "timeout", "txn": fmt.Sprintf("%04x", txn)}
		}
		out := map[string]any{
			"txn":  fmt.Sprintf("%04x", res.txn),
			"addr": fmt.Sprintf("%08x", effAddr),
			"cnt":  cnt,
			"type": fmt.Sprintf("%04x", res.typ),
		}
		if res.rsp != nil {
			if res.rsp.OddByte != nil {
				out["regs"] = []any{[]any{"byte", int(*res.rsp.OddByte)}}
				out["scaled"] = map[string]float64{}
			} else {
				regs := make([]int, len(res.rsp.Regs))
				for i, v := range res.rsp.Regs {
					regs[i] = int(v)
				}
				out["regs"] = regs
				out["scaled"] = ScaleRegs(effAddr, res.rsp.Regs)
			}
		} else {
			out["info"] = res.info
		}
		return out
	case <-timer.C:
		sess.clearPending(txn, ch)
		return map[string]any{"error": "timeout", "txn": fmt.Sprintf("%04x", txn)}
	}
}

// DoLocalWrite injects a Modbus fn06 write into name's live dongle socket and
// verifies that the intercepted reply echoes the payload verbatim.
func (r *Relay) DoLocalWrite(name string, addr4 uint32, value uint16) map[string]any {
	sess := r.getSession(name)
	if sess == nil {
		return map[string]any{"error": fmt.Sprintf("no_active_session_for_%s", name)}
	}
	txn, ch, ok := sess.registerPending(nil)
	if !ok {
		return map[string]any{"error": fmt.Sprintf("no_active_session_for_%s", name)}
	}

	frame := BuildWriteReq(txn, addr4, value)
	expected := hex.EncodeToString(frame[6:])
	r.log.Event(name, "inject_write", map[string]any{
		"txn":   fmt.Sprintf("%04x", txn),
		"addr":  fmt.Sprintf("%08x", addr4),
		"value": fmt.Sprintf("%04x", value),
	})

	if err := sess.writeClient(frame); err != nil {
		sess.clearPending(txn, ch)
		return map[string]any{"error": "send_failed", "detail": err.Error()}
	}

	timer := time.NewTimer(r.cfg.InjectTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if res.closed {
			return map[string]any{
				"error": "timeout",
				"txn":   fmt.Sprintf("%04x", txn),
				"hint":  "dongle did not ack; value NOT written (probably)",
			}
		}
		return map[string]any{
			"txn":     fmt.Sprintf("%04x", res.txn),
			"addr":    fmt.Sprintf("%08x", addr4),
			"value":   fmt.Sprintf("%04x", value),
			"applied": res.raw == expected,
			"echo":    res.raw,
			"note":    "verify with POST /read before trusting",
		}
	case <-timer.C:
		sess.clearPending(txn, ch)
		return map[string]any{
			"error": "timeout",
			"txn":   fmt.Sprintf("%04x", txn),
			"hint":  "dongle did not ack; value NOT written (probably)",
		}
	}
}
