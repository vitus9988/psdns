// psdns control panel — frontend logic. Talks to the Wails-bound Go App, which
// is exposed at window.go.gui.App (or window.go.main.App). When neither exists
// (e.g. opened directly in a browser for design preview) a mock backend keeps
// the UI fully interactive.

(function () {
  "use strict";

  // ---- backend binding (tolerant of namespace) + browser-preview mock --------
  function realApp() {
    const go = window.go || {};
    return (go.gui && go.gui.App) || (go.main && go.main.App) || null;
  }

  let mockAutostart = {
    supported: true, enabled: false, blockedByOs: false,
    autoProtectOnBoot: true, initialMode: "proxy", needsAdminOnBoot: false, notice: "",
  };

  const mock = {
    Version: async () => "dev (preview)",
    GetConfig: async () => ({
      dohUrl: "https://1.1.1.1/dns-query", dohBootstrap: "",
      dohFallbacks: "", dohHedgeDelay: "250ms",
      dnsListen: "127.0.0.1:53", proxyListen: "127.0.0.1:8080",
      socksListen: "127.0.0.1:1080", frag: "split", fragDelay: "0s", timeout: "10s",
      setSystemProxy: true, proxyBypass: "",
    }),
    GetStatus: async () => ({ running: false, mode: "proxy", listeners: [] }),
    Start: async (m) => ({
      running: true, mode: m,
      listeners: [
        { kind: "http", addr: "127.0.0.1:8080", up: true },
        { kind: "socks", addr: "127.0.0.1:1080", up: true },
      ],
    }),
    Stop: async () => ({ running: false, mode: "", listeners: [] }),
    SetConfig: async (c) => ({ config: c, warnings: [] }),
    CheckUpdate: async () => ({ current: "dev", latest: "", newer: false }),
    ApplyUpdate: async () => { throw "업데이트 자동 설치는 곧 제공될 예정이에요."; },
    SystemProxySupported: async () => true,
    GetAutostart: async () => ({ ...mockAutostart }),
    SetAutostart: async (on) => { mockAutostart = { ...mockAutostart, enabled: !!on, blockedByOs: false, notice: "" }; return { ...mockAutostart }; },
    SetAutoProtectOnBoot: async (on) => { mockAutostart = { ...mockAutostart, autoProtectOnBoot: !!on }; return { ...mockAutostart }; },
    StartupNotice: async () => "",
    Quit: async () => {},
  };

  const app = realApp() || mock;
  const rt = window.runtime || null;

  // macOS uses TitleBarHiddenInset() (traffic lights inset over the webview).
  // Tag the document root synchronously so CSS reserves top drag-bar clearance
  // above the appbar without affecting Windows/Linux or browser previews.
  if (realApp()) {
    if (/Mac/i.test((navigator.platform || "") + " " + (navigator.userAgent || ""))) {
      document.documentElement.classList.add("is-macos");
    } else if (rt && rt.Environment) {
      rt.Environment().then((env) => {
        if (env && env.platform === "darwin") {
          document.documentElement.classList.add("is-macos");
        }
      }).catch(() => {});
    }
  }

  // ---- state -----------------------------------------------------------------
  let ui = null;            // current UIConfig (editable while stopped)
  let mode = "proxy";       // selected run mode
  let running = false;
  let lastState = null;     // last supervisor State
  let lastFrag = "split";   // remembered SNI strategy
  let latestUpdate = null;  // last CheckResult with newer=true
  let autostart = null;     // last AutostartState from backend

  // ---- helpers ---------------------------------------------------------------
  const $ = (id) => document.getElementById(id);
  const usesDNS = (m) => m === "resolve" || m === "run";
  const usesProxy = (m) => m === "proxy" || m === "run";
  const errMessage = (e) => String((e && e.message) || e);
  const ADVANCED_FIELDS = [
    ["fProxyBypass", "proxyBypass"],
    ["fDoh", "dohUrl"],
    ["fBootstrap", "dohBootstrap"],
    ["fDohFallbacks", "dohFallbacks"],
    ["fDohHedgeDelay", "dohHedgeDelay"],
    ["fFragDelay", "fragDelay"],
    ["fTimeout", "timeout"],
    ["fHttp", "proxyListen"],
    ["fSocks", "socksListen"],
    ["fDns", "dnsListen"],
  ];
  const hostOf = (addr) => {
    if (!addr) return addr;
    const i = addr.lastIndexOf(":");
    return i > 0 ? addr.slice(0, i) : addr;
  };

  // Toasts show one after another instead of clobbering each other: a
  // port-fallback notice and a sysproxy notice can arrive back-to-back on a
  // single Start, and both must reach the user.
  const toastQueue = [];
  let toastShowing = false;
  function toast(msg) {
    toastQueue.push(msg);
    if (!toastShowing) nextToast();
  }
  function nextToast() {
    const t = $("toast");
    const msg = toastQueue.shift();
    if (msg === undefined) {
      toastShowing = false;
      t.hidden = true;
      return;
    }
    toastShowing = true;
    t.textContent = msg;
    t.hidden = false;
    setTimeout(nextToast, 1800);
  }

  // The sysproxy skip/failure reason outlives the toast stream: it explains why
  // protection is on while the OS proxy was left alone, so it stays visible
  // until dismissed, superseded, or the next Start/apply clears it.
  function showSysProxyNotice(msg, title) {
    const t = $("sysProxyBannerTitle");
    if (t) t.textContent = title || "시스템 프록시 자동 설정 안내";
    $("sysProxyBannerSub").textContent = msg || "";
    $("sysProxyBanner").hidden = false;
  }
  function clearSysProxyNotice() { $("sysProxyBanner").hidden = true; }

  function showError(msg) {
    const el = $("listenerErr");
    el.textContent = msg;
    el.hidden = !msg;
  }
  function clearError() { showError(""); }

  function showWarnings(warns) {
    const box = $("warnBox");
    if (warns && warns.length) {
      box.textContent = warns.join("\n");
      box.hidden = false;
    } else {
      box.hidden = true;
    }
  }

  async function copyText(text) {
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
        return true;
      }
    } catch (e) { /* fall through */ }
    try {
      const ta = document.createElement("textarea");
      ta.value = text; ta.style.position = "fixed"; ta.style.opacity = "0";
      document.body.appendChild(ta); ta.select();
      const ok = document.execCommand("copy");
      document.body.removeChild(ta);
      return ok;
    } catch (e) { return false; }
  }

  function openURL(url) {
    if (!url) return;
    if (rt && rt.BrowserOpenURL) rt.BrowserOpenURL(url);
    else window.open(url, "_blank");
  }

  // ---- rendering -------------------------------------------------------------
  function render() {
    renderMode();
    renderSNI();
    renderSysProxy();
    renderAutostart();
    renderConn();
    renderAdvanced();
    renderStatus();
    setControlsEnabled(!running);
  }

  function renderStatus() {
    const badge = $("statusBadge"), badgeText = $("statusBadgeText");
    const title = $("heroTitle"), sub = $("heroSub");
    const btn = $("powerBtn"), btnText = $("powerBtnText"), icon = btn.querySelector(".btn__icon");

    const failed = (lastState && lastState.listeners || []).filter((l) => l.err);

    if (!running) {
      badge.className = "badge badge--off"; badgeText.textContent = "꺼짐";
      title.textContent = "지금은 꺼져 있어요";
      sub.textContent = "켜면 차단된 사이트에 다시 들어갈 수 있어요";
      btn.classList.remove("is-on"); btnText.textContent = "보호 시작하기"; icon.textContent = "▶";
      clearError();
      return;
    }

    btn.classList.add("is-on"); btnText.textContent = "중지하기"; icon.textContent = "■";

    if (failed.length) {
      badge.className = "badge badge--err"; badgeText.textContent = "일부 실패";
      title.textContent = "일부 기능을 못 켰어요";
      sub.textContent = "아래 안내를 확인해 주세요";
      showError(failed.map((l) => l.err).join("\n"));
    } else {
      badge.className = "badge badge--on"; badgeText.textContent = "정상 작동 중";
      title.textContent = "보호하고 있어요";
      sub.textContent = mode === "resolve"
        ? "시스템 DNS 차단을 우회하고 있어요"
        : "이제 막혀 있던 사이트도 열어 볼 수 있어요";
      clearError();
    }
  }

  function renderMode() {
    document.querySelectorAll("#modeSeg .segment__btn").forEach((b) => {
      const on = b.dataset.mode === mode;
      b.classList.toggle("is-active", on);
      b.setAttribute("aria-checked", on ? "true" : "false");
    });
    const hints = {
      proxy: "이 방법을 추천해요. 따로 권한이 필요 없어요",
      resolve: "컴퓨터 전체에 적용돼요. 켤 때 관리자 권한이 필요할 수 있어요",
      run: "프록시와 시스템 DNS를 함께 켜요",
    };
    $("modeHint").textContent = hints[mode] || "";
    $("sniNote").hidden = mode !== "resolve";
  }

  function renderSNI() {
    const on = ui && ui.frag && ui.frag !== "none";
    const sw = $("sniToggle");
    sw.setAttribute("aria-checked", on ? "true" : "false");
    $("sniMethods").hidden = !on;
    document.querySelectorAll("#sniMethods .chip").forEach((c) => {
      c.classList.toggle("is-active", on && c.dataset.frag === ui.frag);
    });
  }

  function renderSysProxy() {
    // Default on: an unset value (older config) reads as enabled.
    const on = !ui || ui.setSystemProxy !== false;
    $("sysProxyToggle").setAttribute("aria-checked", on ? "true" : "false");
  }

  function renderAutostart() {
    const card = $("autostartCard");
    if (!card) return;
    if (!autostart || !autostart.supported) {
      card.hidden = true;
      return;
    }
    card.hidden = false;
    const on = !!autostart.enabled;
    const autoProtect = autostart.autoProtectOnBoot !== false;
    $("autostartToggle").setAttribute("aria-checked", on ? "true" : "false");
    $("autostartSub").hidden = !on;
    $("autoProtectToggle").setAttribute("aria-checked", autoProtect ? "true" : "false");

    const hint = $("autostartHint");
    if (on) {
      if (autoProtect && autostart.needsAdminOnBoot) {
        hint.textContent = "자동 실행 시 가장 강력한 설정('둘 다' · '강력' · 시스템 프록시)이 선택돼요. macOS에서는 로그인 후 Touch ID 또는 관리자 암호 확인이 1회 필요해요.";
      } else if (autoProtect) {
        hint.textContent = "로그인하면 트레이에서 가장 강력한 설정('둘 다' · '강력' · 시스템 프록시)으로 바로 보호를 시작해요.";
      } else {
        hint.textContent = "자동 실행 시 가장 강력한 설정('둘 다' · '강력' · 시스템 프록시)이 미리 선택된 상태로 창이 열려요.";
      }
      hint.hidden = false;
    } else {
      hint.textContent = "";
      hint.hidden = true;
    }

    const notice = $("autostartNotice");
    if (autostart.notice) {
      notice.textContent = autostart.notice;
      notice.hidden = false;
    } else {
      notice.textContent = "";
      notice.hidden = true;
    }
  }

  function renderConn() {
    if (!ui) return;
    const card = $("connCard");
    const proxyRow = $("httpAddr").closest(".addr");
    const socksRow = $("socksAddr").closest(".addr");
    const dnsHint = $("dnsHint");
    const howto = card.querySelector(".howto");

    // Prefer live listener addresses when running.
    const byKind = {};
    (lastState && lastState.listeners || []).forEach((l) => { byKind[l.kind] = l.addr; });

    $("httpAddr").textContent = byKind.http || ui.proxyListen;
    $("socksAddr").textContent = byKind.socks || ui.socksListen;
    $("dnsHintText").textContent = "컴퓨터의 DNS 서버를 " + hostOf(ui.dnsListen) + " 로 바꿔 주세요";

    const proxyish = usesProxy(mode);
    const dnsish = usesDNS(mode);
    proxyRow.hidden = !proxyish;
    socksRow.hidden = !proxyish;
    howto.hidden = !proxyish;
    dnsHint.hidden = !dnsish;
    // The DNS change is the user's to make and the user's to undo — psdns cannot
    // revert it — so say so next to the instruction, not only after they stop.
    $("dnsRevertHint").hidden = !dnsish;

    card.classList.toggle("is-dim", !running);
  }

  function renderAdvanced() {
    if (!ui) return;
    for (const [id, key] of ADVANCED_FIELDS) {
      $(id).value = ui[key] || "";
    }
  }

  function setControlsEnabled(on) {
    // These are <button>s, so the disabled attribute alone blocks interaction
    // and focus; the muted look is supplied by CSS ([disabled] rules).
    document.querySelectorAll("#modeSeg .segment__btn, #sniToggle, #sysProxyToggle, #sniMethods .chip")
      .forEach((el) => { el.toggleAttribute("disabled", !on); });
    document.querySelectorAll("#advanced input")
      .forEach((el) => { el.disabled = !on; });
  }

  // ---- config persistence ----------------------------------------------------
  function readAdvancedInto(c) {
    for (const [id, key] of ADVANCED_FIELDS) {
      c[key] = $(id).value.trim();
    }
  }

  async function persist() {
    try {
      const res = await app.SetConfig(ui);
      ui = res.config || ui;
      showWarnings(res.warnings);
      clearError();
      if (app.GetAutostart) {
        try {
          autostart = await app.GetAutostart();
          renderAutostart();
        } catch (_) { /* ignore */ }
      }
      return true;
    } catch (e) {
      showError(errMessage(e));
      return false;
    }
  }

  // ---- actions ---------------------------------------------------------------
  async function togglePower() {
    const btn = $("powerBtn");
    btn.disabled = true;
    const stoppingMode = mode;
    try {
      if (!running) {
        if (!(await persist())) { return; }
        clearSysProxyNotice(); // a fresh Start reports its own sysproxy outcome
        $("heroTitle").textContent = usesDNS(mode)
          ? "권한을 확인하고 켜는 중이에요…"
          : "켜는 중이에요…";
        lastState = await app.Start(mode);
      } else {
        lastState = await app.Stop();
        remindDnsRevert(stoppingMode);
      }
      running = !!(lastState && lastState.running);
      if (lastState && lastState.mode) mode = lastState.mode;
      render();
      notifyFallback();
    } catch (e) {
      renderStatus();
      showError(errMessage(e));
    } finally {
      btn.disabled = false;
    }
  }

  // remindDnsRevert nags about the one setting psdns cannot put back for the user.
  // The DNS modes only work if the user points the OS resolver at us BY HAND (the
  // connection card asks them to), and nothing in psdns can undo that — so once we
  // stop, that resolver address is dead and their internet is down until they
  // revert it. The system proxy is different: psdns set that itself and restores
  // it automatically. Persistent, not a toast, because acting on it means leaving
  // the app to open OS network settings.
  function remindDnsRevert(stoppedMode) {
    if (!usesDNS(stoppedMode)) return;
    showSysProxyNotice(
      "시스템 DNS 를 " + hostOf(ui && ui.dnsListen) + " 로 직접 바꿨다면 이제 원래대로" +
      "(자동 또는 통신사/공용 DNS) 되돌려 주세요. psdns 가 꺼진 상태로 두면 인터넷이 안 될 수 있어요."
    );
  }

  // notifyFallback explains why a proxy bound to an alternate port: the configured
  // one was busy or OS-reserved (common on Windows with Hyper-V/WSL/Docker). The
  // connection card already shows the real address; this is the one-time "why".
  function notifyFallback() {
    const fb = (lastState && lastState.listeners || []).find((l) => l.fallback && l.up);
    if (fb) toast("기본 포트가 사용 중이라 " + fb.addr + " 로 열었어요");
  }

  function selectMode(m) {
    if (running) return;
    mode = m;
    renderMode();
    renderConn();
  }

  async function toggleSNI() {
    if (running || !ui) return;
    if (ui.frag === "none") ui.frag = lastFrag || "split";
    else { lastFrag = ui.frag; ui.frag = "none"; }
    renderSNI();
    await persist();
  }

  async function toggleSysProxy() {
    if (running || !ui) return;
    ui.setSystemProxy = ui.setSystemProxy === false; // off -> on, otherwise -> off
    renderSysProxy();
    await persist();
  }

  async function toggleAutostart() {
    if (!autostart || !app.SetAutostart) return;
    const sw = $("autostartToggle");
    const next = !autostart.enabled;
    sw.disabled = true;
    try {
      autostart = await app.SetAutostart(next);
      renderAutostart();
      toast(autostart.enabled ? "컴퓨터 시작 시 자동 실행을 켰어요" : "컴퓨터 시작 시 자동 실행을 껐어요");
    } catch (e) {
      if (app.GetAutostart) {
        try { autostart = await app.GetAutostart(); } catch (_) { /* keep prior */ }
      }
      renderAutostart();
      showSysProxyNotice(errMessage(e), "자동 실행 안내");
    } finally {
      sw.disabled = false;
    }
  }

  async function toggleAutoProtect() {
    if (!autostart || !app.SetAutoProtectOnBoot) return;
    const sw = $("autoProtectToggle");
    const next = autostart.autoProtectOnBoot === false;
    sw.disabled = true;
    try {
      autostart = await app.SetAutoProtectOnBoot(next);
      renderAutostart();
    } catch (e) {
      showSysProxyNotice(errMessage(e), "자동 실행 안내");
    } finally {
      sw.disabled = false;
    }
  }

  async function selectFrag(frag) {
    if (running || !ui) return;
    lastFrag = frag; ui.frag = frag;
    renderSNI();
    await persist();
  }

  async function onAdvancedChange() {
    if (running || !ui) return;
    readAdvancedInto(ui);
    await persist();
    renderConn();
  }

  // ---- update ----------------------------------------------------------------
  function showUpdate(res) {
    if (!res || !res.newer) return;
    latestUpdate = res;
    $("updateDot").hidden = false;
    $("updateBanner").hidden = false;
    $("updateBannerSub").textContent =
      (res.current || "") + " → " + (res.latest || "") + " · 더 잘 뚫려요";
  }

  async function checkUpdate(silent) {
    try {
      const res = await app.CheckUpdate();
      showUpdate(res);
      if (!silent && (!res || !res.newer)) toast("최신 버전을 쓰고 있어요");
    } catch (e) {
      if (!silent) toast("업데이트 확인에 실패했어요");
    }
  }

  // stageLabel mirrors the CLI's stageLabel (cmd/psdns/main.go) so the modal
  // shows what the updater is doing as update:progress events arrive.
  function stageLabel(stage) {
    switch (stage) {
      case "download": return "내려받는 중";
      case "verify": return "검증 중";
      case "extract": return "압축 해제";
      case "replace": return "교체 중";
      case "done": return "완료";
      default: return "준비 중";
    }
  }

  function openUpdateModal() {
    $("updateModalBody").textContent = "새 버전을 받고 있어요…";
    $("updateProgress").style.width = "10%";
    $("updateReleaseLink").hidden = true;
    $("updateClose").hidden = true;
    $("updateModal").hidden = false;
  }

  async function applyUpdate() {
    openUpdateModal();
    try {
      await app.ApplyUpdate();
      $("updateModalBody").textContent = "업데이트를 마쳤어요. 곧 다시 시작돼요.";
      $("updateProgress").style.width = "100%";
    } catch (e) {
      $("updateModalBody").textContent = errMessage(e);
      $("updateProgress").style.width = "0%";
      const link = $("updateReleaseLink");
      if (latestUpdate && latestUpdate.releaseUrl) {
        link.hidden = false;
        link.onclick = (ev) => { ev.preventDefault(); openURL(latestUpdate.releaseUrl); };
      }
      $("updateClose").hidden = false;
    }
  }

  // ---- modal helpers ---------------------------------------------------------
  function openModal(id) { $(id).hidden = false; }
  function closeModal(id) { $(id).hidden = true; }

  // ---- wiring ----------------------------------------------------------------
  function wire() {
    $("powerBtn").addEventListener("click", togglePower);

    document.querySelectorAll("#modeSeg .segment__btn").forEach((b) => {
      b.addEventListener("click", () => selectMode(b.dataset.mode));
    });

    $("sniToggle").addEventListener("click", toggleSNI);
    $("sysProxyToggle").addEventListener("click", toggleSysProxy);
    $("autostartToggle").addEventListener("click", toggleAutostart);
    $("autoProtectToggle").addEventListener("click", toggleAutoProtect);
    document.querySelectorAll("#sniMethods .chip").forEach((c) => {
      c.addEventListener("click", () => selectFrag(c.dataset.frag));
    });

    document.querySelectorAll("#advanced input").forEach((el) => {
      el.addEventListener("change", onAdvancedChange);
    });

    document.querySelectorAll(".btn--copy").forEach((b) => {
      b.addEventListener("click", async () => {
        const text = $(b.dataset.copy).textContent;
        const ok = await copyText(text);
        toast(ok ? "복사했어요" : "복사하지 못했어요");
      });
    });

    $("quitBtn").addEventListener("click", () => {
      // A banner would die with the window, so the DNS reminder has to be in the
      // confirmation itself.
      const warn = $("quitDnsWarn");
      const dnsish = running && usesDNS(mode);
      warn.textContent = dnsish
        ? "시스템 DNS 를 " + hostOf(ui && ui.dnsListen) + " 로 바꿔 두었다면, 종료 후 원래대로(자동) 되돌려 주세요. 그대로 두면 인터넷이 안 돼요."
        : "";
      warn.hidden = !dnsish;
      openModal("quitModal");
    });
    $("quitConfirm").addEventListener("click", () => app.Quit());
    document.querySelectorAll('[data-close="quit"]').forEach((el) => {
      el.addEventListener("click", () => closeModal("quitModal"));
    });

    $("updateBtn").addEventListener("click", applyUpdate);
    $("updateDot").addEventListener("click", () => $("updateBanner").scrollIntoView({ behavior: "smooth" }));
    $("updateClose").addEventListener("click", () => closeModal("updateModal"));
    $("sysProxyBannerClose").addEventListener("click", clearSysProxyNotice);

    if (rt && rt.EventsOn) {
      rt.EventsOn("update:available", showUpdate);
      // Drive the progress bar from the updater's stages so it doesn't sit at
      // the initial 10% for the whole download.
      rt.EventsOn("update:progress", (p) => {
        if (!p) return;
        $("updateModalBody").textContent = stageLabel(p.stage);
        $("updateProgress").style.width = Math.round((p.pct || 0) * 100) + "%";
      });
      // The app emits update:error if the post-update relaunch fails, so the
      // modal doesn't sit on "곧 다시 시작돼요" forever.
      rt.EventsOn("update:error", (msg) => {
        $("updateModalBody").textContent =
          String(msg || "업데이트 후 자동 재시작에 실패했어요. 앱을 직접 다시 실행해 주세요.");
        $("updateProgress").style.width = "0%";
        $("updateClose").hidden = false;
      });
      // System-proxy auto-config notices, emitted by App.Start/Stop/Shutdown.
      // Success/restore are transient toasts; a skip or failure goes to the
      // persistent banner so its reason cannot be buried by later toasts
      // (e.g. the port-fallback notice fired right after Start returns).
      rt.EventsOn("sysproxy:applied", (m) => { clearSysProxyNotice(); toast(m || "시스템 프록시를 자동으로 맞췄어요"); });
      rt.EventsOn("sysproxy:restored", (m) => { clearSysProxyNotice(); toast(m || "시스템 프록시를 원래대로 되돌렸어요"); });
      rt.EventsOn("sysproxy:error", (m) => showSysProxyNotice(m || "시스템 프록시 설정에 실패했어요. 아래 주소를 복사해 직접 넣어 주세요."));
      rt.EventsOn("sysproxy:conflict", (m) => showSysProxyNotice(m || "다른 로컬 프록시와 충돌해 자동 설정을 건너뛰었어요"));
      rt.EventsOn("status:changed", (st) => {
        if (!st) return;
        lastState = st;
        running = !!st.running;
        if (st.mode) mode = st.mode;
        render();
        notifyFallback();
      });
      rt.EventsOn("autostart:error", (m) => {
        if (m) showSysProxyNotice(String(m), "자동 실행 안내");
      });
    }
  }

  // ---- init ------------------------------------------------------------------
  async function init() {
    wire();
    try {
      const [ver, cfg, st] = await Promise.all([app.Version(), app.GetConfig(), app.GetStatus()]);
      $("versionText").textContent = "버전 " + ver;
      ui = cfg;
      if (ui.frag && ui.frag !== "none") lastFrag = ui.frag;
      running = !!st.running;
      mode = st.mode || "proxy";
      lastState = st;
      // Hide the system-proxy auto-config card on platforms where the OS
      // automation can never take effect, so the user isn't offered a toggle
      // whose only outcome is an error toast.
      if (app.SystemProxySupported) {
        try {
          const supported = await app.SystemProxySupported();
          const card = $("sysProxyCard");
          if (card) card.hidden = !supported;
        } catch (e) { /* older backend: leave the card visible */ }
      }
      if (app.GetAutostart) {
        try {
          autostart = await app.GetAutostart();
          if (!st.mode && autostart && autostart.initialMode) {
            mode = autostart.initialMode;
          }
        } catch (e) { /* older backend: leave card hidden */ }
      }
      // Anything that went wrong before the UI existed (a failed cleanup of a
      // previous run's OS proxy) is parked on the backend, since an event emitted
      // during Startup would have had no listener yet.
      if (app.StartupNotice) {
        try {
          const notice = await app.StartupNotice();
          if (notice) {
            const title = notice.includes("자동 실행") && !notice.includes("이전 실행")
              ? "자동 실행 안내"
              : "시스템 프록시 자동 설정 안내";
            showSysProxyNotice(notice, title);
          }
        } catch (e) { /* older backend: nothing parked */ }
      }
    } catch (e) {
      showError("초기화에 실패했어요: " + errMessage(e));
      ui = await mock.GetConfig();
    }
    render();
    checkUpdate(true); // silent background check (event also covers this)
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
