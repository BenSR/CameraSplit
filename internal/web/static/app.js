let currentStatus = null;
let currentConfig = null;
let lastDiscovery = null;
let thumbSeed = Date.now();

function showToast(msg, isErr = false) {
  const el = document.getElementById("toast");
  el.textContent = msg;
  el.style.borderColor = isErr ? "#ef4444" : "#38bdf8";
  el.classList.remove("hidden");
  clearTimeout(showToast._t);
  showToast._t = setTimeout(() => el.classList.add("hidden"), 4200);
}

function fmtBytes(b) {
  if (!b || b < 1024) return (b || 0) + " B";
  if (b < 1024 * 1024) return (b / 1024).toFixed(1) + " KB";
  if (b < 1024 * 1024 * 1024) return (b / (1024 * 1024)).toFixed(1) + " MB";
  return (b / (1024 * 1024 * 1024)).toFixed(2) + " GB";
}

function fmtUptime(sec) {
  if (sec < 60) return sec + "s";
  const m = Math.floor(sec / 60);
  if (m < 60) return m + "m " + (sec % 60) + "s";
  const h = Math.floor(m / 60);
  if (h < 24) return h + "h " + (m % 60) + "m";
  return Math.floor(h / 24) + "d " + (h % 24) + "h";
}

async function api(url, opts = {}) {
  const res = await fetch(url, opts);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || "HTTP " + res.status);
  return data;
}

async function loadStatus() {
  try {
    currentStatus = await api("/api/status");
    renderStatus();
  } catch (err) {
    showToast("Status refresh failed: " + err.message, true);
  }
}

async function loadConfig() {
  try {
    currentConfig = await api("/api/config");
    populateForms();
  } catch (err) {
    showToast("Config load failed: " + err.message, true);
  }
}

async function loadNetworkHelpers() {
  try {
    const [ifaces, scripts, unit] = await Promise.all([
      api("/api/network/interfaces"),
      api("/api/network/macvlan-script"),
      api("/api/network/systemd-unit"),
    ]);
    const list = (ifaces.interfaces || [])
      .map(i => {
        const link = i.carrier === "up"
          ? `<span style="color:#22c55e;font-weight:700;">LINK UP</span>`
          : `<span style="color:#94a3b8;">${escapeHTML(i.carrier || "no link")}</span>`;
        const addr = i.cidr ? `${escapeHTML(i.cidr)} (subnet ${escapeHTML(i.subnet)})` : `<em>unassigned</em>`;
        return `<div><code>${escapeHTML(i.name)}</code> [${link}] &mdash; ${addr}, MAC ${escapeHTML(i.mac)}</div>`;
      })
      .join("");
    document.getElementById("host-ifaces-box").innerHTML =
      `<strong>Detected Host NICs</strong> (default uplink: <code>${escapeHTML(ifaces.default_interface || "unknown")}</code>, primary IP: <code>${escapeHTML(ifaces.primary_ip)}</code>):<div style="margin-top:6px;">${list || "None detected"}</div>`;
    document.getElementById("macvlan-script").textContent = scripts.setup_script || "";
    document.getElementById("systemd-unit").textContent = unit.unit || "";
  } catch (err) {
    console.error(err);
  }
}

function renderStatus() {
  const s = currentStatus;
  if (!s) return;
  document.getElementById("hdr-model").textContent = s.dvr_model || "DS-7216HUHI-K2";
  document.getElementById("pill-mode").textContent = "Mode: " + s.network_mode;
  document.getElementById("pill-host").textContent = `${s.host_os}/${s.host_arch} (${s.num_cpu} CPU)`;
  document.getElementById("pill-mem").textContent = `${s.memory_alloc_mb.toFixed(1)} MB RAM`;

  const dp = s.dvr_port || {};
  const dpPill = document.getElementById("pill-dvr-port");
  if (dp.enabled) {
    let txt = `DVR Port: ${dp.interface}`;
    if (dp.dhcp && dp.dhcp.running) {
      txt += dp.dhcp.last_client_mac ? ` (DHCP leased ${dp.dhcp.lease_ip})` : ` (DHCP ready)`;
    }
    dpPill.textContent = txt;
    dpPill.style.display = "inline-block";
  } else {
    dpPill.style.display = "none";
  }

  const dvrBtn = document.getElementById("btn-dvr-admin");
  if (dp.web_proxy_url) {
    dvrBtn.href = dp.web_proxy_url;
    dvrBtn.classList.remove("hidden");
  } else {
    dvrBtn.classList.add("hidden");
  }

  document.getElementById("stat-running").textContent = `${s.running_channels} / ${s.enabled_channels}`;
  document.getElementById("stat-streams").textContent = s.active_streams;
  document.getElementById("stat-bytes").textContent = fmtBytes(s.total_bytes_from_dvr);
  document.getElementById("stat-wsd").textContent = `${s.ws_discovery_replies} (${s.ws_discovery_probes} probes)`;
  document.getElementById("stat-alerts").textContent = !s.alert_stream_enabled
    ? "Disabled"
    : (s.alert_stream_connected ? `Connected (${s.alert_events_total})` : "Reconnecting...");
  document.getElementById("stat-uptime").textContent = fmtUptime(s.uptime_seconds);

  const grid = document.getElementById("camera-grid");
  grid.innerHTML = (s.cameras || []).map(cam => {
    let badge = `<span class="badge badge-off">DISABLED</span>`;
    if (cam.enabled && cam.running) badge = `<span class="badge badge-ok">ONLINE</span>`;
    else if (cam.enabled && !cam.running) badge = `<span class="badge badge-err">ERROR</span>`;

    const motionBadge = cam.onvif_stats && cam.onvif_stats.motion_active
      ? `<span class="badge badge-motion">MOTION</span>` : "";

    const warnHTML = cam.codec_warning
      ? `<div class="cam-warn-box">${cam.codec_warning}</div>`
      : (cam.start_error ? `<div class="cam-warn-box">${cam.start_error}</div>` : "");

    return `
      <div class="cam-card">
        <div class="cam-thumb-wrap">
          <img class="cam-thumb" src="/api/channels/${cam.id}/snapshot?t=${thumbSeed}" alt="CH${cam.id}" loading="lazy" />
          <div class="cam-badges">
            <span class="badge">CH ${String(cam.id).padStart(2, "0")}</span>
            <div style="display:flex;gap:4px;">${motionBadge}${badge}</div>
          </div>
        </div>
        <div class="cam-body">
          <div class="cam-title-row">
            <span class="cam-title">${escapeHTML(cam.name)}</span>
            <span class="cam-res">${cam.main_resolution} &bull; ${cam.main_codec}</span>
          </div>
          <div class="kv"><span>UniFi Adopt</span><code>${cam.adopt_target}</code></div>
          <div class="kv"><span>Virtual MAC</span><code>${cam.mac}</code></div>
          <div class="kv"><span>RTSP Main</span><code>${cam.main_rtsp_url}</code></div>
          <div class="kv"><span>Streams / Traffic</span><code>${cam.rtsp_stats.active_connections} active &bull; ${fmtBytes(cam.rtsp_stats.bytes_from_dvr)}</code></div>
          <div class="kv"><span>ONVIF SOAP Calls</span><code>${cam.onvif_stats.requests_total} reqs &bull; ${cam.onvif_stats.subscriptions} subs</code></div>
          ${warnHTML}
          <div class="cam-actions">
            <button class="btn btn-secondary btn-sm" onclick="copyText('${cam.adopt_target}', 'Adopt address')">Copy Adopt IP:Port</button>
            <button class="btn btn-secondary btn-sm" onclick="diagnoseChannel(${cam.id})">Diagnose</button>
            <button class="btn btn-secondary btn-sm" onclick="testMotion(${cam.id})">Test Motion</button>
          </div>
        </div>
      </div>`;
  }).join("");
}

function populateForms() {
  const c = currentConfig;
  if (!c) return;
  document.getElementById("dvr-host").value = c.dvr.host || "";
  document.getElementById("dvr-http-port").value = c.dvr.http_port || 80;
  document.getElementById("dvr-rtsp-port").value = c.dvr.rtsp_port || 554;
  document.getElementById("dvr-username").value = c.dvr.username || "admin";
  document.getElementById("dvr-password").value = c.dvr.password || "";
  document.getElementById("dvr-motion-events").checked = !!c.dvr.motion_events;

  document.getElementById("net-mode").value = c.network.mode || "multiport";
  document.getElementById("net-iface").value = c.network.interface || "";
  document.getElementById("net-vlan-id").value = c.network.vlan_id || 0;
  document.getElementById("net-advertise-ip").value = c.network.advertise_ip || "";
  document.getElementById("net-subnet").value = (c.network.macvlan && c.network.macvlan.subnet) || "";
  document.getElementById("net-gateway").value = (c.network.macvlan && c.network.macvlan.gateway) || "";
  document.getElementById("net-ip-start").value = (c.network.macvlan && c.network.macvlan.ip_start) || "";
  document.getElementById("onvif-auth-mode").value = c.onvif.auth_mode || "validate";
  document.getElementById("rtsp-mode").value = c.rtsp.mode || "passthrough";

  const dp = c.network.dvr_port || {};
  document.getElementById("dvrport-enabled").checked = !!dp.enabled;
  document.getElementById("dvrport-iface").value = dp.interface || "";
  document.getElementById("dvrport-vlan").value = dp.vlan_id || 0;
  document.getElementById("dvrport-cidr").value = dp.local_cidr || "10.72.16.1/24";
  document.getElementById("dvrport-dhcp").checked = !!dp.dhcp;
  document.getElementById("dvrport-hostroute").checked = !!dp.host_route_only;
  document.getElementById("dvrport-webproxy").value = dp.web_proxy_listen || "";
  document.getElementById("dvrport-sdkproxy").value = dp.sdk_proxy_listen || "";

  renderChannelsTable();
}

function renderChannelsTable() {
  const c = currentConfig;
  if (!c) return;
  const tbody = document.getElementById("channels-tbody");
  tbody.innerHTML = (c.channels || []).map((ch, idx) => `
    <tr data-idx="${idx}">
      <td><input type="checkbox" class="ch-enabled" ${ch.enabled ? "checked" : ""} /></td>
      <td><input type="number" class="ch-id" value="${ch.id}" min="1" max="256" style="width:64px;" /></td>
      <td><input type="text" class="ch-name" value="${escapeAttr(ch.name)}" /></td>
      <td><input type="text" class="ch-mac" value="${escapeAttr(ch.mac || "")}" placeholder="auto" /></td>
      <td><input type="text" class="ch-bind-ip" value="${escapeAttr(ch.bind_ip || "")}" placeholder="auto" /></td>
      <td><input type="number" class="ch-onvif-port" value="${ch.onvif_port}" /></td>
      <td><input type="number" class="ch-rtsp-port" value="${ch.rtsp_port}" /></td>
      <td><input type="text" class="ch-rtsp-path" value="${escapeAttr(ch.main_stream.rtsp_path)}" /></td>
      <td><input type="text" class="ch-res" value="${ch.main_stream.width}x${ch.main_stream.height}" /></td>
      <td>
        <select class="ch-codec">
          <option value="H264" ${ch.main_stream.codec === "H264" ? "selected" : ""}>H264</option>
          <option value="H265" ${ch.main_stream.codec === "H265" ? "selected" : ""}>H265</option>
        </select>
      </td>
      <td><button class="btn btn-secondary btn-sm" onclick="removeChannelRow(${idx})">Remove</button></td>
    </tr>
  `).join("");
}

window.removeChannelRow = function(idx) {
  if (!currentConfig || !currentConfig.channels || currentConfig.channels.length <= 1) {
    showToast("At least one channel is required.", true);
    return;
  }
  currentConfig = collectConfigFromForms();
  currentConfig.channels.splice(idx, 1);
  renderChannelsTable();
  showToast("Channel removed — click Save Changes & Hot-Reload to apply.");
};

function addChannelRow() {
  if (!currentConfig) return;
  currentConfig = collectConfigFromForms();
  const maxID = currentConfig.channels.reduce((m, ch) => Math.max(m, ch.id || 0), 0);
  const nextID = maxID + 1;
  const isMultiPort = currentConfig.network.mode === "multiport";
  currentConfig.channels.push({
    id: nextID,
    enabled: true,
    name: `Camera ${String(nextID).padStart(2, "0")}`,
    mac: "",
    uuid: "",
    bind_ip: "",
    onvif_port: isMultiPort ? 8000 + nextID : 8000,
    rtsp_port: isMultiPort ? 8554 + nextID : 8554,
    main_stream: {
      rtsp_path: `/Streaming/Channels/${nextID}01`,
      snapshot_path: `/ISAPI/Streaming/channels/${nextID}01/picture`,
      width: 1920, height: 1080, fps: 15, bitrate: 4096, quality: 4, codec: "H264", audio: false,
    },
    sub_stream: {
      rtsp_path: `/Streaming/Channels/${nextID}02`,
      snapshot_path: `/ISAPI/Streaming/channels/${nextID}02/picture`,
      width: 704, height: 576, fps: 15, bitrate: 512, quality: 1, codec: "H264", audio: false,
    },
  });
  renderChannelsTable();
  showToast(`Added Channel ${nextID} — click Save Changes & Hot-Reload to apply.`);
}

function collectConfigFromForms() {
  const cfg = structuredClone(currentConfig);
  cfg.dvr.host = document.getElementById("dvr-host").value.trim();
  cfg.dvr.http_port = parseInt(document.getElementById("dvr-http-port").value, 10) || 80;
  cfg.dvr.rtsp_port = parseInt(document.getElementById("dvr-rtsp-port").value, 10) || 554;
  cfg.dvr.username = document.getElementById("dvr-username").value.trim();
  cfg.dvr.password = document.getElementById("dvr-password").value;
  cfg.dvr.motion_events = document.getElementById("dvr-motion-events").checked;

  cfg.network.mode = document.getElementById("net-mode").value;
  cfg.network.interface = document.getElementById("net-iface").value.trim();
  cfg.network.vlan_id = parseInt(document.getElementById("net-vlan-id").value, 10) || 0;
  cfg.network.advertise_ip = document.getElementById("net-advertise-ip").value.trim();
  cfg.network.macvlan = {
    subnet: document.getElementById("net-subnet").value.trim(),
    gateway: document.getElementById("net-gateway").value.trim(),
    ip_start: document.getElementById("net-ip-start").value.trim(),
    auto_setup: (cfg.network.macvlan && cfg.network.macvlan.auto_setup) || false,
  };
  cfg.network.dvr_port = {
    enabled: document.getElementById("dvrport-enabled").checked,
    interface: document.getElementById("dvrport-iface").value.trim(),
    vlan_id: parseInt(document.getElementById("dvrport-vlan").value, 10) || 0,
    local_cidr: document.getElementById("dvrport-cidr").value.trim(),
    dhcp: document.getElementById("dvrport-dhcp").checked,
    host_route_only: document.getElementById("dvrport-hostroute").checked,
    web_proxy_listen: document.getElementById("dvrport-webproxy").value.trim(),
    sdk_proxy_listen: document.getElementById("dvrport-sdkproxy").value.trim(),
  };
  cfg.onvif.auth_mode = document.getElementById("onvif-auth-mode").value;
  cfg.rtsp.mode = document.getElementById("rtsp-mode").value;

  document.querySelectorAll("#channels-tbody tr").forEach(tr => {
    const idx = parseInt(tr.dataset.idx, 10);
    const ch = cfg.channels[idx];
    if (!ch) return;
    ch.id = parseInt(tr.querySelector(".ch-id").value, 10) || ch.id;
    ch.enabled = tr.querySelector(".ch-enabled").checked;
    ch.name = tr.querySelector(".ch-name").value.trim();
    ch.mac = tr.querySelector(".ch-mac").value.trim();
    ch.bind_ip = tr.querySelector(".ch-bind-ip").value.trim();
    ch.onvif_port = parseInt(tr.querySelector(".ch-onvif-port").value, 10) || 8000;
    ch.rtsp_port = parseInt(tr.querySelector(".ch-rtsp-port").value, 10) || 8554;
    ch.main_stream.rtsp_path = tr.querySelector(".ch-rtsp-path").value.trim();
    const resParts = tr.querySelector(".ch-res").value.split("x");
    if (resParts.length === 2) {
      ch.main_stream.width = parseInt(resParts[0], 10) || ch.main_stream.width;
      ch.main_stream.height = parseInt(resParts[1], 10) || ch.main_stream.height;
    }
    ch.main_stream.codec = tr.querySelector(".ch-codec").value;
  });

  return cfg;
}

async function saveConfig() {
  try {
    const cfg = collectConfigFromForms();
    const res = await api("/api/config", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(cfg),
    });
    currentStatus = res.status;
    await loadConfig();
    await loadNetworkHelpers();
    renderStatus();
    showToast("Configuration saved and virtual cameras reloaded.");
  } catch (err) {
    showToast("Save failed: " + err.message, true);
  }
}

async function runDiscover() {
  const btn = document.getElementById("btn-discover");
  btn.disabled = true;
  btn.textContent = "Discovering...";
  try {
    const payload = {
      host: document.getElementById("dvr-host").value.trim(),
      http_port: parseInt(document.getElementById("dvr-http-port").value, 10) || 80,
      rtsp_port: parseInt(document.getElementById("dvr-rtsp-port").value, 10) || 554,
      username: document.getElementById("dvr-username").value.trim(),
      password: document.getElementById("dvr-password").value,
    };
    lastDiscovery = await api("/api/discover", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    document.getElementById("discover-results").classList.remove("hidden");
    document.getElementById("disc-device-summary").textContent =
      `${lastDiscovery.device.model || "Hikvision DVR"} (${lastDiscovery.device.firmware_version || ""}) — ${lastDiscovery.channels.length} channels`;
    document.getElementById("disc-warnings").textContent = (lastDiscovery.warnings || []).join(" ");
    document.getElementById("disc-tbody").innerHTML = lastDiscovery.channels.map(ch => {
      const subTxt = ch.sub_stream ? `${ch.sub_stream.width}x${ch.sub_stream.height}@${ch.sub_stream.fps}fps` : "None";
      const warnTxt = (ch.warnings || []).length
        ? `<span style="color:#f59e0b">${escapeHTML(ch.warnings.join(" "))}</span>`
        : `<span style="color:#22c55e">H.264 Ready</span>`;
      return `<tr>
        <td><strong>${ch.id}</strong></td>
        <td>${escapeHTML(ch.name)}</td>
        <td>${ch.signal_present ? '<span style="color:#22c55e">Signal OK</span>' : '<span style="color:#94a3b8">No Video</span>'}</td>
        <td>${ch.main_stream.width}x${ch.main_stream.height}@${ch.main_stream.fps}fps (${ch.main_stream.codec})</td>
        <td>${subTxt}</td>
        <td>${warnTxt}</td>
      </tr>`;
    }).join("");
    showToast(`Discovered ${lastDiscovery.channels.length} channels from ${lastDiscovery.device.model || "DVR"}.`);
  } catch (err) {
    showToast("Discovery failed: " + err.message, true);
  } finally {
    btn.disabled = false;
    btn.textContent = "Auto-Discover DVR Channels";
  }
}

async function applyDiscovery() {
  if (!lastDiscovery) return;
  try {
    const res = await api("/api/discover/apply", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        dvr: {
          host: document.getElementById("dvr-host").value.trim(),
          http_port: parseInt(document.getElementById("dvr-http-port").value, 10) || 80,
          rtsp_port: parseInt(document.getElementById("dvr-rtsp-port").value, 10) || 554,
          username: document.getElementById("dvr-username").value.trim(),
          password: document.getElementById("dvr-password").value,
        },
        discovery: lastDiscovery,
      }),
    });
    currentStatus = res.status;
    await loadConfig();
    renderStatus();
    showToast("Applied discovered DVR channels and reloaded virtual cameras.");
  } catch (err) {
    showToast("Apply failed: " + err.message, true);
  }
}

window.diagnoseChannel = async function(id) {
  const modal = document.getElementById("diag-modal");
  document.getElementById("diag-title").textContent = `Diagnostics — Channel ${id}`;
  document.getElementById("diag-body").innerHTML = `<p class="muted">Running live ONVIF SOAP, RTSP proxy, DVR reachability, and snapshot checks...</p>`;
  modal.classList.remove("hidden");
  try {
    const rep = await api(`/api/channels/${id}/diagnose`, { method: "POST" });
    document.getElementById("diag-title").textContent = `Diagnostics — CH ${rep.channel_id} (${rep.name})`;
    document.getElementById("diag-body").innerHTML = rep.checks.map(ck => `
      <div class="diag-row">
        <div>
          <strong>${escapeHTML(ck.name)}</strong>
          <div class="muted">${escapeHTML(ck.detail)}</div>
        </div>
        <span class="badge ${ck.ok ? "badge-ok" : "badge-err"}">${ck.ok ? "PASS" : "FAIL"} ${ck.latency || ""}</span>
      </div>
    `).join("");
  } catch (err) {
    document.getElementById("diag-body").innerHTML = `<p style="color:#ef4444">${escapeHTML(err.message)}</p>`;
  }
};

window.testMotion = async function(id) {
  try {
    await api(`/api/channels/${id}/test-motion`, { method: "POST" });
    showToast(`Triggered 3-second ONVIF motion pulse on Channel ${id}.`);
    loadStatus();
  } catch (err) {
    showToast("Motion trigger failed: " + err.message, true);
  }
};

window.copyText = function(text, label) {
  if (navigator.clipboard) {
    navigator.clipboard.writeText(text).then(() => showToast(`Copied ${label}: ${text}`));
  } else {
    showToast(`${label}: ${text}`);
  }
};

function escapeHTML(s) {
  return String(s || "").replace(/[&<>"']/g, m => ({ "&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;" }[m]));
}
function escapeAttr(s) { return escapeHTML(s); }

document.querySelectorAll(".tab").forEach(btn => {
  btn.addEventListener("click", () => {
    document.querySelectorAll(".tab").forEach(b => b.classList.remove("active"));
    document.querySelectorAll(".tab-panel").forEach(p => p.classList.remove("active"));
    btn.classList.add("active");
    document.getElementById("tab-" + btn.dataset.tab).classList.add("active");
  });
});

document.getElementById("btn-refresh").addEventListener("click", () => { thumbSeed = Date.now(); loadStatus(); });
document.getElementById("btn-refresh-thumbs").addEventListener("click", () => { thumbSeed = Date.now(); renderStatus(); });
document.getElementById("btn-discover").addEventListener("click", runDiscover);
document.getElementById("btn-apply-discover").addEventListener("click", applyDiscovery);
document.getElementById("btn-save-dvr").addEventListener("click", saveConfig);
document.getElementById("btn-add-channel").addEventListener("click", addChannelRow);
document.getElementById("btn-save-channels").addEventListener("click", saveConfig);
document.getElementById("btn-save-network").addEventListener("click", saveConfig);
document.getElementById("diag-close").addEventListener("click", () => document.getElementById("diag-modal").classList.add("hidden"));

loadStatus();
loadConfig();
loadNetworkHelpers();
setInterval(loadStatus, 5000);
