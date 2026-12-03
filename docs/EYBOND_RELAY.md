# `eybond-relay` — Pure-Go Eybond TCP/HTTP Bridge

`eybond-relay` is a standalone, zero-dependency static Go binary that bridges **Eybond Wi-Fi data loggers** (used by Zamdon / DessMonitor / SmartESS inverters) to local controllers such as `energon`, while continuing to forward normal telemetry to the Eybond cloud as backup.

It is intentionally kept as a **separate binary** from `energon` so the main inverter controller remains brand-agnostic and small-footprint, while allowing the entire stack (`energon` + `eybond-relay`) to run natively on low-RAM Linux SBCs (Raspberry Pi Zero 2 W, Pi 3/4/5, OpenWrt/ARM boxes) with **no Python runtime and no Docker required**.

---

## How It Works (Plain DNAT + `SO_ORIGINAL_DST` — No Root Needed)

Eybond Wi-Fi dongles open outbound TCP connections to the cloud (`*:502`).

1. A host `nftables` `dstnat` rule redirects only the dongles' outbound `tcp dport 502` traffic to `eybond-relay` (`:5025`). Linux conntrack reverse-NATs replies automatically so each dongle still believes it is talking to the cloud IP.
2. When `eybond-relay` accepts a connection on `:5025`, it reads `SO_ORIGINAL_DST` (`getsockopt(SOL_IP, 80)`) to recover the real cloud IP:port and opens an upstream TCP connection to the cloud.
3. Both directions are frame-parsed (`[txn BE16][type BE16][len BE16][payload]`):
   - Normal cloud polls and dongle replies pass straight through (and populate the passive `/registers/<name>` cache).
   - Local `POST /read/...` and `POST /write/...?go=yes` requests on `:5026` allocate the next valid 16-bit transaction ID (`txn == prev_seen + 1`, wraparound-safe across `0xFFFF → 0x0000`), inject the Modbus frame into the dongle socket under a per-session write mutex, intercept the matching reply, and **never leak injected replies to the cloud**.

Because redirection is done by host `nftables` DNAT rather than `TPROXY`/`IP_TRANSPARENT`, **`eybond-relay` itself requires zero Linux capabilities and runs as an unprivileged user**.

---

## Building (x86_64 & Raspberry Pi)

```bash
# Native host binary
make relay

# Cross-compile both energon + eybond-relay for Raspberry Pi:
make build-pi64   # Raspberry Pi 3/4/5 / Zero 2 W (64-bit OS: linux/arm64)
make build-pi32   # Raspberry Pi 2/3 (32-bit OS: linux/armv7)
make relay-linux-amd64
```

Typical stripped binary size: ~6–7 MB static (`CGO_ENABLED=0`), RSS ~5–8 MB idle (versus Python + Alpine container overhead).

---

## CLI Flags

```text
--listen string          TCP listen address for DNAT'd dongle connections (default ":5025")
--api string             HTTP control API listen address (default ":5026")
--dongle value           Dongle IP=NAME mapping, repeatable or comma-separated
                         (e.g. --dongle 192.168.110.4=I1 --dongle 192.168.110.7=I2)
--bind-upstream string   Optional local source IPv4 for upstream cloud dials (empty = OS default)
--cloud-fallback string  Fallback host:port if SO_ORIGINAL_DST is unavailable (default "8.218.126.236:502")
--refuse-prefix string   Comma-separated destination IPv4 prefixes refused to prevent DNAT loops
                         (default "192.168.110.,127.")
--log-dir string         Directory for <name>.jsonl + heartbeat (empty disables disk logs;
                         also reads RELAY_LOGDIR env var)
--frame-log              Log every raw Eybond frame (default true; pass --frame-log=false on Pi SD cards)
--frame-log-days int     Rotate <name>.jsonl daily to <name>-YYYY-MM-DD.jsonl and delete archives
                         older than N days (default 7; 0 = legacy single ever-growing file)
--inject-timeout dur     Timeout waiting for injected read/write reply (default 8s)
--heartbeat dur          Heartbeat file update interval (default 30s)
```

---

## Local HTTP API (`:5026`)

| Method & Path | Description |
| --- | --- |
| `GET /status` | Active dongle sessions (`alive`, `born_age_s`, `frames`, `last_frame_age_s`, `last_cloud_txn`) and `pending` count |
| `GET /registers/<name>` | Latest passively cached register blocks from cloud polls |
| `POST /read/<name>/<addr4hex>/<cnt>[?txn=<hex>]` | Inject a Modbus read (`0x4000..0x401F` automatically uses addressed `slave=0x01` + inner fn `03`; telemetry uses broadcast `slave=0xFF`) |
| `POST /write/<name>/<addr4hex>/<value4hex>?go=yes` | Inject a Modbus fn06 write (`?go=yes` mandatory; verifies verbatim dongle echo in `applied`) |

---

## Raspberry Pi / Linux `nftables` DNAT Snippet

Assuming your Pi's LAN IP is `192.168.1.50` on `eth0` and your dongles are `192.168.1.101` (`I1`) and `192.168.1.102` (`I2`) routed via the Pi:

```nft
table ip eybond_dnat {
  chain prerouting {
    type nat hook prerouting priority dstnat; policy accept;
    iifname "eth0" ip saddr { 192.168.1.101, 192.168.1.102 } ip daddr != 192.168.1.0/24 tcp dport 502 counter dnat to 192.168.1.50:5025
  }
}
```

---

## Example `systemd` Unit (Unprivileged, Pi SD-Card Friendly)

```ini
[Unit]
Description=Energon Eybond TCP/HTTP Relay
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=energon
Group=energon
ExecStart=/usr/local/bin/eybond-relay \
  --listen :5025 \
  --api 127.0.0.1:5026 \
  --dongle 192.168.1.101=I1 \
  --dongle 192.168.1.102=I2 \
  --refuse-prefix 192.168.1.,127. \
  --frame-log=false
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
```

Passing `--frame-log=false` and omitting `--log-dir` eliminates continuous per-frame SD card writes while keeping full real-time operation with `energon`.

### Disk Retention of JSONL Logs

With the default `--frame-log-days 7`, the active per-dongle file `<name>.jsonl` is renamed to a dated archive `<name>-YYYY-MM-DD.jsonl` on day rollover (or on restart after an idle day), and archives older than 7 days are deleted automatically — worst-case disk use is roughly `7 × (bytes of frames per day)` per dongle, self-managed, with no host cron/logrotate needed. Pass `--frame-log-days 0` to keep the legacy single ever-growing file (e.g. for continuous dataset collection on large storage).
