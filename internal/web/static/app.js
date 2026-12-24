(() => {
  const RECENT_URLS_KEY = "sdm_ctl_recent_urls";
  const JITTER_UNIT_KEY = "sdm_ctl_jitter_unit";
  const MAX_RECENT_URLS = 5;
  const HISTORY_LEN = 120; // 30s at 250ms

  const $ = (id) => document.getElementById(id);

  const els = {
    sseDot: $("sse-dot"),
    sseLabel: $("sse-label"),
    appVersion: $("app-version"),
    appUptime: $("app-uptime"),

    // Hero OLED
    modePill: $("mode-pill"),
    profileTag: $("profile-tag"),
    rtHeroTag: $("rt-hero-tag"),
    bitproofHeroTag: $("bitproof-hero-tag"),
    heroRateMain: $("hero-rate-main"),
    heroRateSub: $("hero-rate-sub"),
    heroFormat: $("hero-format"),
    heroRawRate: $("hero-raw-rate"),
    heroChannels: $("hero-channels"),
    heroIoMode: $("hero-io-mode"),
    heroDacHw: $("hero-dac-hw"),
    alsaStateBadge: $("alsa-state-badge"),
    heroOwnerBadge: $("hero-owner-badge"),
    pathInput: $("path-input"),
    pathOutput: $("path-output"),
    xrunCount: $("xrun-count"),
    btnResetXRun: $("btn-reset-xrun"),

    // 4-Source Pipeline
    nodeUpnp: $("node-upnp"),
    nodeSlim: $("node-slimproto"),
    nodeAirplay: $("node-airplay"),
    nodeSdmlink: $("node-sdmlink"),
    upnpPill: $("upnp-pill"),
    slimPill: $("slim-pill"),
    airplayPill: $("airplay-pill"),
    sdmlinkPill: $("sdmlink-pill"),
    dacLockPill: $("dac-lock-pill"),
    playerState: $("player-state"),
    upnpRenderer: $("upnp-renderer"),
    playerTrack: $("player-track"),
    slimStatus: $("slim-status"),
    slimServerInput: $("slim-server-input"),
    btnSlimSave: $("btn-slim-save"),
    airplayStatus: $("airplay-status"),
    airplaySub: $("airplay-sub"),
    sdmlinkStatus: $("sdmlink-status"),
    sdmlinkPkts: $("sdmlink-pkts"),
    sdmlinkSub: $("sdmlink-sub"),
    dacName: $("dac-name"),
    dacMeta: $("dac-meta"),
    dacRtBadge: $("dac-rt-badge"),

    // Charts & buffer stats
    chartBuffer: $("chart-buffer"),
    chartJitter: $("chart-jitter"),
    chartScope: $("chart-scope"),
    bufferFill: $("buffer-fill"),
    bufferPct: $("buffer-pct"),
    bufferFrames: $("buffer-frames"),
    bufMin: $("buf-min"),
    bufMax: $("buf-max"),
    alsaPeriod: $("alsa-period"),
    alsaDelay: $("alsa-delay"),
    alsaAvail: $("alsa-avail"),
    jitterCardTitle: $("jitter-card-title"),
    btnJitterFrames: $("btn-jitter-frames"),
    btnJitterMs: $("btn-jitter-ms"),
    jitterNow: $("jitter-now"),
    jitterPeak: $("jitter-peak"),

    // RT Determinism Scope
    scopeLastUs: $("scope-last-us"),
    scopeP50: $("scope-p50"),
    scopeP95: $("scope-p95"),
    scopeP99: $("scope-p99"),
    scopeMax: $("scope-max"),
    scopeRtSched: $("scope-rt-sched"),
    scopeIrqs: $("scope-irqs"),
    scopeCtx: $("scope-ctx"),
    scopeThermal: $("scope-thermal"),
    scopeNet: $("scope-net"),
    scopeBlame: $("scope-blame"),
    btnResetScope: $("btn-reset-scope"),

    // Purist Appliance & USB Health (H2, H3, H4, H6, H8)
    usbHealthPill: $("usb-health-pill"),
    usbSpeedTag: $("usb-speed-tag"),
    usbSyncLine: $("usb-sync-line"),
    usbErrLine: $("usb-err-line"),
    btnDarkGate: $("btn-dark-gate"),
    darkGateVal: $("dark-gate-val"),
    darkGateSub: $("dark-gate-sub"),
    btnQuietPhy: $("btn-quiet-phy"),
    quietPhyVal: $("quiet-phy-val"),
    quietPhySub: $("quiet-phy-sub"),
    btnAltsetGuard: $("btn-altset-guard"),
    bitproofVal: $("bitproof-val"),
    bitproofSub: $("bitproof-sub"),
    btnGcFreeze: $("btn-gc-freeze"),
    gcFreezeVal: $("gc-freeze-val"),
    gcFreezeSub: $("gc-freeze-sub"),
    clockHoldBadge: $("clock-hold-badge"),
    clockHoldSub: $("clock-hold-sub"),
    holdBtns: Array.from(document.querySelectorAll(".seg-hold")),
    btnZeroWrite: $("btn-zero-write"),
    storageVal: $("storage-val"),
    btnCommitFlash: $("btn-commit-flash"),
    btnToggleRo: $("btn-toggle-ro"),

    // Controls
    dacSelect: $("dac-select"),
    dacCaps: $("dac-caps"),
    btnSelectDac: $("btn-select-dac"),
    inputBtns: Array.from(document.querySelectorAll(".seg-input")),
    btnModeNative: $("btn-mode-native"),
    btnModeDop: $("btn-mode-dop"),
    bufBtns: Array.from(document.querySelectorAll(".seg-buf")),
    ioBtns: Array.from(document.querySelectorAll(".seg-io")),
    btnBpLock: $("btn-bp-lock"),
    volumeSlider: $("volume-slider"),
    volumeVal: $("volume-val"),
    btnMute: $("btn-mute"),
    mixerHint: $("mixer-hint"),
    btnRelease: $("btn-release"),
    btnRescan: $("btn-rescan"),

    // Testbench
    tbSignal: $("tb-signal"),
    tbRate: $("tb-rate"),
    tbFreq: $("tb-freq"),
    tbChannel: $("tb-channel"),
    tbLevel: $("tb-level"),
    tbLevelVal: $("tb-level-val"),
    btnTbStart: $("btn-tb-start"),
    btnTbStop: $("btn-tb-stop"),
    btnTbSweep: $("btn-tb-sweep"),
    sweepContainer: $("sweep-container"),
    sweepTbody: $("sweep-tbody"),

    // Quick play
    playForm: $("play-form"),
    streamUrl: $("stream-url"),
    btnStop: $("btn-stop"),
    recentDatalist: $("recent-urls"),
    recentChips: $("recent-chips"),
    toast: $("toast"),
  };

  let toastTimer = null;
  let lastDacListKey = "";
  let prevDelay = null;
  let prevRate = null;
  let lastKnownAlsaRate = 0;
  let lastAlsaDelay = 0;
  let lastAlsaAvail = 0;
  let lastJitterFr = 0;
  let lastJitterMs = 0;
  let peakJitter = 0;
  let peakJitterMs = 0;
  let jitterUnit = "frames";
  try {
    if (localStorage.getItem(JITTER_UNIT_KEY) === "ms") jitterUnit = "ms";
  } catch {}
  let currentBitPerfectLock = true;
  let currentMuted = false;
  let isDraggingVolume = false;
  let slimInputInitialized = false;
  let currentDarkGate = true;
  let currentGcFreeze = true;
  let currentQuietPhy = true;
  let currentAltsetGuard = true;
  let currentZeroWrite = false;
  let currentRootRO = false;

  const bufHistory = [];
  const jitterHistory = [];
  const scopeHistory = [];

  function fmtSec(sec) {
    const s = Math.max(0, Math.floor(Number(sec) || 0));
    const m = Math.floor(s / 60);
    const r = s % 60;
    return `${String(m).padStart(2, "0")}:${String(r).padStart(2, "0")}`;
  }

  function fmtUptime(totalSec) {
    const s = Math.max(0, Math.floor(Number(totalSec) || 0));
    const days = Math.floor(s / 86400);
    const hrs = Math.floor((s % 86400) / 3600);
    const mins = Math.floor((s % 3600) / 60);
    const secs = s % 60;
    const hms = `${String(hrs).padStart(2, "0")}:${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
    return days > 0 ? `${days}d ${hms}` : hms;
  }

  function fmtJitterMs(val, withPlus = false) {
    const abs = Math.abs(Number(val) || 0);
    const digits = abs === 0 ? "0.00" : (abs < 10 ? abs.toFixed(2) : abs.toFixed(1));
    const sign = val > 0 ? (withPlus ? "+" : "") : (val < 0 ? "-" : "");
    return `${sign}${digits} ms`;
  }

  function showToast(msg, isError = false) {
    els.toast.textContent = msg;
    els.toast.className = "toast visible" + (isError ? " error" : "");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      els.toast.className = "toast";
    }, 3200);
  }

  async function apiPost(path, body) {
    const opts = {
      method: "POST",
      headers: { "Content-Type": "application/json" },
    };
    if (body !== undefined) {
      opts.body = JSON.stringify(body);
    }
    const resp = await fetch(`/api/v1${path}`, opts);
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function classifyStreamMode(s) {
    const alsa = s.alsa || {};
    const pl = s.player || {};
    const st = alsa.state || "CLOSED";
    const fmt = alsa.format || "";
    const rate = alsa.rate || 0;
    const dsdMode = s.dsd_mode || "native";

    if (pl.clock_hold) {
      const remSec = ((pl.clock_hold_rem_ms || 0) / 1000).toFixed(1);
      const hRate = pl.clock_hold_rate || rate;
      const khz = hRate > 0 ? `${(hRate / 1000).toFixed(hRate % 1000 === 0 ? 0 : 1)} kHz` : "LOCKED";
      return {
        kind: "dop",
        pill: "CLOCK-HOLD · PLL LOCKED",
        rateMain: khz,
        rateSub: `${pl.clock_hold_format || fmt || "ZERO-DC"} · ${remSec}s`,
      };
    }

    if (st === "CLOSED" || rate <= 0) {
      return {
        kind: "idle",
        pill: "IDLE",
        rateMain: "IDLE",
        rateSub: "NO AUDIO CLOCK",
      };
    }

    if (fmt.startsWith("DSD_")) {
      const m = (alsa.effective_rate || "").match(/^([0-9.]+\s*MHz)\s*\(([^)]+)\)/);
      return {
        kind: "native",
        pill: "NATIVE DSD",
        rateMain: m ? m[2] : "DSD",
        rateSub: m ? m[1] : alsa.effective_rate,
      };
    }

    const isDoP = dsdMode === "dop" && (s.active_source === "upnp" || s.active_source === "slimproto") &&
      (rate === 176400 || rate === 352800 || rate === 705600);
    if (isDoP) {
      const dsdTag = rate === 176400 ? "DSD64 (DoP)" : rate === 352800 ? "DSD128 (DoP)" : "DSD256 (DoP)";
      return {
        kind: "dop",
        pill: "DSD OVER PCM (DoP)",
        rateMain: dsdTag,
        rateSub: `${(rate / 1000).toFixed(1)} kHz carrier`,
      };
    }

    const khz = rate % 1000 === 0 ? `${(rate / 1000).toFixed(0)} kHz` : `${(rate / 1000).toFixed(1)} kHz`;
    return {
      kind: "pcm",
      pill: "PCM DIRECT",
      rateMain: khz,
      rateSub: fmt || "PCM",
    };
  }

  function updateDACSelector(s) {
    const list = Array.isArray(s.available_dacs) ? s.available_dacs : (s.dac ? [s.dac] : []);
    const activeID = s.dac ? s.dac.id : "";
    const key = list.map((d) => `${d.index}:${d.id}:${d.name}:${d.max_sample_rate}`).join("|") + "::" + activeID;

    if (key !== lastDacListKey) {
      lastDacListKey = key;
      if (document.activeElement !== els.dacSelect) {
        els.dacSelect.innerHTML = "";
        if (list.length === 0) {
          const opt = document.createElement("option");
          opt.value = "";
          opt.textContent = "USB-ЦАП не обнаружены";
          els.dacSelect.appendChild(opt);
        } else {
          list.forEach((d) => {
            const opt = document.createElement("option");
            opt.value = d.id;
            const dsd = d.supports_dsd ? "Native DSD" : "PCM";
            const maxK = d.max_sample_rate ? ` · ${(d.max_sample_rate / 1000).toFixed(0)} kHz` : "";
            opt.textContent = `${d.name} [hw:CARD=${d.id}] (${dsd}${maxK})`;
            if (d.id === activeID) opt.selected = true;
            els.dacSelect.appendChild(opt);
          });
        }
      }
    }

    if (s.dac) {
      const fmts = (s.dac.formats && s.dac.formats.length) ? s.dac.formats.join(", ") : "—";
      const maxRate = s.dac.max_sample_rate ? `${(s.dac.max_sample_rate / 1000).toFixed(1)} kHz` : "—";
      els.dacCaps.textContent = `Форматы: ${fmts} · Макс.: ${maxRate}`;
    } else {
      els.dacCaps.textContent = "Форматы: —";
    }
  }

  function updateJitterReadouts() {
    const inMs = jitterUnit === "ms";
    if (els.btnJitterFrames) els.btnJitterFrames.classList.toggle("active", !inMs);
    if (els.btnJitterMs) els.btnJitterMs.classList.toggle("active", inMs);
    if (els.jitterCardTitle) {
      els.jitterCardTitle.textContent = inMs
        ? "Джиттер буфера (Δ мс) — Real-Time"
        : "Джиттер буфера (Δ Frames) — Real-Time";
    }

    if (inMs) {
      els.jitterNow.textContent = fmtJitterMs(lastJitterMs, true);
      els.jitterPeak.textContent = fmtJitterMs(peakJitterMs, false);
      if (lastKnownAlsaRate > 0 && (lastAlsaDelay > 0 || lastAlsaAvail > 0)) {
        els.alsaDelay.textContent = `${((lastAlsaDelay * 1000) / lastKnownAlsaRate).toFixed(1)} ms`;
        els.alsaAvail.textContent = `${((lastAlsaAvail * 1000) / lastKnownAlsaRate).toFixed(1)} ms`;
      } else {
        els.alsaDelay.textContent = "0.0 ms";
        els.alsaAvail.textContent = "0.0 ms";
      }
    } else {
      const sign = lastJitterFr > 0 ? "+" : "";
      els.jitterNow.textContent = `${sign}${lastJitterFr} fr`;
      els.jitterPeak.textContent = `${peakJitter} fr`;
      els.alsaDelay.textContent = String(lastAlsaDelay);
      els.alsaAvail.textContent = String(lastAlsaAvail);
    }

    drawJitterChart();
  }

  function setJitterUnit(unit) {
    jitterUnit = unit === "ms" ? "ms" : "frames";
    try {
      localStorage.setItem(JITTER_UNIT_KEY, jitterUnit);
    } catch {}
    updateJitterReadouts();
  }

  function pushTelemetryHistory(alsa, det, pl) {
    const st = alsa.state || "CLOSED";
    const pct = st === "CLOSED" ? 0 : Number(alsa.buffer_fill_pct || 0);
    bufHistory.push({ pct, xrun: st === "XRUN" });
    if (bufHistory.length > HISTORY_LEN) bufHistory.shift();

    const curRate = Number(alsa.rate || (pl && pl.clock_hold_rate) || 0);
    if (curRate > 0) {
      lastKnownAlsaRate = curRate;
    }

    let delta = 0;
    if (st !== "CLOSED" && prevDelay !== null && (prevRate === null || curRate === prevRate)) {
      delta = (alsa.delay || 0) - prevDelay;
    }
    prevDelay = st === "CLOSED" ? null : (alsa.delay || 0);
    prevRate = st === "CLOSED" ? null : curRate;

    const effRate = curRate || lastKnownAlsaRate;
    const deltaMs = (st !== "CLOSED" && effRate > 0) ? (delta * 1000) / effRate : 0;

    jitterHistory.push({ fr: delta, ms: deltaMs });
    if (jitterHistory.length > HISTORY_LEN) jitterHistory.shift();

    const latUs = (det && det.active) ? Number(det.last_jitter_us || 0) : 0;
    scopeHistory.push(latUs);
    if (scopeHistory.length > HISTORY_LEN) scopeHistory.shift();

    lastJitterFr = delta;
    lastJitterMs = deltaMs;
    lastAlsaDelay = st === "CLOSED" ? 0 : Number(alsa.delay || 0);
    lastAlsaAvail = st === "CLOSED" ? 0 : Number(alsa.avail || 0);

    if (Math.abs(delta) > peakJitter) peakJitter = Math.abs(delta);
    if (Math.abs(deltaMs) > peakJitterMs) peakJitterMs = Math.abs(deltaMs);
    if (st === "CLOSED") {
      peakJitter = 0;
      peakJitterMs = 0;
      lastJitterFr = 0;
      lastJitterMs = 0;
    }

    const activePcts = bufHistory.filter((p) => p.pct > 0).map((p) => p.pct);
    if (activePcts.length > 0) {
      els.bufMin.textContent = `${Math.min(...activePcts).toFixed(1)}%`;
      els.bufMax.textContent = `${Math.max(...activePcts).toFixed(1)}%`;
    } else {
      els.bufMin.textContent = "—";
      els.bufMax.textContent = "—";
    }

    drawBufferChart();
    updateJitterReadouts();
    drawScopeChart();
  }

  function prepareCanvas(canvas) {
    const dpr = window.devicePixelRatio || 1;
    const rect = canvas.getBoundingClientRect();
    const w = Math.max(100, Math.floor(rect.width));
    const h = Math.max(80, Math.floor(rect.height));
    if (canvas.width !== Math.floor(w * dpr) || canvas.height !== Math.floor(h * dpr)) {
      canvas.width = Math.floor(w * dpr);
      canvas.height = Math.floor(h * dpr);
    }
    const ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    return { ctx, w, h };
  }

  function drawBufferChart() {
    const { ctx, w, h } = prepareCanvas(els.chartBuffer);
    ctx.clearRect(0, 0, w, h);

    ctx.strokeStyle = "#18212c";
    ctx.lineWidth = 1;
    [0.25, 0.5, 0.75].forEach((f) => {
      const y = Math.round(h * (1 - f)) + 0.5;
      ctx.beginPath();
      ctx.moveTo(0, y);
      ctx.lineTo(w, y);
      ctx.stroke();
    });

    const warnY = Math.round(h * (1 - 0.15)) + 0.5;
    ctx.save();
    ctx.setLineDash([4, 4]);
    ctx.strokeStyle = "rgba(217, 107, 124, 0.5)";
    ctx.beginPath();
    ctx.moveTo(0, warnY);
    ctx.lineTo(w, warnY);
    ctx.stroke();
    ctx.restore();

    ctx.fillStyle = "#5c6e80";
    ctx.font = "10px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText("100%", 4, 11);
    ctx.fillText("50%", 4, h * 0.5 - 3);
    ctx.fillStyle = "rgba(217, 107, 124, 0.75)";
    ctx.fillText("15%", 4, warnY - 3);

    if (bufHistory.length < 2) return;
    const stepX = w / (HISTORY_LEN - 1);
    const offsetX = w - (bufHistory.length - 1) * stepX;

    bufHistory.forEach((pt, idx) => {
      if (!pt.xrun) return;
      const x = offsetX + idx * stepX;
      ctx.strokeStyle = "rgba(217, 107, 124, 0.85)";
      ctx.lineWidth = 2;
      ctx.beginPath();
      ctx.moveTo(x, 0);
      ctx.lineTo(x, h);
      ctx.stroke();
    });

    const grad = ctx.createLinearGradient(0, 0, 0, h);
    grad.addColorStop(0, "rgba(110, 196, 219, 0.22)");
    grad.addColorStop(1, "rgba(110, 196, 219, 0.0)");

    ctx.beginPath();
    bufHistory.forEach((pt, idx) => {
      const x = offsetX + idx * stepX;
      const y = h - (Math.min(100, Math.max(0, pt.pct)) / 100) * (h - 6) - 3;
      if (idx === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    });
    ctx.lineTo(w, h);
    ctx.lineTo(offsetX, h);
    ctx.closePath();
    ctx.fillStyle = grad;
    ctx.fill();

    ctx.save();
    ctx.strokeStyle = "#6ec4db";
    ctx.lineWidth = 1.8;
    ctx.beginPath();
    bufHistory.forEach((pt, idx) => {
      const x = offsetX + idx * stepX;
      const y = h - (Math.min(100, Math.max(0, pt.pct)) / 100) * (h - 6) - 3;
      if (idx === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    });
    ctx.stroke();
    ctx.restore();
  }

  function drawJitterChart() {
    const { ctx, w, h } = prepareCanvas(els.chartJitter);
    ctx.clearRect(0, 0, w, h);

    const inMs = jitterUnit === "ms";
    const vals = jitterHistory.map((pt) => (typeof pt === "object" ? (inMs ? pt.ms : pt.fr) : pt));

    const midY = Math.round(h / 2) + 0.5;
    ctx.strokeStyle = "#18212c";
    ctx.lineWidth = 1;
    [0.25, 0.75].forEach((f) => {
      const y = Math.round(h * f) + 0.5;
      ctx.beginPath();
      ctx.moveTo(0, y);
      ctx.lineTo(w, y);
      ctx.stroke();
    });
    ctx.strokeStyle = "#263344";
    ctx.beginPath();
    ctx.moveTo(0, midY);
    ctx.lineTo(w, midY);
    ctx.stroke();

    const minScale = inMs ? 1.0 : 512;
    const maxAbs = Math.max(minScale, ...vals.map((v) => Math.abs(v))) * 1.15;
    ctx.fillStyle = "#5c6e80";
    ctx.font = "10px ui-monospace, SFMono-Regular, Menlo, monospace";
    if (inMs) {
      const lbl = maxAbs < 10 ? maxAbs.toFixed(2) : maxAbs.toFixed(1);
      ctx.fillText(`+${lbl} ms`, 4, 11);
      ctx.fillText("0 ms", 4, midY - 3);
      ctx.fillText(`-${lbl} ms`, 4, h - 3);
    } else {
      ctx.fillText(`+${Math.round(maxAbs)} fr`, 4, 11);
      ctx.fillText("0", 4, midY - 3);
      ctx.fillText(`-${Math.round(maxAbs)} fr`, 4, h - 3);
    }

    if (vals.length < 2) return;
    const stepX = w / (HISTORY_LEN - 1);
    const offsetX = w - (vals.length - 1) * stepX;

    ctx.save();
    ctx.strokeStyle = "#64c297";
    ctx.lineWidth = 1.7;
    ctx.beginPath();
    vals.forEach((val, idx) => {
      const x = offsetX + idx * stepX;
      const norm = Math.max(-1, Math.min(1, val / maxAbs));
      const y = midY - norm * (h * 0.44);
      if (idx === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    });
    ctx.stroke();
    ctx.restore();
  }

  function drawScopeChart() {
    const { ctx, w, h } = prepareCanvas(els.chartScope);
    ctx.clearRect(0, 0, w, h);

    ctx.strokeStyle = "#18212c";
    ctx.lineWidth = 1;
    [0.25, 0.5, 0.75].forEach((f) => {
      const y = Math.round(h * (1 - f)) + 0.5;
      ctx.beginPath();
      ctx.moveTo(0, y);
      ctx.lineTo(w, y);
      ctx.stroke();
    });

    const maxUs = Math.max(500, ...scopeHistory) * 1.15;
    ctx.fillStyle = "#5c6e80";
    ctx.font = "10px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText(`${Math.round(maxUs)} µs`, 4, 11);
    ctx.fillText(`${Math.round(maxUs / 2)} µs`, 4, h * 0.5 - 3);
    ctx.fillText("0 µs", 4, h - 3);

    if (scopeHistory.length < 2) return;
    const stepX = w / (HISTORY_LEN - 1);
    const offsetX = w - (scopeHistory.length - 1) * stepX;

    const grad = ctx.createLinearGradient(0, 0, 0, h);
    grad.addColorStop(0, "rgba(217, 167, 96, 0.22)");
    grad.addColorStop(1, "rgba(217, 167, 96, 0.0)");

    ctx.beginPath();
    scopeHistory.forEach((v, idx) => {
      const x = offsetX + idx * stepX;
      const y = h - (Math.min(maxUs, Math.max(0, v)) / maxUs) * (h - 6) - 3;
      if (idx === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    });
    ctx.lineTo(w, h);
    ctx.lineTo(offsetX, h);
    ctx.closePath();
    ctx.fillStyle = grad;
    ctx.fill();

    ctx.save();
    ctx.strokeStyle = "#d9a760";
    ctx.lineWidth = 1.7;
    ctx.beginPath();
    scopeHistory.forEach((v, idx) => {
      const x = offsetX + idx * stepX;
      const y = h - (Math.min(maxUs, Math.max(0, v)) / maxUs) * (h - 6) - 3;
      if (idx === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    });
    ctx.stroke();
    ctx.restore();
  }

  function renderDeterminism(det) {
    const d = det || {};
    const rt = d.rt || {};

    const mlock = rt.mem_locked ? " · MLOCK" : "";
    const procPin = rt.process_pinned && rt.housekeeping_cpus ? ` · PROC[${rt.housekeeping_cpus}]` : "";
    const rtLabel = rt.enabled
      ? `${rt.policy} P${rt.priority} · DMA#${rt.audio_core}/${rt.num_cpus}${procPin}${mlock}`
      : `${rt.policy || "SCHED_OTHER"} · DMA#${rt.audio_core ?? 0}/${rt.num_cpus || 1}${procPin}${mlock}`;
    els.scopeRtSched.textContent = rtLabel;
    els.scopeRtSched.className = rt.policy === "SCHED_FIFO" ? "accent-green" : "accent-cyan";
    els.dacRtBadge.textContent = rtLabel;
    els.rtHeroTag.textContent = `RT: ${rtLabel}`;

    const gov = rt.governor ? ` · ${rt.governor}` : "";
    const usbCore = rt.usb_irq_core !== undefined ? `(C${rt.usb_irq_core})` : "";
    els.scopeIrqs.textContent = `ETH:${rt.pinned_eth_irqs || 0}(C0) / USB:${rt.pinned_usb_irqs || 0}${usbCore}${gov}`;

    els.scopeLastUs.textContent = `${d.last_jitter_us || 0} µs`;
    els.scopeP50.textContent = `${d.p50_us || 0} µs`;
    els.scopeP95.textContent = `${d.p95_us || 0} µs`;
    els.scopeP99.textContent = `${d.p99_us || 0} µs`;
    els.scopeMax.textContent = `${d.max_us || 0} µs`;

    els.scopeCtx.textContent = `${d.vol_ctx_per_sec || 0} vol · ${d.invol_ctx_per_sec || 0} invol · ${d.min_flt_per_sec || 0} flt`;

    const tempStr = d.cpu_temp_c > 0 ? `${d.cpu_temp_c.toFixed(1)} °C` : "— °C";
    const freqStr = d.cpu_freq_mhz > 0 ? `${d.cpu_freq_mhz} MHz` : "— MHz";
    els.scopeThermal.textContent = `${tempStr} · ${freqStr}`;

    els.scopeNet.textContent = `${d.net_rx_dropped || 0} drop · ${d.net_rx_errors || 0} err`;

    const blameMap = {
      none: "NONE (CLEAN)",
      network_stall: "NETWORK / HTTP STALL",
      cpu_sched_spike: "CPU SCHEDULING SPIKE",
      usb_alsa_stall: "USB / ALSA BUS STALL",
      usb_cable_emi: "USB CABLE / EMI (-EPROTO)",
      usb_power_droop: "5V VBUS POWER DROOP",
      xhci_iso_drop: "xHCI ISOCHRONOUS DROP",
    };
    const b = d.xrun_blame || "none";
    els.scopeBlame.textContent = (blameMap[b] || b.toUpperCase()) + (d.last_xrun_blame_at ? ` @ ${d.last_xrun_blame_at}` : "");
    els.scopeBlame.className = b === "none" ? "accent-green" : "accent-red";
  }

  function renderApplianceAndUSB(s) {
    const usb = s.usb_health || {};
    const app = s.appliance || {};
    const dg = app.dark_gate || {};
    const gcf = app.gc_freeze || {};
    const qphy = app.quiet_phy || {};
    const stg = app.storage || {};
    const pl = s.player || {};
    const bp = pl.bit_proof || {};
    const holdSec = Number(app.clock_hold_sec ?? 5);

    // H8 + H13: USB URB & UAC2 Async Crystal Clock Drift (ppm)
    const uStatus = usb.status || "no_dac";
    const pillMap = {
      healthy: { txt: `USB: HEALTHY (${usb.usb_path || "UAC2"})`, cls: "pipe-state on-upnp" },
      warn_fullspeed: { txt: "USB: 12M FULL-SPEED WARN", cls: "pipe-state on-slimproto" },
      err_cable_emi: { txt: "USB: CABLE / EMI FAULT", cls: "pipe-state on-testbench" },
      err_xhci_iso: { txt: "USB: xHCI ISO UNDERRUN", cls: "pipe-state on-testbench" },
      err_power_vbus: { txt: "USB: 5V VBUS POWER FAULT", cls: "pipe-state on-testbench" },
      no_dac: { txt: "USB: NO DAC", cls: "pipe-state" },
    };
    const pm = pillMap[uStatus] || pillMap.no_dac;
    els.usbHealthPill.textContent = pm.txt;
    els.usbHealthPill.className = pm.cls;

    els.usbSpeedTag.textContent = usb.speed_label || "—";
    els.usbSpeedTag.className = uStatus === "healthy" ? "accent-green" : (uStatus === "warn_fullspeed" ? "accent-amber" : "accent-cyan");
    const syncStr = [usb.sync_mode || "UAC2", usb.packet_interval || "", `${usb.urbs_per_sec || 0} URB/s`].filter(Boolean).join(" · ");
    els.usbSyncLine.textContent = usb.attached ? syncStr : "Ожидание подключения USB-ЦАП";
    if (usb.last_error) {
      els.usbErrLine.textContent = `! ${usb.last_error}`;
      els.usbErrLine.className = "appliance-sub accent-red";
    } else {
      let clkStr = "Clock: —";
      if (usb.clock_source) {
        const ppm = Number(usb.clock_drift_ppm || 0);
        const sign = ppm > 0 ? "+" : "";
        clkStr = `Clock: ${sign}${ppm.toFixed(1)} ppm (${usb.clock_source})`;
      }
      els.usbErrLine.textContent = `${clkStr} · EMI:${usb.cable_errors || 0} ISO:${usb.iso_drops || 0} VBUS:${usb.power_drops || 0}`;
      els.usbErrLine.className = "appliance-sub";
    }

    // H2 + H9 + H10: Dark-Hardware Gate + C-State Lock + Tickless Core Shield
    currentDarkGate = dg.enabled !== false;
    els.btnDarkGate.classList.toggle("active", currentDarkGate);
    if (!currentDarkGate) {
      els.btnDarkGate.textContent = "OFF";
      els.darkGateVal.textContent = "Периферия и C-States в штатном режиме";
      els.darkGateSub.textContent = "Гашение периферии отключено";
    } else if (dg.active) {
      els.btnDarkGate.textContent = "ENGAGED";
      const cs = dg.cstate_locked ? "0µs" : "std";
      const sh = dg.core_shielded ? "SHIELD" : "std";
      els.darkGateVal.textContent = `LED:${dg.leds_blanked || 0} OFF · USB:${dg.usb_ports_locked || 0} · C-State:${cs} · ${sh}`;
      els.darkGateSub.textContent = `RPS queues:${dg.shielded_queues || 0} · vmstat:120s · WB:${dg.writeback_deferred ? "600s" : "std"}`;
    } else {
      els.btnDarkGate.textContent = "ARMED";
      els.darkGateVal.textContent = "LEDs · USB-PM · C-State 0µs · Core Shield";
      els.darkGateSub.textContent = "Авто-включение при ALSA RUNNING";
    }

    // H11: Quiet-PHY 802.3az EEE + DSCP EF Hardware QoS
    currentQuietPhy = qphy.enabled !== false;
    els.btnQuietPhy.classList.toggle("active", currentQuietPhy);
    els.btnQuietPhy.textContent = currentQuietPhy ? (qphy.active ? "ACTIVE" : "ARMED") : "OFF";
    const ifList = (qphy.interfaces && qphy.interfaces.length) ? qphy.interfaces.join(",") : "NIC";
    els.quietPhyVal.textContent = currentQuietPhy
      ? `802.3az LPI OFF (${ifList})`
      : "802.3az EEE по умолчанию ОС";
    els.quietPhySub.textContent = `QoS: ${qphy.dscp || "DSCP EF (0xB8) · SO_PRIORITY 6"}`;

    // H15 + H16: Bit-Perfect CRC32/MD5 Proof & DSD/PCM Altset Guard
    currentAltsetGuard = app.altset_guard !== false;
    els.btnAltsetGuard.classList.toggle("active", currentAltsetGuard);
    els.btnAltsetGuard.textContent = currentAltsetGuard ? "GUARD: ON" : "GUARD: OFF";

    const bpState = bp.state || "idle";
    if (bpState === "verified") {
      els.bitproofVal.textContent = `BIT-EXACT VERIFIED (${bp.dma_crc32 || "OK"})`;
      els.bitproofVal.className = "appliance-val accent-green";
      els.bitproofHeroTag.textContent = `BIT-EXACT ✓ ${bp.dma_crc32 || ""}`.trim();
      els.bitproofHeroTag.className = "profile-tag mono accent-green";
    } else if (bpState === "tracking") {
      els.bitproofVal.textContent = `TRACKING ${bp.dma_crc32 || "CRC32"}`;
      els.bitproofVal.className = "appliance-val accent-cyan";
      els.bitproofHeroTag.textContent = `CRC32 LIVE: ${bp.dma_crc32 || "..."}`;
      els.bitproofHeroTag.className = "profile-tag mono accent-cyan";
    } else if (bpState === "mismatch") {
      els.bitproofVal.textContent = `MISMATCH (${bp.dma_crc32 || "!"} != ${bp.expected_hash || "?"})`;
      els.bitproofVal.className = "appliance-val accent-red";
      els.bitproofHeroTag.textContent = "BIT-PROOF: MISMATCH";
      els.bitproofHeroTag.className = "profile-tag mono accent-red";
    } else {
      els.bitproofVal.textContent = "CRC32 / FLAC MD5: STANDBY";
      els.bitproofVal.className = "appliance-val";
      els.bitproofHeroTag.textContent = `BIT-EXACT: ${bp.verified_tracks || 0} OK`;
      els.bitproofHeroTag.className = "profile-tag mono";
    }
    els.bitproofSub.textContent = `${bp.method || "E2E CRC32 + FLAC MD5"} · Tracks:${bp.verified_tracks || 0} · Guards:${pl.altset_guards || 0}`;

    // H6: GC Freeze & Pre-Pinned Arena
    currentGcFreeze = gcf.enabled !== false;
    els.btnGcFreeze.classList.toggle("active", currentGcFreeze);
    if (!currentGcFreeze) {
      els.btnGcFreeze.textContent = "OFF";
    } else if (gcf.frozen) {
      els.btnGcFreeze.textContent = "FROZEN";
    } else {
      els.btnGcFreeze.textContent = "ARMED";
    }
    const heapMB = Number(gcf.heap_objects_mb || 0).toFixed(2);
    els.gcFreezeVal.textContent = `Stream GC: ${gcf.stream_gc_cycles || 0} · Heap: ${heapMB} MB`;
    els.gcFreezeSub.textContent = currentGcFreeze
      ? `UI clients: ${gcf.ui_subscribers || 0} (STW=0 при закрытом UI · лимит ${gcf.safety_limit_mb || 64} MB)`
      : "Стандартный GOGC=100";

    // H4: Universal DAC Clock-Hold
    els.holdBtns.forEach((b) => b.classList.toggle("active", Number(b.dataset.hold) === holdSec));
    if (pl.clock_hold) {
      const rem = ((pl.clock_hold_rem_ms || 0) / 1000).toFixed(1);
      els.clockHoldBadge.textContent = `HOLDING · ${rem}s`;
      els.clockHoldBadge.className = "accent-amber";
    } else if (holdSec > 0) {
      els.clockHoldBadge.textContent = `ARMED · ${holdSec}s`;
      els.clockHoldBadge.className = "accent-cyan";
    } else {
      els.clockHoldBadge.textContent = "DISABLED";
      els.clockHoldBadge.className = "";
    }

    // H3: Zero-Disk-Write & Read-Only RootFS
    currentZeroWrite = Boolean(stg.zero_disk_write);
    currentRootRO = Boolean(stg.root_read_only);
    els.btnZeroWrite.classList.toggle("active", currentZeroWrite);
    els.btnZeroWrite.textContent = currentZeroWrite ? "RAM-ONLY: ON" : "RAM-ONLY: OFF";
    const fsMode = currentRootRO ? "RO APPLIANCE" : "RW";
    els.storageVal.textContent = `${stg.rootfs_type || "fs"} (${fsMode}) · Writes:${stg.flash_writes || 0} Skip:${stg.skipped_writes || 0}`;
    els.btnCommitFlash.classList.toggle("dirty", Boolean(stg.dirty_in_ram));
    els.btnCommitFlash.textContent = stg.dirty_in_ram ? "COMMIT FLASH *" : "COMMIT FLASH";
    els.btnToggleRo.textContent = currentRootRO ? "UNLOCK RW" : "LOCK RO";
  }

  function renderStatus(s) {
    if (els.appVersion) {
      const rawVer = (s.version || "dev").trim();
      els.appVersion.textContent = rawVer === "dev" || rawVer.startsWith("v") ? rawVer : `v${rawVer}`;
    }
    if (els.appUptime) {
      const svcUp = fmtUptime(s.uptime_sec || 0);
      els.appUptime.textContent = `UP ${svcUp}`;
      els.appUptime.title = s.host_uptime_sec > 0
        ? `Аптайм sdm-ctl: ${svcUp} · Аптайм ОС: ${fmtUptime(s.host_uptime_sec)}`
        : `Аптайм sdm-ctl: ${svcUp}`;
    }

    const alsa = s.alsa || {};
    const st = alsa.state || "CLOSED";
    const mode = classifyStreamMode(s);

    els.modePill.textContent = mode.pill;
    els.modePill.className = `mode-pill mode-${mode.kind}`;
    els.profileTag.textContent = `DSD PROFILE: ${s.dsd_mode === "dop" ? "DoP (DSD over PCM)" : "NATIVE DSD"}`;

    els.heroRateMain.textContent = mode.rateMain;
    els.heroRateMain.className = `hero-rate mono is-${mode.kind}`;
    els.heroRateSub.textContent = mode.rateSub;

    els.heroFormat.textContent = `FMT: ${alsa.format || "—"}`;
    els.heroRawRate.textContent = `ALSA: ${alsa.rate ? `${alsa.rate} Hz` : "—"}`;
    els.heroChannels.textContent = `CH: ${alsa.channels || "—"}`;
    const activeIO = (s.player && s.player.io_mode) || s.io_mode || "rw";
    const ioLabel = activeIO === "mmap_slice" ? "MICRO-SLICE 1ms" : activeIO.toUpperCase();
    els.heroIoMode.textContent = `IO: ${ioLabel}`;
    els.heroDacHw.textContent = s.dac ? `hw:CARD=${s.dac.id},DEV=0` : "hw:CARD=—";

    els.pathInput.textContent = s.input_path || "—";
    els.pathOutput.textContent = s.output_path || "—";

    if (s.player && s.player.clock_hold) {
      els.alsaStateBadge.textContent = "HOLD";
      els.alsaStateBadge.className = "oled-badge badge-airplay";
    } else if (st === "RUNNING") {
      els.alsaStateBadge.textContent = "RUNNING";
      els.alsaStateBadge.className = "oled-badge badge-running";
    } else if (st === "XRUN") {
      els.alsaStateBadge.textContent = "XRUN";
      els.alsaStateBadge.className = "oled-badge badge-xrun";
    } else if (st === "CLOSED") {
      els.alsaStateBadge.textContent = "IDLE";
      els.alsaStateBadge.className = "oled-badge badge-idle";
    } else {
      els.alsaStateBadge.textContent = st;
      els.alsaStateBadge.className = "oled-badge badge-airplay";
    }

    // 4-Source Pipeline status
    const src = s.active_source || "idle";
    const pl = s.player || {};
    const apMeta = s.airplay_meta || {};
    const sdmInfo = s.sdmlink_info || {};

    els.playerState.textContent = pl.state || "stop";
    els.upnpRenderer.textContent = s.upnp_renderer || "—";
    els.slimStatus.textContent = s.slimproto_status || "—";
    els.airplayStatus.textContent = s.airplay_status || "—";
    els.sdmlinkStatus.textContent = s.sdmlink_status || "—";
    els.sdmlinkPkts.textContent = String(sdmInfo.packets || 0);

    if (!slimInputInitialized && document.activeElement !== els.slimServerInput) {
      els.slimServerInput.value = s.slimproto_server || "";
      slimInputInitialized = true;
    }

    const upnpTrack = src === "upnp" ? (pl.title || pl.uri || "") : "";
    if (pl.error && src === "upnp") {
      els.playerTrack.textContent = `Ошибка: ${pl.error}`;
    } else if (upnpTrack) {
      const timeTag = pl.elapsed > 0 ? ` · ${fmtSec(pl.elapsed)}` : "";
      els.playerTrack.textContent = `${upnpTrack}${timeTag}`;
    } else {
      els.playerTrack.textContent = "DFF / DSF / FLAC / WAV / AIFF / LPCM";
    }

    const apTrack = [apMeta.artist, apMeta.title].filter(Boolean).join(" — ");
    els.airplaySub.textContent = src === "airplay"
      ? (apTrack ? `[${apMeta.codec || "ALAC"}] ${apTrack}` : "Активная сессия AirPlay → ALSA")
      : "Ожидание AirPlay сессии (ALAC / PCM)";

    els.sdmlinkSub.textContent = sdmInfo.active
      ? `[${(sdmInfo.transport || "tcp").toUpperCase()}] ${sdmInfo.stream_name || sdmInfo.client} · retx:${sdmInfo.retransmits || 0} crc:${sdmInfo.crc_errors || 0}`
      : "Isochronous UDP (1360B MTU) · Raw PCM/DSD512";

    els.nodeUpnp.className = "pipe-node" + (src === "upnp" ? " active-upnp" : "");
    els.nodeSlim.className = "pipe-node" + (src === "slimproto" ? " active-slimproto" : "");
    els.nodeAirplay.className = "pipe-node" + (src === "airplay" ? " active-airplay" : "");
    els.nodeSdmlink.className = "pipe-node" + (src === "sdmlink" ? " active-sdmlink" : "");

    els.upnpPill.textContent = src === "upnp" ? "ACTIVE" : "STANDBY";
    els.upnpPill.className = "pipe-state" + (src === "upnp" ? " on-upnp" : "");
    els.slimPill.textContent = src === "slimproto" ? "ACTIVE" : "STANDBY";
    els.slimPill.className = "pipe-state" + (src === "slimproto" ? " on-slimproto" : "");
    els.airplayPill.textContent = src === "airplay" ? "ACTIVE" : "STANDBY";
    els.airplayPill.className = "pipe-state" + (src === "airplay" ? " on-airplay" : "");
    els.sdmlinkPill.textContent = src === "sdmlink" ? "ACTIVE" : "STANDBY";
    els.sdmlinkPill.className = "pipe-state" + (src === "sdmlink" ? " on-sdmlink" : "");

    const ownerMeta = {
      upnp: { hero: "UPnP DMR", hCls: "badge-upnp", lock: "LOCKED: UPnP", lCls: "on-upnp" },
      slimproto: { hero: "MUSIC ASST", hCls: "badge-slimproto", lock: "LOCKED: SLIMPROTO", lCls: "on-slimproto" },
      airplay: { hero: "AIRPLAY", hCls: "badge-airplay", lock: "LOCKED: AIRPLAY", lCls: "on-airplay" },
      sdmlink: { hero: "SDM-LINK", hCls: "badge-sdmlink", lock: "LOCKED: SDM-LINK", lCls: "on-sdmlink" },
      testbench: { hero: "TESTBENCH", hCls: "badge-testbench", lock: "LOCKED: TESTBENCH", lCls: "on-testbench" },
      idle: { hero: "FREE", hCls: "badge-idle", lock: "FREE", lCls: "" },
    }[src] || { hero: "FREE", hCls: "badge-idle", lock: "FREE", lCls: "" };

    els.heroOwnerBadge.textContent = ownerMeta.hero;
    els.heroOwnerBadge.className = `oled-badge ${ownerMeta.hCls}`;
    els.dacLockPill.textContent = ownerMeta.lock;
    els.dacLockPill.className = `pipe-state ${ownerMeta.lCls}`.trim();

    if (s.dac) {
      els.dacName.textContent = s.dac.name || s.dac.id;
      const dsdCap = s.dac.supports_dsd ? "Native DSD" : "PCM/DoP";
      const maxRate = s.dac.max_sample_rate ? `${(s.dac.max_sample_rate / 1000).toFixed(1)} kHz` : "";
      els.dacMeta.textContent = `hw:CARD=${s.dac.id},DEV=0 · ${dsdCap}${maxRate ? " · " + maxRate : ""}`;
    } else {
      els.dacName.textContent = "USB-ЦАП не обнаружен";
      els.dacMeta.textContent = "Подключите UAC2 ЦАП и нажмите Rescan DAC";
    }

    updateDACSelector(s);

    // Buffer numbers & XRUN
    const pct = Number(alsa.buffer_fill_pct || 0);
    els.bufferFill.style.width = `${Math.min(100, Math.max(0, pct)).toFixed(1)}%`;
    els.bufferFill.className = "buffer-fill" + (st === "RUNNING" && pct < 15 ? " low" : "");
    els.bufferPct.textContent = `${pct.toFixed(1)}%`;
    els.bufferFrames.textContent = `${alsa.delay || 0} / ${alsa.buffer_size || 0}`;
    els.alsaPeriod.textContent = String(alsa.period_size || 0);

    const xruns = Number(alsa.xrun_count || 0);
    els.xrunCount.textContent = String(xruns);
    els.xrunCount.className = "xrun-num mono" + (xruns > 0 ? " nonzero" : "");

    els.inputBtns.forEach((b) => b.classList.toggle("active", b.dataset.input === (s.input_mode || "auto")));
    els.btnModeNative.classList.toggle("active", s.dsd_mode === "native");
    els.btnModeDop.classList.toggle("active", s.dsd_mode === "dop");
    els.bufBtns.forEach((b) => b.classList.toggle("active", b.dataset.preset === (s.buffer_preset || "balanced")));
    els.ioBtns.forEach((b) => b.classList.toggle("active", b.dataset.io === (s.io_mode || "rw")));

    const locked = s.bit_perfect_lock !== false;
    const mixer = s.mixer || { available: false, volume: 100, muted: false };
    currentBitPerfectLock = locked;
    currentMuted = Boolean(mixer.muted);

    els.btnBpLock.classList.toggle("active", locked);
    els.btnBpLock.textContent = locked ? "BIT-PERFECT LOCK · 100%" : "UAC2 HW VOLUME · UNLOCKED";

    const canControl = !locked && mixer.available;
    els.volumeSlider.disabled = !canControl;
    els.btnMute.disabled = !canControl || !mixer.mute_control;
    els.btnMute.classList.toggle("is-muted", canControl && currentMuted);
    els.btnMute.textContent = currentMuted ? "MUTED" : "MUTE";

    const displayVol = locked ? 100 : (mixer.volume ?? 100);
    if (!isDraggingVolume) {
      els.volumeSlider.value = String(displayVol);
    }
    els.volumeVal.textContent = `${displayVol}%`;

    if (locked) {
      els.mixerHint.textContent = mixer.available
        ? `Микшер ЦАП (${mixer.volume_control || mixer.mute_control}): зафиксирован на 100%`
        : "Bit-Perfect Lock активен (ЦАП без UAC2 микшера)";
    } else if (mixer.available) {
      els.mixerHint.textContent = `Контрол ЦАП: ${mixer.volume_control || "—"}`;
    } else {
      els.mixerHint.textContent = "Этот USB-ЦАП не предоставляет UAC2 аппаратный микшер";
    }

    renderDeterminism(s.determinism);
    renderApplianceAndUSB(s);
    pushTelemetryHistory(alsa, s.determinism, pl);
  }

  function getRecentURLs() {
    try {
      const parsed = JSON.parse(localStorage.getItem(RECENT_URLS_KEY) || "[]");
      return Array.isArray(parsed) ? parsed.slice(0, MAX_RECENT_URLS) : [];
    } catch {
      return [];
    }
  }

  function saveRecentURL(url) {
    const list = [url, ...getRecentURLs().filter((item) => item !== url)].slice(0, MAX_RECENT_URLS);
    localStorage.setItem(RECENT_URLS_KEY, JSON.stringify(list));
    renderRecentURLs();
  }

  function renderRecentURLs() {
    const list = getRecentURLs();
    els.recentDatalist.innerHTML = "";
    els.recentChips.innerHTML = "";
    list.forEach((url) => {
      const opt = document.createElement("option");
      opt.value = url;
      els.recentDatalist.appendChild(opt);
      const chip = document.createElement("button");
      chip.type = "button";
      chip.className = "chip mono";
      chip.textContent = url;
      chip.title = url;
      chip.addEventListener("click", () => { els.streamUrl.value = url; });
      els.recentChips.appendChild(chip);
    });
  }

  function connectTelemetry() {
    const es = new EventSource("/api/v1/ws/telemetry");
    es.onopen = () => {
      els.sseDot.className = "led led-on";
      els.sseLabel.textContent = "LIVE · 250ms";
    };
    es.addEventListener("telemetry", (ev) => {
      try {
        renderStatus(JSON.parse(ev.data));
      } catch (err) {
        console.error("Failed to parse telemetry event", err);
      }
    });
    es.onerror = () => {
      els.sseDot.className = "led led-off";
      els.sseLabel.textContent = "RECONNECTING...";
    };
  }

  // Event Handlers
  if (els.btnJitterFrames) {
    els.btnJitterFrames.addEventListener("click", () => setJitterUnit("frames"));
  }
  if (els.btnJitterMs) {
    els.btnJitterMs.addEventListener("click", () => setJitterUnit("ms"));
  }

  els.btnSlimSave.addEventListener("click", async () => {
    const server = els.slimServerInput.value.trim();
    try {
      await apiPost("/slimproto/server", { server });
      showToast(server ? `Music Assistant / LMS: ${server}` : "Music Assistant: авто-поиск UDP :3483");
    } catch (err) {
      showToast(`Ошибка сохранения SlimProto: ${err.message}`, true);
    }
  });

  els.btnResetScope.addEventListener("click", async () => {
    try {
      await apiPost("/scope/reset");
      scopeHistory.length = 0;
      showToast("Статистика RT Scope и USB сброшена");
    } catch (err) {
      showToast(`Ошибка сброса Scope: ${err.message}`, true);
    }
  });

  els.btnDarkGate.addEventListener("click", async () => {
    const next = !currentDarkGate;
    try {
      await apiPost("/appliance/config", { dark_gate: next });
      showToast(next ? "Dark Gate + C-State Lock + Core Shield включены" : "Dark-Hardware Gate отключён");
    } catch (err) {
      showToast(`Ошибка Dark-Hardware Gate: ${err.message}`, true);
    }
  });

  els.btnQuietPhy.addEventListener("click", async () => {
    const next = !currentQuietPhy;
    try {
      await apiPost("/appliance/config", { quiet_phy: next });
      showToast(next ? "Quiet-PHY 802.3az EEE отключён (LPI-free Ethernet)" : "Quiet-PHY возвращён к настройкам ОС");
    } catch (err) {
      showToast(`Ошибка Quiet-PHY: ${err.message}`, true);
    }
  });

  els.btnAltsetGuard.addEventListener("click", async () => {
    const next = !currentAltsetGuard;
    try {
      await apiPost("/appliance/config", { altset_guard: next });
      showToast(next ? "DSD/PCM Altset Guard включён (15ms 0x69 + 25ms settle)" : "DSD/PCM Altset Guard отключён");
    } catch (err) {
      showToast(`Ошибка Altset Guard: ${err.message}`, true);
    }
  });

  els.btnGcFreeze.addEventListener("click", async () => {
    const next = !currentGcFreeze;
    try {
      await apiPost("/appliance/config", { gc_freeze: next });
      showToast(next ? "Go GC Freeze включён (STW=0 в headless-режиме)" : "Go GC Freeze отключён");
    } catch (err) {
      showToast(`Ошибка GC Freeze: ${err.message}`, true);
    }
  });

  els.holdBtns.forEach((btn) => {
    btn.addEventListener("click", async () => {
      const sec = Number(btn.dataset.hold);
      try {
        await apiPost("/appliance/config", { clock_hold_sec: sec });
        showToast(sec > 0 ? `DAC PLL Clock-Hold: ${sec} сек` : "DAC PLL Clock-Hold отключён");
      } catch (err) {
        showToast(`Ошибка Clock-Hold: ${err.message}`, true);
      }
    });
  });

  els.btnZeroWrite.addEventListener("click", async () => {
    const next = !currentZeroWrite;
    try {
      await apiPost("/appliance/config", { zero_disk_write: next });
      showToast(next ? "Zero-Disk-Write: изменения только в RAM" : "Zero-Disk-Write отключён (авто-сохранение)");
    } catch (err) {
      showToast(`Ошибка Zero-Disk-Write: ${err.message}`, true);
    }
  });

  els.btnCommitFlash.addEventListener("click", async () => {
    try {
      await apiPost("/appliance/commit");
      showToast("Настройки атомарно записаны на флеш");
    } catch (err) {
      showToast(`Ошибка записи на флеш: ${err.message}`, true);
    }
  });

  els.btnToggleRo.addEventListener("click", async () => {
    const wantRO = !currentRootRO;
    try {
      await apiPost("/appliance/rootfs", { read_only: wantRO });
      showToast(wantRO ? "RootFS переведена в Read-Only Appliance (защита от выключения)" : "RootFS переведена в Read-Write");
    } catch (err) {
      showToast(`Ошибка переключения RootFS: ${err.message}`, true);
    }
  });

  els.tbLevel.addEventListener("input", () => {
    els.tbLevelVal.textContent = `${Number(els.tbLevel.value).toFixed(1)} dBFS`;
  });

  els.tbSignal.addEventListener("change", () => {
    const isDSD = els.tbSignal.value === "dsd_silence" || els.tbSignal.value === "dsd_tone";
    const curRate = Number(els.tbRate.value);
    if (isDSD && curRate < 2822400) {
      els.tbRate.value = "2822400";
    } else if (!isDSD && curRate >= 2822400) {
      els.tbRate.value = "48000";
    }
  });

  els.btnTbStart.addEventListener("click", async () => {
    const payload = {
      signal: els.tbSignal.value,
      freq_hz: Number(els.tbFreq.value) || 1000,
      level_db: Number(els.tbLevel.value),
      sample_rate: Number(els.tbRate.value),
      channel_mode: els.tbChannel.value,
    };
    try {
      await apiPost("/testbench/start", payload);
      showToast(`Testbench запущен: ${payload.signal}`);
    } catch (err) {
      showToast(`Ошибка генератора: ${err.message}`, true);
    }
  });

  els.btnTbStop.addEventListener("click", async () => {
    try {
      await apiPost("/testbench/stop");
      showToast("Генератор остановлен");
    } catch (err) {
      showToast(`Ошибка остановки: ${err.message}`, true);
    }
  });

  els.btnTbSweep.addEventListener("click", async () => {
    els.btnTbSweep.disabled = true;
    els.btnTbSweep.textContent = "Sweeping...";
    try {
      const res = await apiPost("/testbench/sweep");
      const rows = Array.isArray(res.results) ? res.results : [];
      els.sweepTbody.innerHTML = "";
      rows.forEach((r) => {
        const tr = document.createElement("tr");
        const statusCls = r.ok ? "sweep-ok" : "sweep-fail";
        const statusTxt = r.ok ? "PASS" : `FAIL (${r.error || "err"})`;
        tr.innerHTML = `<td>${r.label}</td><td>${r.format || "—"}</td><td>${r.lock_ms.toFixed(1)} ms</td><td class="${statusCls}">${statusTxt}</td>`;
        els.sweepTbody.appendChild(tr);
      });
      els.sweepContainer.style.display = "block";
      const okCnt = rows.filter((r) => r.ok).length;
      showToast(`DAC Sweep завершён: ${okCnt} / ${rows.length} частот OK`);
    } catch (err) {
      showToast(`Ошибка DAC Sweep: ${err.message}`, true);
    } finally {
      els.btnTbSweep.disabled = false;
      els.btnTbSweep.textContent = "Auto Rate Sweep";
    }
  });

  els.btnSelectDac.addEventListener("click", async () => {
    const cardID = els.dacSelect.value;
    if (!cardID) return;
    try {
      const res = await apiPost("/hardware/select", { card_id: cardID });
      bufHistory.length = 0;
      jitterHistory.length = 0;
      scopeHistory.length = 0;
      prevDelay = null;
      prevRate = null;
      peakJitter = 0;
      peakJitterMs = 0;
      showToast(`Активный ЦАП: ${res.dac ? res.dac.name : cardID}`);
    } catch (err) {
      showToast(`Ошибка выбора ЦАП: ${err.message}`, true);
    }
  });

  els.inputBtns.forEach((btn) => {
    btn.addEventListener("click", async () => {
      const mode = btn.dataset.input;
      try {
        await apiPost("/input", { input_mode: mode });
        showToast(`Вход (Input): ${mode.toUpperCase()}`);
      } catch (err) {
        showToast(`Ошибка выбора входа: ${err.message}`, true);
      }
    });
  });

  [els.btnModeNative, els.btnModeDop].forEach((btn) => {
    btn.addEventListener("click", async () => {
      const mode = btn.dataset.mode;
      try {
        await apiPost("/mode", { dsd_mode: mode });
        showToast(`Режим DSD: ${mode === "native" ? "Native DSD" : "DoP"}`);
      } catch (err) {
        showToast(`Ошибка смены режима: ${err.message}`, true);
      }
    });
  });

  els.bufBtns.forEach((btn) => {
    btn.addEventListener("click", async () => {
      const preset = btn.dataset.preset;
      try {
        await apiPost("/audio/config", { buffer_preset: preset });
        showToast(`Буфер ALSA: ${preset.toUpperCase()}`);
      } catch (err) {
        showToast(`Ошибка настройки буфера: ${err.message}`, true);
      }
    });
  });

  els.ioBtns.forEach((btn) => {
    btn.addEventListener("click", async () => {
      const ioMode = btn.dataset.io;
      try {
        await apiPost("/audio/config", { io_mode: ioMode });
        showToast(`ALSA I/O: ${ioMode.toUpperCase()}`);
      } catch (err) {
        showToast(`Ошибка смены I/O: ${err.message}`, true);
      }
    });
  });

  els.btnBpLock.addEventListener("click", async () => {
    const nextLock = !currentBitPerfectLock;
    try {
      await apiPost("/volume", { bit_perfect_lock: nextLock });
      showToast(nextLock ? "Bit-Perfect Lock включён (100%)" : "Аппаратная громкость UAC2 разблокирована");
    } catch (err) {
      showToast(`Ошибка переключения Lock: ${err.message}`, true);
    }
  });

  els.volumeSlider.addEventListener("pointerdown", () => { isDraggingVolume = true; });
  els.volumeSlider.addEventListener("pointerup", () => { isDraggingVolume = false; });
  els.volumeSlider.addEventListener("input", () => {
    els.volumeVal.textContent = `${els.volumeSlider.value}%`;
  });
  els.volumeSlider.addEventListener("change", async () => {
    isDraggingVolume = false;
    const vol = Number(els.volumeSlider.value);
    try {
      await apiPost("/volume", { volume: vol });
    } catch (err) {
      showToast(`Ошибка громкости: ${err.message}`, true);
    }
  });

  els.btnMute.addEventListener("click", async () => {
    try {
      await apiPost("/volume", { mute: !currentMuted });
    } catch (err) {
      showToast(`Ошибка Mute: ${err.message}`, true);
    }
  });

  els.btnRelease.addEventListener("click", async () => {
    try {
      await apiPost("/release");
      showToast("Аудиоустройство освобождено");
    } catch (err) {
      showToast(`Ошибка освобождения: ${err.message}`, true);
    }
  });

  els.btnRescan.addEventListener("click", async () => {
    try {
      const res = await apiPost("/hardware/rescan");
      showToast(`Обнаружен ЦАП: ${res.dac ? res.dac.name : "OK"}`);
    } catch (err) {
      showToast(`Сканирование не удалось: ${err.message}`, true);
    }
  });

  els.btnResetXRun.addEventListener("click", async () => {
    try {
      await apiPost("/telemetry/xrun/reset");
      showToast("Счётчик XRUN сброшен");
    } catch (err) {
      showToast(`Ошибка сброса XRUN: ${err.message}`, true);
    }
  });

  els.playForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const url = els.streamUrl.value.trim();
    if (!url) return;
    saveRecentURL(url);
    try {
      await apiPost("/play", { url });
      showToast("Воспроизведение запущено");
    } catch (err) {
      showToast(`Ошибка запуска: ${err.message}`, true);
    }
  });

  els.btnStop.addEventListener("click", async () => {
    try {
      await apiPost("/stop");
      showToast("Воспроизведение остановлено");
    } catch (err) {
      showToast(`Ошибка остановки: ${err.message}`, true);
    }
  });

  window.addEventListener("resize", () => {
    drawBufferChart();
    drawJitterChart();
    drawScopeChart();
  });

  updateJitterReadouts();
  renderRecentURLs();
  fetch("/api/v1/status")
    .then((r) => r.json())
    .then(renderStatus)
    .catch(() => {});
  connectTelemetry();
})();
