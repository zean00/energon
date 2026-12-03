package eybondrelay

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func TestBuildReadReqMatchesLiveWireVectors(t *testing.T) {
	cases := []struct {
		name  string
		txn   uint16
		addr4 uint32
		cnt   int
		slave byte
		want  string // captured live from I1.jsonl
	}{
		{"telemetry_3000_22", 0x517e, 0x01043000, 22, 0xFF, "517e0001000aff040104300000167ec4"},
		{"telemetry_3016_10", 0x517f, 0x01043016, 10, 0xFF, "517f0001000aff0401043016000a9ec9"},
		{"coil_5000_1", 0x5162, 0x01025000, 1, 0xFF, "51620001000aff04010250000001a8ca"},
		{"coil_5012_1", 0x5173, 0x01025012, 1, 0xFF, "51730001000aff0401025012000108cf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hex.EncodeToString(BuildReadReq(tc.txn, tc.addr4, tc.cnt, tc.slave))
			if got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestBuildWriteReq(t *testing.T) {
	// Write 0x0103 to reg 0x4000 via slave 0x01, fn 0x06
	frame := BuildWriteReq(0x42cd, 0x01064000, 0x0103)
	if len(frame) != 16 {
		t.Fatalf("expected 16-byte frame, got %d", len(frame))
	}
	// Outer header: txn=42cd, type=0001, len=000a
	if hex.EncodeToString(frame[:6]) != "42cd0001000a" {
		t.Fatalf("bad header: %x", frame[:6])
	}
	// Prefix mirrors addr4 slave byte (0x01) + outer fn 0x04
	if frame[6] != 0x01 || frame[7] != 0x04 {
		t.Fatalf("bad outer prefix: %x", frame[6:8])
	}
	// Verify CRC covers payload[2:-2] only (addr4 + value) in LE16
	crc := ModbusCRC(frame[8:14])
	if frame[14] != byte(crc) || frame[15] != byte(crc>>8) {
		t.Fatalf("crc mismatch: got %x want %02x%02x", frame[14:16], byte(crc), byte(crc>>8))
	}
}

func TestPrepareReadAddrRewriteAndSlave(t *testing.T) {
	// Settings page 0x4000..0x401F: slave=0x01, inner fn 04 -> 03
	eff, slave, rewrote := PrepareReadAddr(0x01044000)
	if eff != 0x01034000 || slave != 0x01 || !rewrote {
		t.Fatalf("0x01044000: got eff=%08x slave=%02x rewrote=%v", eff, slave, rewrote)
	}
	// Already inner fn 03 on settings page: slave=0x01, no rewrite
	eff, slave, rewrote = PrepareReadAddr(0x0103401F)
	if eff != 0x0103401F || slave != 0x01 || rewrote {
		t.Fatalf("0x0103401F: got eff=%08x slave=%02x rewrote=%v", eff, slave, rewrote)
	}
	// Telemetry page 0x3000: broadcast slave=0xFF, no rewrite
	eff, slave, rewrote = PrepareReadAddr(0x01043000)
	if eff != 0x01043000 || slave != 0xFF || rewrote {
		t.Fatalf("0x01043000: got eff=%08x slave=%02x rewrote=%v", eff, slave, rewrote)
	}
}

func TestDecodeReadRspAndScaleRegs(t *testing.T) {
	// Live telemetry reply from I1.jsonl line 64 (minus 6-byte outer frame header)
	teleFrame := mustHex(t, "517e00010033ff0401042c08de089202100016001001f30014003601f3002a000209c30064004b0210000000000000001c03900000003cb3e3")
	rsp, reason := DecodeReadRsp(teleFrame[6:])
	if reason != "" || rsp == nil {
		t.Fatalf("decode failed: %q", reason)
	}
	if len(rsp.Regs) != 22 {
		t.Fatalf("expected 22 regs, got %d", len(rsp.Regs))
	}
	if rsp.Regs[0] != 0x08de || rsp.Regs[5] != 0x01f3 || rsp.Regs[13] != 0x004b {
		t.Fatalf("unexpected regs: w0=%x w5=%x w13=%x", rsp.Regs[0], rsp.Regs[5], rsp.Regs[13])
	}
	scaled := ScaleRegs(0x01043000, rsp.Regs)
	if scaled["input_voltage_V"] != 227.0 || scaled["load_power_W?"] != 499 || scaled["battery_soc_%"] != 75 {
		t.Fatalf("unexpected scaled map: %+v", scaled)
	}

	// Odd byte count reply (live I1.jsonl line 10: 01025001 -> byte 0x01)
	oddFrame := mustHex(t, "516300010008ff04010201016048")
	rsp, reason = DecodeReadRsp(oddFrame[6:])
	if reason != "" || rsp == nil || rsp.OddByte == nil || *rsp.OddByte != 0x01 {
		t.Fatalf("expected OddByte=1, got rsp=%+v reason=%q", rsp, reason)
	}

	// Settings reply (outer slave 0x01, inner fn 0x03)
	setPayload := []byte{0x01, 0x04, 0x01, 0x03, 0x04, 0x01, 0x03, 0x00, 0x05, 0xAA, 0xBB}
	rsp, reason = DecodeReadRsp(setPayload)
	if reason != "" || rsp == nil || len(rsp.Regs) != 2 || rsp.Regs[0] != 0x0103 || rsp.Regs[1] != 0x0005 {
		t.Fatalf("settings decode failed: rsp=%+v reason=%q", rsp, reason)
	}

	// Modbus exception
	excPayload := []byte{0x01, 0x04, 0x01, 0x84, 0x02, 0x00, 0x00}
	if rsp, reason := DecodeReadRsp(excPayload); rsp != nil || reason != "modbus_exception_fn_84_code_2" {
		t.Fatalf("expected exception, got rsp=%+v reason=%q", rsp, reason)
	}

	// Truncated
	truncPayload := []byte{0xFF, 0x04, 0x01, 0x04, 0x10, 0x00, 0x01}
	if rsp, reason := DecodeReadRsp(truncPayload); rsp != nil || reason != "truncated" {
		t.Fatalf("expected truncated, got rsp=%+v reason=%q", rsp, reason)
	}

	// Non-fn04 (e.g. TLV identity)
	if rsp, reason := DecodeReadRsp([]byte{0xFF, 0x01, 0x51, 0x30, 0x30, 0x33, 0x31}); rsp != nil || reason != "not_fn04" {
		t.Fatalf("expected not_fn04, got rsp=%+v reason=%q", rsp, reason)
	}

	// Zero byte count
	zeroPayload := []byte{0xFF, 0x04, 0x01, 0x04, 0x00, 0x00, 0x00}
	if rsp, reason := DecodeReadRsp(zeroPayload); reason != "" || rsp == nil || len(rsp.Regs) != 0 {
		t.Fatalf("expected empty regs, got rsp=%+v reason=%q", rsp, reason)
	}
}

func TestDeframerMultiFrameSplitAndResync(t *testing.T) {
	// Real 131-byte 9-frame TLV burst from I1.jsonl line 6
	burst := mustHex(t, "516101020008ff0200016e756c6c516101020012ff0200025130303331323730313637373938516101020007ff020004312e3251610102000bff020005332e362e342e36516101020005ff02000c31516101020006ff0200193139516101020004ff02011a51610102000eff020022393630302d382d312d30516101020004ff020141")
	var df Deframer
	frames := df.Feed(burst)
	if len(frames) != 9 {
		t.Fatalf("expected 9 frames in burst, got %d", len(frames))
	}
	for i, f := range frames {
		if f.Txn != 0x5161 || f.Type != TypeTLV {
			t.Fatalf("frame %d bad header: txn=%04x type=%04x", i, f.Txn, f.Type)
		}
	}

	// Byte-at-a-time streaming + resync after bogus >4096 length prefix.
	// Prepending 1 stray byte before a frame whose byte[3] >= 0x11 makes the
	// misaligned len field (bytes 4..5) exceed MaxPlausible (4096), so Deframer
	// drops the stray byte and locks onto the real frame.
	var df2 Deframer
	valid := packFrame(0x517e, 0x0020, []byte{0xFF, 0x04, 0x01, 0x04, 0x30, 0x00, 0x00, 0x16, 0x7e, 0xc4})
	stream := append([]byte{0xAA}, valid...)
	var got []Frame
	for i := range stream {
		got = append(got, df2.Feed(stream[i:i+1])...)
	}
	if len(got) != 1 || got[0].Txn != 0x517e || !bytes.Equal(packFrame(got[0].Txn, got[0].Type, got[0].Payload), valid) {
		t.Fatalf("resync failed: got %d frames (%+v)", len(got), got)
	}
}

func TestNextTxnWraparound(t *testing.T) {
	// Default seed when neither seen
	if got := NextTxn(false, 0, false, 0); got != 0x28f4 {
		t.Fatalf("seed mismatch: got %04x want 28f4", got)
	}
	// Normal cloud progress
	if got := NextTxn(true, 0x517e, false, 0); got != 0x517f {
		t.Fatalf("c2d only: got %04x want 517f", got)
	}
	// Multiple injections while cloud is quiet
	if got := NextTxn(true, 0x517e, true, 0x5180); got != 0x5181 {
		t.Fatalf("inject ahead: got %04x want 5181", got)
	}
	// Cloud moves ahead of previous injection
	if got := NextTxn(true, 0x5190, true, 0x5180); got != 0x5191 {
		t.Fatalf("cloud ahead: got %04x want 5191", got)
	}
	// 16-bit wraparound: cloud at 0xFFFE, injection already spent 0xFFFF -> next must be 0x0000
	if got := NextTxn(true, 0xFFFE, true, 0xFFFF); got != 0x0000 {
		t.Fatalf("wrap 0xFFFF->0x0000 failed: got %04x", got)
	}
	// Next injection after wrap while cloud still at 0xFFFE -> must be 0x0001 (NOT stuck at 0xFFFF!)
	if got := NextTxn(true, 0xFFFE, true, 0x0000); got != 0x0001 {
		t.Fatalf("wrap 0x0000->0x0001 failed: got %04x", got)
	}
	// Cloud catches up across wrap to 0x0005 -> next must be 0x0006
	if got := NextTxn(true, 0x0005, true, 0x0001); got != 0x0006 {
		t.Fatalf("post-wrap cloud catchup failed: got %04x", got)
	}
}
