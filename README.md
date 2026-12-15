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

### 3. Dedicated DVR Proxy Port (Multi-NIC Isolation — Single Uplink to UDM)

If your Linux box has multiple NICs (e.g., a 4-NIC mini-PC/server) and you only have a single Ethernet uplink to your UniFi UDM, you can dedicate a second NIC directly to the Hikvision DS-7216HUHI-K2:

- **NIC 1 (Uplink, e.g. `enp1s0` or `enp1s0.20`)** → plugs into your UDM / UniFi Protect switch (optionally on its own 802.1Q VLAN).
- **NIC 2 (DVR Proxy Port, e.g. `enp2s0` or `enp2s0.50`)** → plugs straight into the Hikvision DS-7216HUHI-K2 with a standard Ethernet patch cable (isolated from your LAN and internet).
- **Zero-headache Hikvision IP handling:**
  - **Built-in isolated DHCP server** (`dhcp: true`, bound strictly via `SO_BINDTODEVICE` so it can never leak onto your UDM LAN) hands the DVR `10.72.16.10` automatically, **or**
  - **Conflict-free `/32` host route** (`host_route_only: true`) lets you leave the Hikvision on its hardcoded IP (even `192.168.1.64` or `192.0.0.64`) with zero overlap against your UDM's subnet!
- **DVR Admin Web UI Reverse Proxy (`:8091`):** Reach the isolated Hikvision web interface from your UDM LAN at `http://<x86-ip>:8091` (or click **Open DVR Admin UI** in the CameraSplit dashboard) to change H.264 settings without moving cables.

Just run `sudo camerasplit setup` and select **Dedicated NIC on this multi-NIC box** — the wizard automatically detects which spare NIC has a live cable (`LINK UP`) plugged in. See also [configs/camerasplit.dualnic-dvrport.example.yaml](configs/camerasplit.dualnic-dvrport.example.yaml).

### 4. Install as a Permanent `systemd` Service

```bash
sudo ./scripts/install.sh ./camerasplit.yaml
sudo systemctl start camerasplit
sudo systemctl status camerasplit
```

When `network.mode: macvlan` is configured, the generated systemd unit automatically runs `camerasplit net setup` in `ExecStartPre` on boot and `camerasplit net teardown` on stop.

Open the embedded Web Dashboard at **`http://<your-x86-box-ip>:8090`**.

---

## Zero-Lockout Cutover Playbook (Over SSH — No Monitor, No Cable Swaps)

You do **not** need to move Ethernet cables between ports or risk losing SSH access during cutover.

**Why this works seamlessly:**
- **Port 1 (Uplink, e.g., `enp1s0`) stays on UDM DHCP permanently** (given a Fixed IP reservation in UniFi Network). CameraSplit **never flushes** your uplink NIC's own IP or default route — it detects your active SSH interface via `$SSH_CONNECTION`, locks it out of DVR port selection, and attaches virtual cameras (`cs_cam*`) and optional tagged VLANs (`enp1s0.20`) purely as child interfaces with independent source-policy routing tables (`1001+`).
- **Port 2 (DVR Proxy Port, e.g., `enp2s0`)** is plugged directly into the Hikvision DVR from the start.
- **Ports 3 & 4** stay completely untouched (optional spare/rescue ports if you ever want a fallback UDM DHCP port).

### Step-by-Step Cutover Sequence

1. **Plug cables ONCE (before powering on or installing):**
   - **Port 1 (`enp1s0`)** &rarr; UDM / UniFi switch (gets a normal UDM DHCP lease right away).
   - **Port 2 (`enp2s0`)** &rarr; Hikvision DVR Ethernet port directly.
2. **SSH into the Linux box over Port 1:**
   ```bash
   ssh root@<udm-dhcp-ip>
   ```
3. **Run the one-line installer & SSH-safe wizard:**
   ```bash
   curl -fsSL https://raw.githubusercontent.com/BenSR/CameraSplit/main/scripts/get-camerasplit.sh | sudo bash
   ```
   Inside the 7-step wizard:
   - The banner confirms **`Active SSH : enp1s0 (<ip>) — PROTECTED`**.
   - **Step 2 (Pre-Setup DVR Port):** Select **Dedicated spare NIC** &rarr; `enp1s0` is automatically excluded, and `enp2s0` (`LINK UP`) is auto-selected. Answer **`Y`** to bring up **only** `enp2s0` immediately (your SSH session on `enp1s0` is untouched).
   - **Step 3 (Auto-Discovery):** CameraSplit connects directly over `enp2s0` to discover your Hikvision channels and flag any H.265 streams. *(If using CameraSplit's built-in DHCP server on `enp2s0` and the DVR hasn't leased `10.72.16.10` yet, skip live discovery here and re-run `sudo camerasplit setup` &rarr; "Re-run auto-discovery" once the service starts.)*
   - **Step 5 (UDM Uplink):** Select `enp1s0 [ACTIVE SSH - UDM DHCP]` as the MacVLAN uplink (untagged, or a tagged Camera VLAN such as `20`).
   - **Step 7 (Safe Cutover Menu):** Choose:
     - **Option 1 (`Go live NOW`)** — if your UDM DHCP pool is already clear of the virtual camera IPs, **or**
     - **Option 2 (`Stage for UDM cutover`)** — installs and enables `camerasplit.service` **without** bringing up MacVLAN interfaces yet, so you can safely apply your UDM changes first while staying logged in over SSH.
4. **Apply UDM settings (only ~2 minutes, SSH stays alive throughout):**
   - Follow steps 1–2 of the **UDM Configuration Guide** below: set a **Fixed IP** for Port 1, shrink the UDM DHCP range so the virtual camera IPs are outside DHCP, and *(if using a tagged Camera VLAN)* keep **Native VLAN** untagged on Port 1 while tagging your Camera VLAN.
5. **Flip the switch (if you chose Option 2 / Staged Cutover):**
   ```bash
   sudo systemctl start camerasplit
   sudo camerasplit net status --config /etc/camerasplit/camerasplit.yaml
   ```
6. **Verify & Adopt:**
   - Open **`http://<x86-ip>:8091`** (DVR Admin Web Proxy) if any channels need switching from H.265 to H.264.
   - Open **`http://<x86-ip>:8090`** (CameraSplit Dashboard) to verify live snapshots, then adopt all cameras in **UniFi Protect**.

---

## UniFi Dream Machine (UDM / UDM Pro / UDM SE) Configuration Guide

Follow these steps in **UniFi Network** and **UniFi Protect** on your UDM so all virtual cameras adopt cleanly and stay rock-solid.

### 1. Reserve a Static IP & Carve Out a DHCP-Free Range (MacVLAN Mode)

In **MacVLAN mode**, each virtual camera gets its own static LAN IP (e.g., `.201` onward). Make sure the UDM's DHCP server will never assign those same IPs to other devices:

1. Open **UniFi Network &rarr; Client Devices**, select your Linux x86 box &rarr; **Settings** &rarr; enable **Fixed IP Address** (e.g., `192.168.1.50`).
2. Open **UniFi Network &rarr; Settings &rarr; Networks &rarr; [Your LAN or Camera VLAN] &rarr; DHCP Service Management**:
   - Shrink the **DHCP Range** so there is a clean block of unused IPs for your cameras:
     - Example for up to ~50 cameras on a `/24`: set **DHCP Range** to `192.168.1.6` – `192.168.1.199`, leaving `192.168.1.201` – `192.168.1.254` free for CameraSplit.
     - Example for 64+ cameras on a `/24`: set **DHCP Range** to `192.168.1.6` – `192.168.1.120`, leaving `.121` – `.254` free.
3. Click **Apply Changes**.

### 2. Configure the UDM Switch Port Connected to Your x86 Box

Open **UniFi Network &rarr; UniFi Devices &rarr; [Your UDM or Switch] &rarr; Port Manager** and click the port plugged into your x86 server's uplink NIC (`enp1s0` / `eno1`):

- **Option A — Untagged (x86 box & virtual cameras on the same VLAN/network as Protect):**
  - **Native VLAN / Network:** Your LAN or Camera VLAN (e.g., `Default` or `Cameras`).
  - **Tagged VLAN Management:** `Block All` (or `Allow All`).
- **Option B — Tagged Camera VLAN (keep SSH/Web UI on Management LAN, put virtual cameras on a dedicated Camera VLAN, e.g., VLAN `20`):**
  - **Native VLAN / Network:** `Default` (your Management LAN — keeps SSH `:22`, Web Dashboard `:8090`, and DVR Admin Proxy `:8091` reachable).
  - **Tagged VLAN Management:** `Custom` &rarr; allow your Camera VLAN (e.g., `VLAN 20`) — or `Allow All`.
  - In `camerasplit setup` (or `camerasplit.yaml`), set `network.vlan_id: 20` and set `macvlan.subnet` / `gateway` / `ip_start` to your Camera VLAN's subnet.
- **Required Port Settings (for MacVLAN Mode):**
  - **Port Isolation:** **OFF**
  - **MAC Address Filter / Restrict by MAC:** **OFF** — in MacVLAN mode, your x86 box's single uplink port presents `N + 1` distinct MAC addresses (the host NIC MAC plus one virtual MAC per enabled camera).
  - **No UDM VLAN needed for the Hikvision DVR:** When using CameraSplit's **Dedicated DVR Proxy Port** (`enp2s0`), the Hikvision is plugged directly into NIC #2 on the x86 box and never touches the UDM.

### 3. Firewall Rules (Only Needed If Cameras Are on a Locked-Down VLAN)

Because UniFi Protect runs locally on the UDM, Protect can reach VLANs hosted on the UDM directly. If you apply custom zone/firewall restrictions on your Camera VLAN:

| Direction | Protocol / Ports | Purpose |
|---|---|---|
| UDM / Protect &rarr; Virtual Camera IPs | TCP `8000` (or `8001+` in Multi-Port), TCP `8554` (or `8555+`) | ONVIF SOAP, JPEG snapshots, and RTSP video streams |
| UDM / Protect &harr; Camera VLAN | UDP `3702` (multicast `239.255.255.250`) | ONVIF WS-Discovery auto-discovery |
| Admin LAN &rarr; x86 Host IP | TCP `22`, `8090`, `8091` | SSH, CameraSplit Dashboard, and Hikvision DVR Admin Web Proxy |

> **Tip:** WS-Discovery multicast (`239.255.255.250:3702`) only propagates within the same L2 VLAN/network where Protect listens. If cameras don't auto-appear across a separate VLAN, adopt them manually in Protect using **Advanced Adoption** (`<camera-ip>:8000`, or `<x86-ip>:<port>` in Multi-Port mode).

### 4. Enable & Adopt Cameras in UniFi Protect

1. Open **UniFi Protect &rarr; Settings &rarr; System &rarr; Advanced**.
2. Turn **ON** **Discover Third-Party Cameras**.
3. Go to **UniFi Devices**:
   - **MacVLAN Mode (Auto-Discovery):** Each enabled channel appears automatically as its own camera with a unique IP and MAC. Click **Click to Adopt** and enter your DVR/ONVIF username and password.
   - **Multi-Port Mode / Cross-VLAN (Manual Adoption):** Click the **+** / **Advanced Adoption** option on the UniFi Devices page and enter each camera's `IP:Port` (shown on each camera card in `http://<x86-ip>:8090`).
4. *(Optional)* Pair adopted cameras with a **UniFi AI Port** for UniFi AI Person/Vehicle/License Plate detections.
5. *(Note)* If you change resolution, FPS, or codec on a Hikvision channel later, **remove and re-adopt** that camera in UniFi Protect so Protect refreshes the stream profiles.

### 5. Quick UDM / Protect Troubleshooting

| Symptom | Cause & Fix |
|---|---|
| Multiple channels collapse into 1 camera in Protect | Protect deduplicates by MAC. Verify `sudo camerasplit net status` shows every `cs_cam*` interface `HEALTHY` with a unique MAC and confirm `sysctl net.ipv4.conf.all.arp_ignore` is `1`. |
| Camera adopts, but live view is black / spins forever | Channel on the Hikvision DVR is still **H.265** or **H.264+/H.265+ Smart Codec**. Open `http://<x86-ip>:8091` (or your DVR UI) and set the channel's Main & Sub streams to standard **H.264**. |
| Cameras don't auto-appear in UniFi Devices | Confirm **Discover Third-Party Cameras** is enabled in Protect, confirm the UDM port allows the camera VLAN, or use **Advanced Adoption** with `<camera-ip>:8000`. |
| Hikvision DVR unreachable over Dedicated DVR Port | Run `sudo camerasplit net setup --config /etc/camerasplit/camerasplit.yaml` and check `journalctl -u camerasplit -f` to see if the DVR grabbed its DHCP lease (or verify `/32` host-route IP matches the DVR's static IP). |

---

## Important Hikvision DVR / NVR Settings for UniFi Protect

1. **Use H.264 (not H.265 / H.265+ / H.264+):**
   UniFi Protect third-party ONVIF adoption requires standard **H.264**. On your Hikvision web interface (or via CameraSplit's `:8091` DVR Admin Proxy):
   - Go to **Configuration &rarr; Video/Audio &rarr; Video**
   - For each channel (Main Stream & Sub-Stream):
     - Set **Video Encoding** to **H.264**
     - Disable **H.264+** / **H.265+** (Smart Codec)
     - Set **I-Frame Interval** to `2 × FPS` (e.g. `30` for 15 fps)
   - CameraSplit's `discover` command, `camerasplit setup` wizard, and Web UI automatically detect and highlight any channel still on H.265 or Smart Codec.

2. **Keep Virtual MACs & UUIDs Unchanged After Adoption:**
   UniFi Protect binds adopted cameras to their MAC address and ONVIF UUID. CameraSplit generates deterministic MACs (`02:C5:72:16:XX:YY`) and UUIDs and preserves them across ISAPI rediscoveries and restarts.

---

## CLI Reference

| Command | Purpose |
|---|---|
| `camerasplit setup [--config <file>]` | Interactive 7-step SSH-safe setup wizard (protects active SSH NIC, brings up DVR port before discovery, offers staged UDM cutover) |
| `camerasplit serve --config <file>` | Run all virtual ONVIF cameras, RTSP proxies, WS-Discovery, motion bridge, DVR proxy port, and Web UI (`SIGHUP` hot-reloads) |
| `camerasplit init [flags]` | Non-interactive config generator (`--channels N`, `--discover`, `--mode macvlan\|multiport`) |
| `camerasplit discover --dvr-host <ip> ...` | Probe DVR/NVR via ISAPI and print channel table + H.265 compatibility warnings |
| `camerasplit net setup --config <file>` | Create DVR proxy NIC, 802.1Q VLANs, MacVLAN interfaces (`cs_cam*`), ARP isolation sysctls, and policy routes |
| `camerasplit net dvr-port --config <file>` | Bring up **only** the isolated DVR proxy NIC/VLAN (never touches SSH uplink or MacVLANs) |
| `camerasplit net teardown --config <file>` | Cleanly remove all CameraSplit MacVLAN/VLAN interfaces and policy routing rules |
| `camerasplit net status --config <file>` | Verify live Linux interface state, MACs, and IPs |
| `camerasplit net script --config <file>` | Print the idempotent bash Linux network setup script |
| `camerasplit net systemd --config <file>` | Print a ready-to-use `systemd` unit file |
| `camerasplit validate --config <file>` | Validate YAML config for duplicate MACs, UUIDs, port collisions, or subnet overflows |

---

## Development & Testing

```bash
make test-race
make vet
make build
```
