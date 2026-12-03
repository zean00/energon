package eybondrelay

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/energon-solar/energon/drivers/zamdon"
	"github.com/energon-solar/energon/pkg/driver"
)

// makeRegReply builds a valid Eybond fn04/fn03 register reply frame.
func makeRegReply(txn uint16, outerSlave, innerFn byte, regs []uint16) []byte {
	bc := byte(len(regs) * 2)
	body := make([]byte, 0, 5+int(bc)+2)
	body = append(body, outerSlave, 0x04, 0x01, innerFn, bc)
	for _, r := range regs {
		body = append(body, byte(r>>8), byte(r))
	}
	crc := ModbusCRC(body[2:])
	body = append(body, byte(crc), byte(crc>>8))
	return packFrame(txn, TypeData, body)
}

func TestRelayE2EPassthroughInterceptionWriteAndZamdonDriver(t *testing.T) {
	// 1. Start fake cloud TCP server that records everything it receives from the relay.
	cloudLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer cloudLn.Close()
	cloudAddr := cloudLn.Addr().(*net.TCPAddr)

	var (
		cloudMu       sync.Mutex
		cloudReceived []Frame
		cloudConnCh   = make(chan net.Conn, 4)
	)
	go func() {
		for {
			c, err := cloudLn.Accept()
			if err != nil {
				return
			}
			cloudConnCh <- c
			go func(conn net.Conn) {
				defer conn.Close()
				var df Deframer
				buf := make([]byte, 4096)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						for _, f := range df.Feed(buf[:n]) {
							cloudMu.Lock()
							cloudReceived = append(cloudReceived, f)
							cloudMu.Unlock()
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()

	// 2. Start Relay on an ephemeral TCP port + httptest API server.
	logDir := t.TempDir()
	var stdoutBuf bytes.Buffer
	relay := New(Config{
		LogDir:         logDir,
		DongleNames:    map[string]string{"127.0.0.1": "I1", "10.0.0.2": "I2"},
		CloudFallback:  cloudAddr.String(),
		RefusePrefixes: nil, // allow loopback fake cloud in test
		FrameLog:       true,
		InjectTimeout:  2 * time.Second,
		Stdout:         &stdoutBuf,
		OrigDstFn: func(net.Conn) (string, int, error) {
			return cloudAddr.IP.String(), cloudAddr.Port, nil
		},
	})
	defer relay.Close()

	relayLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = relay.ServeTCP(ctx, relayLn) }()

	apiSrv := httptest.NewServer(relay.Handler())
	defer apiSrv.Close()

	// 3. Connect fake dongle to relay.
	dongle, err := net.Dial("tcp4", relayLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer dongle.Close()

	// Wait for cloud to accept upstream leg.
	var cloudSide net.Conn
	select {
	case cloudSide = <-cloudConnCh:
	case <-time.After(2 * time.Second):
		t.Fatal("fake cloud did not receive upstream connection")
	}

	// Prepare realistic 22-word telemetry (0x3000) & 32-word settings (0x4000).
	teleRegs := make([]uint16, 22)
	teleRegs[0] = 2250  // 225.0 V AC-in
	teleRegs[1] = 2200  // 220.0 V AC-out
	teleRegs[5] = 650   // 650 W load
	teleRegs[10] = 2    // battery discharging (GridFeed=false)
	teleRegs[13] = 84   // 84% SoC
	teleRegs[14] = 528  // 52.8 V batt
	teleRegs[16] = 100  // 10.0 A
	teleRegs[18] = 2500 // 250.0 V PV
	teleRegs[19] = 1234 // lifetime kWh

	setRegs := make([]uint16, 32)
	setRegs[0] = 0x0103  // work_mode = battery, battery_type = 1
	setRegs[24] = 2      // charge_gear = C2
	setRegs[30] = 0x5F14 // charge_cut=95, discharge_cut=20
	setRegs[31] = 0x5523 // back_gate=85, away_gate=35

	// Fake dongle goroutine: enforces strictly monotonic txn (or responds to known frames).
	var (
		dongleMu   sync.Mutex
		seenInject []Frame
	)
	go func() {
		var df Deframer
		buf := make([]byte, 4096)
		for {
			n, err := dongle.Read(buf)
			if n > 0 {
				for _, f := range df.Feed(buf[:n]) {
					if f.Type == TypeData && len(f.Payload) == 10 && f.Payload[1] == 0x04 {
						innerFn := f.Payload[3]
						reg := binary.BigEndian.Uint16(f.Payload[4:6])
						switch {
						case innerFn == 0x04 && reg == 0x3000:
							_, _ = dongle.Write(makeRegReply(f.Txn, f.Payload[0], 0x04, teleRegs))
						case innerFn == 0x03 && reg == 0x4000:
							dongleMu.Lock()
							seenInject = append(seenInject, f)
							dongleMu.Unlock()
							_, _ = dongle.Write(makeRegReply(f.Txn, 0x01, 0x03, setRegs))
						case innerFn == 0x06:
							dongleMu.Lock()
							seenInject = append(seenInject, f)
							dongleMu.Unlock()
							// Echo payload verbatim on fn06 write
							_, _ = dongle.Write(packFrame(f.Txn, TypeData, f.Payload))
						}
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// 4. Passthrough test: cloud sends txn 0x5100 read for 0x3000 -> dongle replies -> cloud gets it + regcache populated.
	cloudReq := BuildReadReq(0x5100, 0x01043000, 22, 0xFF)
	if _, err := cloudSide.Write(cloudReq); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cloudMu.Lock()
		n := len(cloudReceived)
		cloudMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cloudMu.Lock()
	if len(cloudReceived) != 1 || cloudReceived[0].Txn != 0x5100 {
		cloudMu.Unlock()
		t.Fatalf("expected 1 passthrough frame txn=5100 at cloud, got %+v", cloudReceived)
	}
	cloudMu.Unlock()

	// Verify GET /status & GET /registers/I1.
	stResp := getJSON(t, apiSrv.URL+"/status", http.StatusOK)
	sessionsMap := stResp["sessions"].(map[string]any)
	i1St := sessionsMap["I1"].(map[string]any)
	if i1St["alive"] != true || i1St["last_cloud_txn"] != "5100" {
		t.Fatalf("unexpected /status for I1: %+v", i1St)
	}
	regResp := getJSON(t, apiSrv.URL+"/registers/I1", http.StatusOK)
	if _, ok := regResp["0104_44"]; !ok {
		t.Fatalf("expected cached 0104_44 block in /registers/I1, got %+v", regResp)
	}

	// 5. Injected read with fn04->03 rewrite on 0x4000: must succeed AND cloud must NOT see reply.
	readSet := postJSON(t, apiSrv.URL+"/read/I1/01044000/32", http.StatusOK)
	if readSet["txn"] != "5101" || readSet["addr"] != "01034000" {
		t.Fatalf("expected txn=5101 addr=01034000, got %+v", readSet)
	}
	regsAny, ok := readSet["regs"].([]any)
	if !ok || len(regsAny) != 32 {
		t.Fatalf("expected 32 settings regs, got %+v", readSet)
	}
	dongleMu.Lock()
	if len(seenInject) == 0 || seenInject[0].Payload[0] != 0x01 || seenInject[0].Payload[3] != 0x03 {
		dongleMu.Unlock()
		t.Fatalf("expected addressed slave=01 inner fn=03 rewrite on wire, got %+v", seenInject)
	}
	dongleMu.Unlock()

	// 6. Injected write with go=yes guard check + echo applied=true.
	guardErr := postJSON(t, apiSrv.URL+"/write/I1/01064000/0101", http.StatusBadRequest)
	if guardErr["error"] != "write_requires_go_yes" {
		t.Fatalf("expected write_requires_go_yes, got %+v", guardErr)
	}
	writeRes := postJSON(t, apiSrv.URL+"/write/I1/01064000/0101?go=yes", http.StatusOK)
	if writeRes["applied"] != true || writeRes["txn"] != "5102" {
		t.Fatalf("expected applied=true txn=5102, got %+v", writeRes)
	}

	// Give cloud pump a moment to prove intercepted frames never leaked upstream.
	time.Sleep(50 * time.Millisecond)
	cloudMu.Lock()
	if len(cloudReceived) != 1 {
		cloudMu.Unlock()
		t.Fatalf("intercepted replies leaked to cloud! cloudReceived=%d", len(cloudReceived))
	}
	cloudMu.Unlock()

	// 7. Drive the REAL drivers/zamdon driver against this live Go relay!
	zdrv, err := zamdon.New(driver.InverterMeta{
		ID:     "I1",
		Name:   "Test Zamdon",
		Config: json.RawMessage(`{"relay_url":"` + apiSrv.URL + `","device_id":"I1","retry_delay_s":1}`),
	})
	if err != nil {
		t.Fatalf("zamdon.New: %v", err)
	}
	tel, err := zdrv.ReadTelemetry(context.Background())
	if err != nil {
		t.Fatalf("zamdon ReadTelemetry via Go relay failed: %v", err)
	}
	if tel.ACInV != 225.0 || tel.LoadW != 650 || tel.SoC != 84 {
		t.Fatalf("unexpected zamdon telemetry: %+v", tel)
	}
	snap, err := zdrv.ReadSettings(context.Background())
	if err != nil {
		t.Fatalf("zamdon ReadSettings via Go relay failed: %v", err)
	}
	if snap.Mode != "battery" || *snap.ChargeCut != 95 || *snap.ChargeGear != 2 {
		t.Fatalf("unexpected zamdon settings: %+v", snap)
	}

	// 8. Verify JSONL log file + heartbeat written.
	relay.Logger().WriteHeartbeat()
	if _, err := os.Stat(filepath.Join(logDir, "I1.jsonl")); err != nil {
		t.Fatalf("expected I1.jsonl: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "heartbeat")); err != nil {
		t.Fatalf("expected heartbeat file: %v", err)
	}
}

func TestRelayAPIErrorParityAndSupersedeAndAntiLoop(t *testing.T) {
	relay := New(Config{
		DongleNames:    map[string]string{"192.168.110.4": "I1", "192.168.110.7": "I2"},
		RefusePrefixes: []string{"192.168.110.", "127."},
		FrameLog:       false,
		InjectTimeout:  150 * time.Millisecond,
		Stdout:         io.Discard,
	})
	defer relay.Close()
	apiSrv := httptest.NewServer(relay.Handler())
	defer apiSrv.Close()

	// HTTP API validation & error string parity checks
	checks := []struct {
		method string
		path   string
		code   int
		errStr string
	}{
		{"GET", "/nope", 404, "unknown_path"},
		{"POST", "/nope", 404, "unknown_path"},
		{"POST", "/read/I1/01043000/22?txn=zzzz", 400, "bad_txn_param"},
		{"POST", "/read/I1/nothex/22", 400, "bad_addr_or_cnt"},
		{"POST", "/read/NOPE/01043000/22", 400, "unknown_dongle"},
		{"POST", "/read/I1/01043000/0", 400, "cnt_out_of_range_1_100"},
		{"POST", "/read/I1/01043000/101", 400, "cnt_out_of_range_1_100"},
		{"POST", "/read/I2/01043000/22", 200, "no_active_session_for_I2"},
		{"POST", "/write/I1/01064000/0101", 400, "write_requires_go_yes"},
		{"POST", "/write/I1/nothex/0101?go=yes", 400, "bad_addr_or_value"},
		{"POST", "/write/NOPE/01064000/0101?go=yes", 400, "unknown_dongle"},
		{"POST", "/write/I1/01064000/10000?go=yes", 400, "value_out_of_range_0_ffff"},
		{"POST", "/write/I2/01064000/0101?go=yes", 200, "no_active_session_for_I2"},
	}
	for _, tc := range checks {
		var res map[string]any
		if tc.method == "GET" {
			res = getJSON(t, apiSrv.URL+tc.path, tc.code)
		} else {
			res = postJSON(t, apiSrv.URL+tc.path, tc.code)
		}
		if res["error"] != tc.errStr {
			t.Fatalf("%s %s: got error=%v want %q (full=%+v)", tc.method, tc.path, res["error"], tc.errStr, res)
		}
	}

	// Anti-loop refusal: origDst returns 127.0.0.1 -> connection immediately closed
	var logBuf syncBuf
	loopRelay := New(Config{
		DongleNames:    map[string]string{"127.0.0.1": "I1"},
		RefusePrefixes: []string{"127."},
		Stdout:         &logBuf,
		OrigDstFn:      func(net.Conn) (string, int, error) { return "127.0.0.1", 5025, nil },
	})
	defer loopRelay.Close()
	c1, c2 := net.Pipe()
	done := make(chan struct{})
	go func() {
		loopRelay.HandleConn(c1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("anti-loop did not close connection")
	}
	_ = c2.Close()
	if !strings.Contains(logBuf.String(), "local_dst_refused") {
		t.Fatalf("expected local_dst_refused in log, got %q", logBuf.String())
	}

	// Session supersede + timeout when silent dongle never replies
	cloudLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer cloudLn.Close()
	go func() {
		for {
			c, err := cloudLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				_, _ = io.Copy(io.Discard, conn)
				_ = conn.Close()
			}(c)
		}
	}()
	cloudAddr := cloudLn.Addr().(*net.TCPAddr)
	var supLog syncBuf
	supRelay := New(Config{
		DongleNames:    map[string]string{"127.0.0.1": "I1"},
		RefusePrefixes: nil,
		InjectTimeout:  120 * time.Millisecond,
		Stdout:         &supLog,
		OrigDstFn:      func(net.Conn) (string, int, error) { return cloudAddr.IP.String(), cloudAddr.Port, nil },
	})
	defer supRelay.Close()
	rLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = supRelay.ServeTCP(ctx, rLn) }()

	d1, err := net.Dial("tcp4", rLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer d1.Close()
	waitForSession(t, supRelay, "I1")

	// Second connection supersedes first
	d2, err := net.Dial("tcp4", rLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(supLog.String(), "superseded_session") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(supLog.String(), "superseded_session") {
		t.Fatalf("expected superseded_session event, log=%q", supLog.String())
	}

	// Silent d2 triggers clean timeout on DoLocalRead
	res := supRelay.DoLocalRead("I1", 0x01043000, 22, nil)
	if res["error"] != "timeout" {
		t.Fatalf("expected timeout from silent dongle, got %+v", res)
	}
}

// syncBuf is a goroutine-safe bytes.Buffer for capturing concurrent relay logs.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitForSession(t *testing.T, r *Relay, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := r.Status()
		if s, ok := st.Sessions[name]; ok && s.Alive {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s never came alive", name)
}

func getJSON(t *testing.T, url string, wantCode int) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantCode {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s: status %d want %d (body=%s)", url, resp.StatusCode, wantCode, string(b))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode GET %s: %v", url, err)
	}
	return out
}

func postJSON(t *testing.T, url string, wantCode int) map[string]any {
	t.Helper()
	resp, err := http.Post(url, "", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantCode {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s: status %d want %d (body=%s)", url, resp.StatusCode, wantCode, string(b))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode POST %s: %v", url, err)
	}
	return out
}
