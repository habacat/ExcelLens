/**
 * Application-wide toolbar layout preference synchronization shared between
 * browser tabs and the native tray via event-driven long-polling and BroadcastChannel.
 */
import type { SessionService } from '../contracts/common.ts';
import { errorMessage } from '../core/display-format.ts';
import { byId, readAppToken } from '../core/dom.ts';
import { interfaceLocale, languageHeader, t as localize } from '../core/i18n.ts';
import { reloadHome } from '../core/session.ts';
import { getOverlayMenus, type AnchorBox, type OverlayMenus } from '../core/overlays.ts';
import type { AdaptiveToolbar } from './toolbar.ts';

const WATCH_NAME = 'ExcelLens.interface.v1';
const SETTINGS_CHANGED = 'changed';
const INITIAL_WATCH_DELAY_MS = 800;

interface InterfaceSettings {
  readonly ribbon?: boolean;
  readonly cacheEpoch?: string | number;
  readonly language?: string;
  readonly languageChoice?: string;
  readonly error?: string;
}

export interface ToolbarSettingsDependencies {
  readonly ribbon: Pick<AdaptiveToolbar, 'ribbon' | 'setLayout'>;
  readonly session?: SessionService | null;
  readonly menus?: OverlayMenus | null;
  readonly token?: string;
  readonly canReloadLanguage: () => boolean;
  readonly initialWatchDelayMs?: number;
}

export interface ToolbarSettingsController {
  applyLanguageOnHome(): void;
  dispose(): void;
}

function isInterfaceSettings(value: unknown): value is InterfaceSettings {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return false;
  return true;
}

function pause(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise<void>((resolve) => {
    const finish = (): void => {
      clearTimeout(timer);
      signal.removeEventListener('abort', finish);
      resolve();
    };
    const timer = setTimeout(finish, ms);
    signal.addEventListener('abort', finish, { once: true });
  });
}

export function initToolbarSettings(
  deps: ToolbarSettingsDependencies,
): ToolbarSettingsController | null {
  const bar = deps.ribbon;
  const menus = deps.menus ?? getOverlayMenus();
  const menu = byId('toolbarLayoutMenu');
  const toggle = byId('toolbarLayoutToggle');
  if (!menu || !toggle) return null;

  const headers: Record<string, string> = {
    'X-ExcelLens-Token': deps.token ?? readAppToken(),
    [languageHeader]: interfaceLocale(),
  };
  const epoch = document.documentElement.dataset.cacheEpoch ?? '';
  const initialWatchDelayMs = deps.initialWatchDelayMs ?? INITIAL_WATCH_DELAY_MS;
  let channel: BroadcastChannel | null = null;
  let controller: AbortController | null = null;
  let startTimer: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;
  let saving = false;
  let revision = 0;
  const pageLanguage = interfaceLocale();
  let observedLanguage = pageLanguage;
  let observedChoice: string | undefined;
  let reloading = false;

  function applyLanguageOnHome(): void {
    if (!reloading && observedLanguage !== pageLanguage && deps.canReloadLanguage()) {
      reloading = true;
      reloadHome();
    }
  }

  function apply(settings: InterfaceSettings): void {
    if (String(settings.cacheEpoch ?? '') !== epoch) {
      deps.session?.returnHomeAfterCacheReset();
      return;
    }
    if (typeof settings.ribbon === 'boolean') {
      bar.setLayout(settings.ribbon);
      toggle?.setAttribute('aria-checked', String(settings.ribbon));
    }
    if (typeof settings.language === 'string' && settings.language) {
      observedLanguage = settings.language;
      applyLanguageOnHome();
    }
    observedChoice = settings.languageChoice;
  }

  async function read(query: string, signal?: AbortSignal): Promise<InterfaceSettings | null> {
    const response = await fetch(`/api/interface${query}`, {
      headers,
      signal,
      cache: 'no-store',
    });
    if (response.headers.get('X-ExcelLens-Recovery') === 'required') {
      window.location.replace(window.location.pathname);
      return null;
    }
    if (!response.ok) throw new Error(localize('ui.toolbarSettings.unableSynchronizeToolbarLayout'));
    const raw: unknown = await response.json();
    return isInterfaceSettings(raw) ? raw : null;
  }

  async function syncNow(signal?: AbortSignal): Promise<void> {
    const ticket = revision;
    try {
      const settings = await read('', signal);
      if (settings && !signal?.aborted && ticket === revision && !saving) {
        apply(settings);
      }
    } catch {
      // The next activation or watch retries.
    }
  }

  async function watchLoop(signal: AbortSignal): Promise<void> {
    const isAborted = (): boolean => signal.aborted;
    let delay = 400;
    while (!isAborted() && !deps.session?.cacheCleared) {
      const ticket = revision;
      const ribbon = bar.ribbon;
      const language = observedLanguage;
      const languageChoice = observedChoice;
      const query = new URLSearchParams({ wait: '1', ribbon: String(ribbon), epoch, language });
      if (languageChoice !== undefined) query.set('languageChoice', languageChoice);
      try {
        const settings = await read(`?${query.toString()}`, signal);
        if (!settings || isAborted()) return;
        if (!saving && ticket === revision) {
          if (settings.ribbon !== ribbon || String(settings.cacheEpoch ?? '') !== epoch ||
              settings.language !== language || settings.languageChoice !== languageChoice) {
            channel?.postMessage(SETTINGS_CHANGED);
          }
          apply(settings);
        }
        delay = 400;
      } catch {
        if (isAborted()) return;
        await pause(delay, signal);
        delay = Math.min(8000, delay * 2);
      }
    }
  }

  function cancelDeferredWatch(): void {
    if (startTimer !== null) {
      clearTimeout(startTimer);
      startTimer = null;
    }
  }

  function stopWatch(): void {
    cancelDeferredWatch();
    controller?.abort();
    controller = null;
    channel?.close();
    channel = null;
  }

  function ensureChannel(): BroadcastChannel | null {
    if (channel || disposed) return channel;
    try {
      const next = new BroadcastChannel(WATCH_NAME);
      next.onmessage = (event: MessageEvent): void => {
        // Automatic language is negotiated for this tab's request.
        if (!saving && event.data === SETTINGS_CHANGED) {
          ++revision;
          void syncNow(controller?.signal);
        }
      };
      channel = next;
    } catch {
      channel = null;
    }
    return channel;
  }

  function watch(): void {
    cancelDeferredWatch();
    if (disposed || document.hidden || deps.session?.cacheCleared) {
      stopWatch();
      return;
    }
    if (controller) return;
    controller = new AbortController();
    const { signal } = controller;
    ensureChannel();
    const locks = navigator.locks as LockManager | undefined;
    if (channel && locks) {
      // Keep one long poll per origin so idle tabs leave HTTP connections for workbook requests.
      void syncNow(signal);
      void locks.request(WATCH_NAME, { signal }, () => watchLoop(signal)).catch(() => {
        // Ignore aborted lock acquisition.
      });
    } else {
      void watchLoop(signal);
    }
  }

  function scheduleInitialWatch(): void {
    if (disposed || document.hidden || deps.session?.cacheCleared || controller || startTimer !== null) {
      return;
    }
    if (initialWatchDelayMs <= 0) {
      watch();
      return;
    }
    startTimer = setTimeout(() => {
      startTimer = null;
      if (!disposed) watch();
    }, initialWatchDelayMs);
  }

  const onContextMenu = (event: MouseEvent): void => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target?.closest('.appbar,.formula-toolbar button')) return;
    event.preventDefault();
    const trigger = target.closest('button,[tabindex]') ?? byId('homeBtn');
    if (!(trigger instanceof HTMLElement)) return;
    const point: HTMLElement | AnchorBox =
      event.clientX || event.clientY
        ? {
            left: event.clientX,
            right: event.clientX,
            top: event.clientY,
            bottom: event.clientY,
            width: 0,
            height: 0,
          }
        : trigger;
    toggle.setAttribute('aria-checked', String(bar.ribbon));
    menus?.show(trigger, menu, point);
  };

  const onToggleClick = (): void => {
    if (saving) return;
    saving = true;
    ++revision;
    void (async () => {
      try {
        const response = await fetch('/api/interface', {
          method: 'POST',
          headers: { ...headers, 'Content-Type': 'application/json' },
          body: JSON.stringify({ ribbon: !bar.ribbon }),
        });
        const raw: unknown = await response.json().catch(() => null);
        const settings = isInterfaceSettings(raw) ? raw : {};
        if (!response.ok) {
          throw new Error(settings.error || localize('ui.toolbarSettings.unableSaveToolbarLayout'));
        }
        apply(settings);
        if (!disposed) {
          ensureChannel()?.postMessage(SETTINGS_CHANGED);
          watch();
        }
      } catch (error: unknown) {
        document.dispatchEvent(
          new CustomEvent<string>('toolbar-setting-error', { detail: errorMessage(error) }),
        );
      } finally {
        saving = false;
      }
    })();
  };

  const onFocus = (): void => {
    if (!document.hidden && !saving && startTimer === null) void syncNow(controller?.signal);
  };

  const onPageShow = (event: PageTransitionEvent): void => {
    if (startTimer !== null && !event.persisted) return;
    watch();
  };

  const onVisibilityChange = (): void => {
    if (document.hidden) {
      stopWatch();
    } else if (startTimer === null) {
      watch();
    }
  };

  document.addEventListener('contextmenu', onContextMenu);
  document.addEventListener('close', applyLanguageOnHome, true);
  toggle.addEventListener('click', onToggleClick);
  window.addEventListener('focus', onFocus);
  window.addEventListener('languagechange', onFocus);
  window.addEventListener('pageshow', onPageShow);
  window.addEventListener('pagehide', stopWatch);
  document.addEventListener('visibilitychange', onVisibilityChange);
  scheduleInitialWatch();

  return {
    applyLanguageOnHome,
    dispose(): void {
      disposed = true;
      stopWatch();
      document.removeEventListener('contextmenu', onContextMenu);
      document.removeEventListener('close', applyLanguageOnHome, true);
      toggle.removeEventListener('click', onToggleClick);
      window.removeEventListener('focus', onFocus);
      window.removeEventListener('languagechange', onFocus);
      window.removeEventListener('pageshow', onPageShow);
      window.removeEventListener('pagehide', stopWatch);
      document.removeEventListener('visibilitychange', onVisibilityChange);
    },
  };
}
