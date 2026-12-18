(function () {
  const STORAGE_KEY = "xiaoman_ui_prefs";
  const DEFAULT_PREFS = { fontScale: 1, enable3dMascot: false };

  function clampScale(v) {
    const n = Number(v);
    if (!Number.isFinite(n)) return 1;
    return Math.min(1.4, Math.max(0.8, Math.round(n * 100) / 100));
  }

  function getPrefs() {
    try {
      const raw = localStorage.getItem(STORAGE_KEY);
      if (!raw) return { ...DEFAULT_PREFS };
      const parsed = JSON.parse(raw);
      return {
        ...DEFAULT_PREFS,
        ...(parsed && typeof parsed === "object" ? parsed : {}),
        fontScale: clampScale(parsed && parsed.fontScale),
        enable3dMascot: Boolean(parsed && parsed.enable3dMascot),
      };
    } catch (_) {
      return { ...DEFAULT_PREFS };
    }
  }

  function applyPrefs(prefs) {
    const p = prefs || getPrefs();
    const scale = clampScale(p.fontScale);
    const enable3dMascot = Boolean(p.enable3dMascot);
    const root = document.documentElement;
    root.style.setProperty("--ui-font-scale", String(scale));
    root.style.zoom = scale === 1 ? "" : String(scale);
    root.dataset.mascot3d = enable3dMascot ? "on" : "off";
    const normalized = { ...p, fontScale: scale, enable3dMascot };
    try {
      window.dispatchEvent(new CustomEvent("xiaoman:ui-prefs-change", { detail: normalized }));
    } catch (_) {}
    return normalized;
  }

  function savePrefs(partial) {
    const next = { ...getPrefs(), ...(partial || {}) };
    next.fontScale = clampScale(next.fontScale);
    next.enable3dMascot = Boolean(next.enable3dMascot);
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify(next));
    } catch (_) {}
    return applyPrefs(next);
  }

  window.XiaomanUI = {
    STORAGE_KEY,
    DEFAULT_PREFS,
    getPrefs,
    applyPrefs,
    savePrefs,
    setFontScale(scale) {
      return savePrefs({ fontScale: scale });
    },
    setEnable3dMascot(enabled) {
      return savePrefs({ enable3dMascot: Boolean(enabled) });
    },
  };

  // 首屏同步生效，避免闪烁
  applyPrefs(getPrefs());

  // 跨标签页实时同步
  window.addEventListener("storage", function (e) {
    if (e.key === STORAGE_KEY) applyPrefs(getPrefs());
  });
})();
