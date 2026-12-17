(function () {
  const STORAGE_KEY = "xiaoman_ui_prefs";
  const DEFAULT_PREFS = { fontScale: 1 };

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
      };
    } catch (_) {
      return { ...DEFAULT_PREFS };
    }
  }

  function applyPrefs(prefs) {
    const p = prefs || getPrefs();
    const scale = clampScale(p.fontScale);
    const root = document.documentElement;
    root.style.setProperty("--ui-font-scale", String(scale));
    root.style.zoom = scale === 1 ? "" : String(scale);
    return { ...p, fontScale: scale };
  }

  function savePrefs(partial) {
    const next = { ...getPrefs(), ...(partial || {}) };
    next.fontScale = clampScale(next.fontScale);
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
  };

  // 首屏同步生效，避免闪烁
  applyPrefs(getPrefs());

  // 跨标签页实时同步
  window.addEventListener("storage", function (e) {
    if (e.key === STORAGE_KEY) applyPrefs(getPrefs());
  });
})();
