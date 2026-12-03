// Package eybondrelay implements the asymmetric Eybond data-channel relay
// (Go port of tproxy_relay.py v5.1): it terminates the dongle's cloud TCP
// connection (reached via host nft DNAT + SO_ORIGINAL_DST), forwards frames
// to the real cloud, and exposes a local HTTP API that injects Modbus
// reads/writes into the dongle leg, intercepting the replies so the cloud
// never sees them.
//
// Frame layout (empirically verified against dongle captures):
//
//	[txn BE16][type BE16][len BE16][payload len bytes]
//	requests:  [slave 04][addr4 BE32][cnt2/value2 BE][crc LE16]
//	responses: [outer slave+04][inner slave+fn][bc][data][crc LE16]
//
// crc = Modbus CRC16 (reflected 0xA001, init 0xFFFF) over payload[2:-2]
// (the [slave 04] prefix is excluded, exactly as observed on cloud frames).
package eybondrelay

import (
	"encoding/binary"
	"fmt"
	"math"
)

// MaxPlausible is the largest payload length the deframer accepts; longer
// "lengths" mean stream desync and trigger a 1-byte resync.
const MaxPlausible = 4096

// Frame type constants observed on the Eybond data channel.
const (
	TypeData = 0x0001 // data channel (modbus-like payloads)
	TypeTLV  = 0x0102 // identity/registration frames
)

// ModbusCRC computes the standard Modbus CRC-16 (poly 0xA001 reflected,
// init 0xFFFF) over data.
func ModbusCRC(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// Frame is one parsed Eybond data-channel frame.
type Frame struct {
	Txn     uint16
	Type    uint16
	Payload []byte
}

// Deframer extracts [txn2][type2][len2][payload] frames from a byte stream,
// resyncing by dropping one byte whenever the declared length is implausible.
type Deframer struct {
	buf []byte
}

// Feed appends a raw chunk and returns every complete frame it contains.
func (d *Deframer) Feed(chunk []byte) []Frame {
	d.buf = append(d.buf, chunk...)
	var out []Frame
	for {
		if len(d.buf) < 6 {
			break
		}
		ln := int(binary.BigEndian.Uint16(d.buf[4:6]))
		if ln > MaxPlausible {
			d.buf = d.buf[1:]
			continue
		}
		if len(d.buf) < 6+ln {
			break
		}
		out = append(out, Frame{
			Txn:     binary.BigEndian.Uint16(d.buf[0:2]),
			Type:    binary.BigEndian.Uint16(d.buf[2:4]),
			Payload: append([]byte(nil), d.buf[6:6+ln]...),
		})
		d.buf = d.buf[6+ln:]
	}
	return out
}

func packFrame(txn, typ uint16, payload []byte) []byte {
	out := make([]byte, 6+len(payload))
	binary.BigEndian.PutUint16(out[0:2], txn)
	binary.BigEndian.PutUint16(out[2:4], typ)
	binary.BigEndian.PutUint16(out[4:6], uint16(len(payload)))
	copy(out[6:], payload)
	return out
}

// BuildReadReq builds a cloud-style fn04 read request frame:
// [txn2][0001][len=10][slave 04][addr4][cnt2][crc].
//
// slave=0xff broadcast (telemetry), slave=0x01 addressed (settings page
// 0x4000-0x401F, mirroring the SmartESS app's reads).
func BuildReadReq(txn uint16, addr4 uint32, cnt int, slave byte) []byte {
	args := make([]byte, 6)
	binary.BigEndian.PutUint32(args[0:4], addr4)
	binary.BigEndian.PutUint16(args[4:6], uint16(cnt))
	crc := ModbusCRC(args)
	payload := make([]byte, 0, 10)
	payload = append(payload, slave, 0x04)
	payload = append(payload, args...)
	payload = append(payload, byte(crc), byte(crc>>8)) // LE16
	return packFrame(txn, TypeData, payload)
}

// BuildWriteReq builds a cloud-style fn06 write frame (format captured from
// cloud txn 42cd): payload [slave][04][addr4 = slave|fn06|reg][value2 BE]
// [crc LE16 over addr4+value]. The prefix slave byte mirrors addr4's own
// slave byte (cloud used 01 for addressed writes, ff for broadcast reads).
func BuildWriteReq(txn uint16, addr4 uint32, value uint16) []byte {
	slave := byte(addr4 >> 24)
	args := make([]byte, 6)
	binary.BigEndian.PutUint32(args[0:4], addr4)
	binary.BigEndian.PutUint16(args[4:6], value)
	crc := ModbusCRC(args)
	payload := make([]byte, 0, 10)
	payload = append(payload, slave, 0x04)
	payload = append(payload, args...)
	payload = append(payload, byte(crc), byte(crc>>8)) // LE16
	return packFrame(txn, TypeData, payload)
}

// ReadRsp is the decoded result of an intercepted read/write reply.
type ReadRsp struct {
	Regs    []uint16 // decoded big-endian words (even byte count)
	OddByte *byte    // non-nil when byte count is odd (rendered as [["byte", val]])
	Info    string   // non-empty when the reply is not decodable registers
	Raw     string   // hex of the full reply payload
}

// DecodeReadRsp decodes a uniform reply payload
// [outer slave+04][inner slave+fn][bc][data][crc]:
//
//	telemetry: ff 04 | 01 04 | bc | data | crc   (fn04 input regs)
//	settings:  01 04 | 01 03 | bc | data | crc   (fn03 holding regs)
//	exception: xx 04 | 01 fn|0x80 | code | crc   (Modbus exception)
//
// Returns (nil, reason) when the payload is not a decodable register reply.
func DecodeReadRsp(payload []byte) (*ReadRsp, string) {
	if len(payload) < 7 || payload[1] != 0x04 || (payload[0] != 0xFF && payload[0] != 0x01) {
		return nil, "not_fn04"
	}
	if payload[3]&0x80 != 0 {
		return nil, fmt.Sprintf("modbus_exception_fn_%02x_code_%d", payload[3], payload[4])
	}
	bc := int(payload[4])
	if 5+bc > len(payload) {
		return nil, "truncated"
	}
	data := payload[5 : 5+bc]
	raw := fmt.Sprintf("%x", payload)
	if bc == 0 {
		return &ReadRsp{Regs: []uint16{}, Raw: raw}, ""
	}
	if bc%2 == 0 {
		regs := make([]uint16, 0, bc/2)
		for i := 0; i+1 < len(data); i += 2 {
			regs = append(regs, binary.BigEndian.Uint16(data[i:i+2]))
		}
		return &ReadRsp{Regs: regs, Raw: raw}, ""
	}
	b := data[0]
	return &ReadRsp{OddByte: &b, Raw: raw}, ""
}

// IsSettingsPage reports whether reg falls in the fn03 holding-register page.
func IsSettingsPage(reg uint16) bool { return reg >= 0x4000 && reg <= 0x401F }

// PrepareReadAddr normalizes an injected read the way tproxy_relay.py v5.1
// does: settings-page reads go addressed (slave 01) with the inner fn byte
// rewritten 04 -> 03 (fn04 there draws a Modbus exception 02; the app reads
// the page with inner fn 03). Everything else keeps the broadcast (ff) path.
// Returns the effective addr4, slave, and whether a rewrite happened.
func PrepareReadAddr(addr4 uint32) (eff uint32, slave byte, rewrote bool) {
	reg := uint16(addr4)
	if IsSettingsPage(reg) {
		if (addr4>>16)&0xFF == 0x04 {
			addr4 = (addr4 & 0xFF00FFFF) | 0x00030000
			rewrote = true
		}
		return addr4, 0x01, rewrote
	}
	return addr4, 0xFF, false
}

// scaleEntry describes one human-friendly scaled register view.
type scaleEntry struct {
	label string
	scale float64
}

var knownScales = map[uint32]map[int]scaleEntry{
	0x01043000: {
		0:  {"input_voltage_V", 0.1},
		3:  {"load_current_A", 0.1},
		5:  {"load_power_W?", 1},
		8:  {"input_freq_Hz", 0.1},
		13: {"battery_soc_%", 1},
		14: {"battery_soc_fine_%", 0.1},
		2:  {"inverter_temp_C?", 0.1},
	},
	0x01043016: {
		0: {"soc_%", 1},
		1: {"soc_x100_%", 0.01},
		3: {"battery_temp_C?", 1},
		5: {"battery_V_x100", 0.01},
	},
}

// ScaleRegs renders the human-friendly "scaled" view of decoded registers
// for known addresses (populated on /read responses, informational only).
func ScaleRegs(addr4 uint32, regs []uint16) map[string]float64 {
	out := map[string]float64{}
	for idx, v := range regs {
		if ent, ok := knownScales[addr4][idx]; ok {
			out[ent.label] = round2(float64(v) * ent.scale)
		}
	}
	return out
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
