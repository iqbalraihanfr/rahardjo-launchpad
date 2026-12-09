(() => {
  'use strict';

  const STORAGE_KEY = 'lp_appearance';
  const LEGACY_STORAGE_KEY = 'lp_theme';
  const COOKIE_MAX_AGE = 365 * 24 * 60 * 60;
  const DARK_MQ = '(prefers-color-scheme: dark)';
  const REDUCED_MQ = '(prefers-reduced-motion: reduce)';

  const listeners = new Set();
  const pointerOrigins = new WeakMap();
  let currentAppearance = 'system';
  let mounted = false;

  const isAppearance = (value) => value === 'light' || value === 'dark' || value === 'system';

  const prefersDark = () =>
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia(DARK_MQ).matches;

  const prefersReducedMotion = () =>
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia(REDUCED_MQ).matches;

  const isDarkMode = (appearance) =>
    appearance === 'dark' || (appearance === 'system' && prefersDark());

  const persistAppearance = (mode) => {
    try {
      localStorage.setItem(STORAGE_KEY, mode);
    } catch (_) {}
    if (typeof document !== 'undefined') {
      document.cookie = `${STORAGE_KEY}=${mode};path=/;max-age=${COOKIE_MAX_AGE};SameSite=Lax`;
    }
  };

  const readStoredAppearance = () => {
    if (typeof window === 'undefined') return 'system';
    try {
      const saved = localStorage.getItem(STORAGE_KEY);
      if (isAppearance(saved)) return saved;

      // Migrate legacy lp_theme ('light' | 'dark') once so returning visitors keep their preference.
      const legacy = localStorage.getItem(LEGACY_STORAGE_KEY);
      if (legacy === 'light' || legacy === 'dark') {
        persistAppearance(legacy);
        return legacy;
      }
    } catch (_) {}
    persistAppearance('system');
    return 'system';
  };

  const applyThemeDom = (isDark) => {
    if (typeof document === 'undefined') return;
    const root = document.documentElement;
    root.classList.add('theme-changing');
    root.setAttribute('data-theme', isDark ? 'dark' : 'light');
    window.getComputedStyle(root).getPropertyValue('color');
    requestAnimationFrame(() => {
      root.classList.remove('theme-changing');
    });
  };

  const syncToggleButtons = (markToggled) => {
    if (typeof document === 'undefined') return;
    const dark = isDarkMode(currentAppearance);
    const label = dark ? 'Beralih ke mode terang' : 'Beralih ke mode gelap';
    document.querySelectorAll('[data-theme-toggle]').forEach((btn) => {
      btn.setAttribute('title', label);
      btn.setAttribute('aria-label', label);
      btn.setAttribute('aria-pressed', dark ? 'true' : 'false');
      if (markToggled) {
        btn.setAttribute('data-theme-toggled', 'true');
      }
    });
  };

  const notifyListeners = () => {
    const resolved = isDarkMode(currentAppearance) ? 'dark' : 'light';
    listeners.forEach((fn) => {
      try {
        fn({ appearance: currentAppearance, resolvedAppearance: resolved });
      } catch (_) {}
    });
  };

  const changeTheme = (mode, origin, markToggled = false, sourceBtn = null) => {
    currentAppearance = mode;
    const nextDark = isDarkMode(mode);
    const wasDark = document.documentElement.getAttribute('data-theme') === 'dark';

    const apply = () => {
      applyThemeDom(nextDark);
      syncToggleButtons(markToggled);
      notifyListeners();
    };

    if (
      typeof document.startViewTransition !== 'function' ||
      document.visibilityState !== 'visible' ||
      prefersReducedMotion() ||
      wasDark === nextDark
    ) {
      apply();
      return;
    }

    document.querySelectorAll('[data-vt-origin]').forEach((el) => el.removeAttribute('data-vt-origin'));
    if (sourceBtn && sourceBtn.isConnected) {
      sourceBtn.setAttribute('data-vt-origin', 'true');
    }

    const transition = document.startViewTransition(apply);
    transition.ready
      .then(() => {
        const x = origin && typeof origin.x === 'number' ? origin.x : window.innerWidth / 2;
        const y = origin && typeof origin.y === 'number' ? origin.y : window.innerHeight / 2;
        const radius = Math.hypot(
          Math.max(x, window.innerWidth - x),
          Math.max(y, window.innerHeight - y)
        );

        document.documentElement.animate(
          {
            clipPath: [`circle(0px at ${x}px ${y}px)`, `circle(${radius}px at ${x}px ${y}px)`],
          },
          {
            duration: Math.round(Math.min(520, Math.max(400, radius * 0.32))),
            easing: 'cubic-bezier(0.23, 1, 0.32, 1)',
            pseudoElement: '::view-transition-new(root)',
          }
        );
      })
      .catch(() => {});

    if (transition.finished && typeof transition.finished.finally === 'function') {
      transition.finished.finally(() => {
        if (sourceBtn) sourceBtn.removeAttribute('data-vt-origin');
      });
    } else if (sourceBtn) {
      setTimeout(() => sourceBtn.removeAttribute('data-vt-origin'), 600);
    }
  };

  const resolveClickOrigin = (btn, event) => {
    const rect = btn && typeof btn.getBoundingClientRect === 'function' ? btn.getBoundingClientRect() : null;
    const pointer = btn ? pointerOrigins.get(btn) : null;
    if (btn) pointerOrigins.delete(btn);

    const mouseX = event && typeof event.clientX === 'number' && event.clientX !== 0 ? event.clientX : null;
    const mouseY = event && typeof event.clientY === 'number' && event.clientY !== 0 ? event.clientY : null;
    const candidateX = pointer ? pointer.clientX : mouseX;
    const candidateY = pointer ? pointer.clientY : mouseY;

    if (rect) {
      if (
        candidateX !== null &&
        candidateY !== null &&
        candidateX >= rect.left - 20 &&
        candidateX <= rect.right + 20 &&
        candidateY >= rect.top - 20 &&
        candidateY <= rect.bottom + 20
      ) {
        return { x: candidateX, y: candidateY };
      }
      return {
        x: rect.left + rect.width / 2,
        y: rect.top + rect.height / 2,
      };
    }
    if (candidateX !== null && candidateY !== null) {
      return { x: candidateX, y: candidateY };
    }
    return undefined;
  };

  const bindToggleButton = (btn) => {
    if (!btn || btn.dataset.themeBound === 'true') return;
    btn.dataset.themeBound = 'true';

    btn.addEventListener('pointerdown', (e) => {
      pointerOrigins.set(btn, { clientX: e.clientX, clientY: e.clientY });
    });

    btn.addEventListener('click', (e) => {
      const resolved = isDarkMode(currentAppearance) ? 'dark' : 'light';
      const next = resolved === 'dark' ? 'light' : 'dark';
      const origin = resolveClickOrigin(btn, e);
      persistAppearance(next);
      changeTheme(next, origin, true, btn);
    });
  };

  const bindSystemButton = (btn) => {
    if (!btn || btn.dataset.themeSystemBound === 'true') return;
    btn.dataset.themeSystemBound = 'true';

    btn.addEventListener('pointerdown', (e) => {
      pointerOrigins.set(btn, { clientX: e.clientX, clientY: e.clientY });
    });

    btn.addEventListener('click', (e) => {
      const origin = resolveClickOrigin(btn, e);
      persistAppearance('system');
      changeTheme('system', origin, true, null);
    });
  };

  const mountControls = () => {
    if (!mounted) {
      mounted = true;
      if (typeof window.matchMedia === 'function') {
        const mq = window.matchMedia(DARK_MQ);
        const onSystemChange = () => {
          if (currentAppearance === 'system') {
            changeTheme('system', undefined, false);
          }
        };
        if (typeof mq.addEventListener === 'function') {
          mq.addEventListener('change', onSystemChange);
        }
      }
      window.addEventListener('storage', (e) => {
        if (e.key === STORAGE_KEY && isAppearance(e.newValue)) {
          changeTheme(e.newValue, undefined, false);
        }
      });
    }

    document.querySelectorAll('[data-theme-toggle]').forEach(bindToggleButton);
    document.querySelectorAll('[data-theme-system]').forEach(bindSystemButton);
    syncToggleButtons(false);
  };

  // Synchronous initial theme resolution in <head> prevents light/dark FOUC.
  currentAppearance = readStoredAppearance();
  document.documentElement.setAttribute('data-theme', isDarkMode(currentAppearance) ? 'dark' : 'light');

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mountControls, { once: true });
  } else {
    mountControls();
  }

  window.LaunchpadTheme = Object.freeze({
    getAppearance: () => currentAppearance,
    getResolvedAppearance: () => (isDarkMode(currentAppearance) ? 'dark' : 'light'),
    setAppearance: (mode, origin) => {
      if (!isAppearance(mode)) return;
      persistAppearance(mode);
      changeTheme(mode, origin, true);
    },
    subscribe: (fn) => {
      if (typeof fn !== 'function') return () => {};
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    mount: mountControls,
  });
})();
