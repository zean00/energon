# Energon

A lightweight, **multi-brand local solar inverter controller** written in pure Go (zero external dependencies) with an embedded real-time web dashboard, programmable rule engine, zoomable energy history, weekly 100% battery calibration, PV array drop watchdog, and Telegram notifications.

Energon separates **inverter brand/protocol specifics** (`pkg/driver` + `drivers/<brand>`) from the **core automation engine & UI** (`internal/` + `web/`). Adding a new inverter brand requires implementing one small Go interface — no changes to the rule engine, history store, calibration scheduler, or web dashboard.

## Features

- **Zero-dependency single static binary**: pure Go standard library (`CGO_ENABLED=0`), embedded HTML/CSS/JS dashboard (`//go:embed`).
- **Multi-brand driver architecture**: run one or many inverters — even mixed brands — in a single controller instance.
  - Included drivers:
    - `zamdon_eybond`: Zamdon/Eybond hybrid inverters via local Eybond HTTP relay (live `0x3000` telemetry + all 23 verified `0x4000..0x401F` DessMonitor parameters, byte-safe read-modify-write, verify-by-reread).
    - `mock`: built-in diurnal solar/battery/load simulator for zero-hardware demos and testing.
- **Driver-driven web dashboard**:
  - Live SVG energy flow diagram per inverter.
  - Dynamic parameter tables & confirmation modals built directly from each driver's `ParamDefs()`.
  - Zoomable/pannable 1-minute energy history charts (SoC %, PV W, Load W) + multi-day kWh bar chart.
  - Sample records browser: raw 1-minute rows with filters (inverter, range, time-of-day window, mode, SoC/load bounds), column-header sorting, pagination, CSV export, and an **All fields** toggle revealing the complete stored telemetry (AC-in/out V, battery V, PV V, op state, fault words).
  - Visual rule builder with live per-inverter condition evaluation (`why?`), **per-rule Telegram alert toggle** (`alert` / `muted`), and optional **per-rule inverter scope** (empty = applies to all inverters).
  - Simulation vs. Real actions switch with hard interlocks (fresh telemetry, no grid outage, global cooldown).
  - Weekly 100% SoC calibration scheduler (`all` or `selected` inverters, multi-day retries, automatic cut-off restore).
  - Daytime PV voltage drop (MCB trip) detector with sibling inverter comparison and hysteresis.
  - Salted PBKDF2-HMAC-SHA256 web login + Telegram alert settings (`0600` files).

## Screenshots

**Dashboard** &mdash; live energy flow, inverter table, zoomable 1-minute history and the rule table (mock demo data):

![Energon dashboard](docs/screenshots/dashboard.png)

**Sample records browser** &mdash; raw 1-minute rows with the **All fields** toggle revealing the complete telemetry columns (AC-in/out V, battery V, PV V, op state, fault words) and an 11:00&ndash;12:30 time-of-day window filter:

![Sample records browser](docs/screenshots/samples-all-fields.png)

## Quick Start (Zero Hardware)

```bash
go build -o energon ./cmd/energon
./energon --config examples/mock-demo.json --data-dir /tmp/energon-demo
```

Open [http://127.0.0.1:5027](http://127.0.0.1:5027) and sign in with the default credentials `admin` / `admin` (you can change them in **Settings**).

Running `./energon` with no `--config` starts the built-in two-inverter mock demo on `:5027`.

## CLI Flags

```text
--config string       Path to energon.json config file (defaults to mock demo if omitted)
--data-dir string     Override runtime data directory
--listen string       Override HTTP listen address (e.g. :5027)
--list-drivers        Print registered inverter drivers and exit
```

## Configuration (`energon.json`)

See [`examples/mock-demo.json`](examples/mock-demo.json) and [`examples/zamdon-dual.json`](examples/zamdon-dual.json).

```json
{
  "listen": ":5027",
  "data_dir": "./data",
  "cycle_s": 60,
  "stale_s": 180,
  "exec_cooldown_s": 900,
  "mode_lock_s": 3600,
  "refresh_cooldown_s": 8,
  "grid_v_min": 180.0,
  "grid_label": "Grid",
  "inter_poll_gap_s": 0,
  "inverters": [
    {
      "id": "INV1",
      "name": "Main House",
      "driver": "mock",
      "rated_w": 5000,
      "bank_kwh": 10.0,
      "seed_overnight_w": 600,
      "config": {
        "initial_mode": "battery",
        "initial_soc": 78
      }
    }
  ]
}
```

## Architecture

```text
cmd/energon/          CLI entrypoint & driver imports
cmd/eybond-relay/     Optional companion Go TCP/HTTP relay for Eybond Wi-Fi dongles
pkg/driver/           Public Driver interface, ParamDef, Capabilities, Telemetry, Registry
drivers/
  zamdon/             Zamdon/Eybond HTTP relay driver (23 verified parameters)
  mock/               Zero-hardware solar/battery/load simulator
internal/
  config/             JSON config loader & validator
  controller/         Polling loop, safety interlocks, rule execution, /state builder
  eybondrelay/        Pure-Go Eybond DNAT/SO_ORIGINAL_DST relay & local Modbus HTTP API
  rules/              Rule engine (13 conditions, 4 actions, per-rule alert flag, optional per-rule inverter scope)
  history/            1-min daily JSON history, trapezoid kWh integration, 60d pruning
  calib/              Weekly 100% SoC calibration state machine
  pvwatch/            Daytime PV array voltage drop watchdog
  alerts/             Async alert dispatcher (Telegram + extensible channels)
  auth/               PBKDF2-HMAC-SHA256 login, 7-day sliding cookies, Basic auth
  logstore/           Append-only shadow.jsonl event log
  server/             HTTP API & embedded asset server
web/                  Embedded HTML/CSS/JS dashboard (driver-driven)
```

## Companion Eybond Relay (`eybond-relay`)

For Zamdon/Eybond Wi-Fi dongles that only dial outbound to the SmartESS/Eybond cloud, this repo also includes **`eybond-relay`** — a standalone, unprivileged, zero-dependency Go binary (for x86_64 and Raspberry Pi `arm64`/`armv7`) that terminates DNAT-redirected dongle TCP streams, forwards normal telemetry to the cloud as backup, and exposes the local `:5026` HTTP Modbus bridge used by `drivers/zamdon`. See [`docs/EYBOND_RELAY.md`](docs/EYBOND_RELAY.md).

## Safety Model

- **Simulation by default**: rules evaluate, log, and optionally notify without writing anything to hardware until **Real actions** is explicitly turned ON.
- **Automated write scope**: rules can only call `SetMode` (`mains` / `battery`), gated by driver capability (`SupportsModeWrite`), telemetry freshness (`stale_s`), grid presence (`ac_v >= grid_v_min`), and global cooldown (`exec_cooldown_s`).
- **Mode-flap lock (`mode_lock_s`, default 3600)**: any observed work-mode change — rule write, manual dashboard write, or a write from the vendor cloud — arms a window during which rules cannot write the *opposite* mode (the attempt is logged as `blocked: mode_lock`). Two rules can no longer fight over an inverter and ping-pong its mode all night; manual writes are never blocked, and a manual flip simply re-baselines the window.
- **Manual parameter writes (`POST /params`)**: require explicit `"go": true`, validate bounds/enums against the driver's `ParamDefs()`, perform byte-safe merges where applicable, and verify by re-read.
- **`for_min` streaks survive restarts**: on the first cycle after startup the controller replays the last 120 minutes of sample history to rebuild each rule's condition streaks (respecting the same freeze-on-failure semantics as live evaluation, capped at `for_min`, stopping at downtime gaps), so a rule that was mid-count keeps counting instead of starting over.
- **Battery-disconnect watchdog**: the Zamdon telemetry block exposes the battery terminal voltage and a set of fault-candidate registers. If the voltage collapses below the floor (default 40 V, per-inverter `batt_v_floor`) while the inverter is actually running, or a fault register goes nonzero (e.g. battery MCB tripped — RS485 stays alive but the battery is gone) for 3 consecutive cycles, the controller raises `battery_fault` (event + Telegram + red dashboard badge), treats the bank as empty in `energy_covers` rules, and blocks automated writes of `battery` mode until 3 clean cycles raise `battery_fault_clear`.

## Adding Your Own Inverter Brand

Read [`docs/WRITING_A_DRIVER.md`](docs/WRITING_A_DRIVER.md) for a step-by-step guide and minimal driver template.

## Development & Tests

```bash
make test        # go test -race -count=1 ./...
make test-js     # node web/test_frontend.js
make build       # CGO_ENABLED=0 static energon binary
make relay       # CGO_ENABLED=0 static eybond-relay binary
make build-pi64  # Cross-compile both binaries for Raspberry Pi (linux/arm64)
make build-pi32  # Cross-compile both binaries for 32-bit Raspberry Pi (linux/armv7)
```

## License

Energon is released under the **GNU General Public License v3.0** &copy; Sahal Zain &mdash; see [LICENSE](LICENSE).

