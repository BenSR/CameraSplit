# CameraSplit

**Native bare-metal Linux virtual ONVIF splitter for Hikvision DS-7216HUHI-K2 (16-channel DVR) &rarr; UniFi Protect / UniFi NVR.**

UniFi Protect's third-party ONVIF support only adopts **one camera (1 HQ + 1 LQ stream) per ONVIF device** and uniquely identifies each camera by its **MAC address**. A 16-channel DVR like the **Hikvision DS-7216HUHI-K2** exposes all 16 channels behind a single IP/MAC, so UniFi Protect can only see channel 1.

**CameraSplit** runs as a single static native Go binary on your dedicated x86_64 Linux machine (no Docker, ~15–25 MB RAM for all 16 simultaneous streams) and splits the DVR into **16 independent virtual ONVIF Profile S cameras**, complete with:

- **16 independent ONVIF SOAP 1.2 servers** (`Device`, `Media`, `Events`), each with its own persistent locally-administered **MAC address** (`02:C5:72:16:00:01`–`10`) and **UUID**
- **Dual-stream support per channel** — Main Stream (HQ, `/Streaming/Channels/<ch>01`) + Sub Stream (LQ, `/Streaming/Channels/<ch>02`)
- **Zero-copy RTSP TCP passthrough proxy** (plus optional RTSP URI-rewrite mode) handling all 16 streams concurrently with minimal CPU/memory overhead
- **Caching JPEG Snapshot proxy** (`/ISAPI/Streaming/channels/<ch>01/picture`) with clean fallback JPEG if a channel is offline
- **Shared Hikvision ISAPI Motion Event Bridge** (`/ISAPI/Event/notification/alertStream`) — uses a single connection to the DVR and fans per-channel VMD motion alerts out to each virtual camera's ONVIF PullPoint subscription
- **WS-Discovery UDP Multicast Responder (`239.255.255.250:3702`)** — MTU-safe per-camera `ProbeMatches`, `Hello`, and `Bye` packets
- **Native Linux MacVLAN + Source Policy Routing Manager** (`camerasplit net setup/teardown/status/systemd`) — gives every camera its own real L2 MAC and dedicated LAN IP directly on your x86 box's Ethernet NIC with proper Linux ARP flux isolation (`arp_ignore=1`, `arp_announce=2`) and per-interface routing tables
- **Hikvision ISAPI Auto-Discovery** — queries your DS-7216HUHI-K2 for real channel names, BNC signal status, resolutions, FPS, bitrates, and flags any channel set to **H.265 / H.265+** (which UniFi Protect third-party ONVIF rejects)
- **Embedded Offline-Capable Web Dashboard (`:8090`)** — 16-camera live snapshot grid, one-click DVR discovery, channel/port editor, live ONVIF/RTSP self-diagnostics, and motion test trigger

---

## Architecture (Bare-Metal Linux x86_64)

```
┌────────────────────────────┐
│  Hikvision DS-7216HUHI-K2  │  (16 BNC Analog / Hybrid Channels)
│  RTSP :554 | ISAPI HTTP:80 │
└─────────────┬──────────────┘
              │  RTSP /Streaming/Channels/{101..1601, 102..1602}
              │  ISAPI /ISAPI/Streaming/channels/{101..1601}/picture
              │  ISAPI /ISAPI/Event/notification/alertStream (1 shared conn)
              ▼
┌──────────────────────────────────────────────────────────┐
│           CameraSplit (Single Native x86_64 Binary)      │
│  ┌──────────────┐ ┌──────────────┐     ┌──────────────┐  │
│  │ Virtual Cam 1│ │ Virtual Cam 2│ ... │Virtual Cam 16│  │
│  │ MAC ...:00:01│ │ MAC ...:00:02│     │ MAC ...:00:10│  │
│  │ ONVIF + RTSP │ │ ONVIF + RTSP │     │ ONVIF + RTSP │  │
│  └──────┬───────┘ └──────┬───────┘     └──────┬───────┘  │
│         │   WS-Discovery 239.255.255.250:3702 │          │
│         │   Embedded Web Dashboard :8090      │          │
└─────────┼────────────────┼────────────────────┼──────────┘
          ▼                ▼                    ▼
┌──────────────────────────────────────────────────────────┐
│                 UniFi NVR / UniFi Protect                │
│     Adopts all 16 channels as separate ONVIF cameras     │
└──────────────────────────────────────────────────────────┘
```

---

## Quick Start (Bare-Metal x86_64 Linux)

### 1. One-Line Installer + Guided Interactive Setup (**Recommended**)

SSH into your Linux x86_64 box (DietPi / Ubuntu / Debian) and run:

```bash
curl -fsSL https://raw.githubusercontent.com/BenSR/CameraSplit/main/scripts/get-camerasplit.sh | sudo bash
```

This automatically:
1. Downloads the latest verified static Linux binary from [GitHub Releases](https://github.com/BenSR/CameraSplit/releases) into `/usr/local/bin/camerasplit`.
2. Launches the menu-driven **`camerasplit setup`** wizard — auto-detecting your Ethernet NIC, subnet, and gateway, discovering all 16 channels from your DS-7216HUHI-K2, and letting you choose options from numbered menus instead of typing flags.
3. Configures native Linux MacVLAN interfaces (if chosen) and installs/starts `camerasplit.service` via `systemd`.

You can re-run the menu wizard anytime to change settings (preserving already-adopted camera MACs & UUIDs):

```bash
sudo camerasplit setup
```

<details>
<summary>Or download / build manually</summary>

```bash
# Prebuilt binary:
curl -fL "https://github.com/BenSR/CameraSplit/releases/latest/download/camerasplit-linux-amd64" -o camerasplit
chmod +x camerasplit
sudo install -m 0755 camerasplit /usr/local/bin/camerasplit
sudo camerasplit setup

# Or build from source:
git clone https://github.com/BenSR/CameraSplit.git
cd CameraSplit
make build
```

</details>

### 2. Choose Your Networking Mode

#### Option A: Native Linux MacVLAN Mode (**Recommended for UniFi Protect Auto-Discovery**)
Each of the 16 virtual cameras gets its own **real L2 MAC address** and **dedicated LAN IP** (e.g. `192.168.1.201`–`192.168.1.216`) on your x86 box's Ethernet NIC (`eno1` / `eth0`). UniFi Protect auto-discovers all 16 cameras automatically in the Devices list without manual port entry.

Pick 16 free IPs **outside your router's DHCP range** (or reserve them), then initialize & auto-discover from your DS-7216HUHI-K2:

```bash
./bin/camerasplit init \
  --dvr-host 192.168.1.64 \
  --dvr-user admin \
  --dvr-pass 'YourDVRPassword' \
  --discover \
  --mode macvlan \
  --iface eno1 \
  --subnet 192.168.1.0/24 \
  --gateway 192.168.1.1 \
  --ip-start 192.168.1.201 \
  --out camerasplit.yaml
```

Inspect or apply the Linux MacVLAN + ARP isolation + source policy routing setup:

```bash
# Optional: preview exact ip/sysctl commands first
./bin/camerasplit net script --config camerasplit.yaml

# Apply on this host
sudo ./bin/camerasplit net setup --config camerasplit.yaml
./bin/camerasplit net status --config camerasplit.yaml
```

Start CameraSplit:

```bash
./bin/camerasplit serve --config camerasplit.yaml
```

#### Option B: Multi-Port Mode (Zero Linux Network Changes)
Uses your x86 box's single IP address and exposes the 16 virtual cameras on ONVIF ports `8001`–`8016` and RTSP ports `8555`–`8570`, each advertising a distinct MAC address in ONVIF `GetNetworkInterfaces`.

```bash
./bin/camerasplit init \
  --dvr-host 192.168.1.64 \
  --dvr-user admin \
  --dvr-pass 'YourDVRPassword' \
  --discover \
  --mode multiport \
  --out camerasplit.yaml

./bin/camerasplit serve --config camerasplit.yaml
```

In UniFi Protect, use **Advanced Adoption** and add `<x86-box-ip>:8001` through `<x86-box-ip>:8016`.

### 3. Install as a Permanent `systemd` Service

```bash
sudo ./scripts/install.sh ./camerasplit.yaml
sudo systemctl start camerasplit
sudo systemctl status camerasplit
```

When `network.mode: macvlan` is configured, the generated systemd unit automatically runs `camerasplit net setup` in `ExecStartPre` on boot and `camerasplit net teardown` on stop.

Open the embedded Web Dashboard at **`http://<your-x86-box-ip>:8090`**.

---

## Important DS-7216HUHI-K2 Settings for UniFi Protect

1. **Use H.264 (not H.265 / H.265+ / H.264+):**
   UniFi Protect third-party ONVIF adoption requires standard **H.264**. On your DS-7216HUHI-K2 web interface:
   - Go to **Configuration &rarr; Video/Audio &rarr; Video**
   - For each channel (Main Stream & Sub-Stream):
     - Set **Video Encoding** to **H.264**
     - Disable **H.264+** / **H.265+** (Smart Codec)
     - Set **I-Frame Interval** to `2 × FPS` (e.g. `30` for 15 fps)
   - CameraSplit's `discover` command and Web UI automatically detect and highlight any channel still on H.265 or Smart Codec.

2. **Enable Third-Party Camera Discovery in UniFi Protect:**
   - Open UniFi Protect &rarr; **Settings &rarr; System &rarr; Discover Third-Party Cameras**
   - Go to **UniFi Devices** &rarr; click **Adopt** on each discovered channel and enter your DVR credentials (or custom `onvif.username` / `onvif.password` if overridden).

3. **Keep Virtual MACs & UUIDs Unchanged After Adoption:**
   UniFi Protect binds adopted cameras to their MAC address and ONVIF UUID. CameraSplit generates deterministic MACs (`02:C5:72:16:00:01`..`10`) and UUIDs and preserves them across ISAPI rediscoveries and restarts.

---

## CLI Reference

| Command | Purpose |
|---|---|
| `camerasplit serve --config <file>` | Run all virtual ONVIF cameras, RTSP proxies, WS-Discovery, motion bridge, and Web UI (`SIGHUP` hot-reloads config) |
| `camerasplit init [flags]` | Generate a 16-channel DS-7216HUHI-K2 config (`--discover` queries the DVR via ISAPI) |
| `camerasplit discover --dvr-host <ip> ...` | Probe DVR via ISAPI and print channel table + H.265 compatibility warnings |
| `camerasplit net setup --config <file>` | Create native Linux MacVLAN interfaces (`cs_cam01..16`), ARP isolation sysctls, and policy routes |
| `camerasplit net teardown --config <file>` | Cleanly remove all CameraSplit MacVLAN interfaces and policy routing rules |
| `camerasplit net status --config <file>` | Verify live Linux interface state, MACs, and IPs |
| `camerasplit net script --config <file>` | Print the idempotent bash MacVLAN setup script |
| `camerasplit net systemd --config <file>` | Print a ready-to-use `systemd` unit file |
| `camerasplit validate --config <file>` | Validate YAML config for duplicate MACs, UUIDs, or port collisions |

---

## Development & Testing

```bash
make test-race
make vet
make build
```
