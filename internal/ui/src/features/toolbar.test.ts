import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installDom } from '../test-helpers/dom-mock.ts';
import { AdaptiveToolbar, type ToolbarMeasureItem } from './toolbar.ts';
import { initToolbarSettings } from './toolbar-settings.ts';

function makeItem(id: string, width: number, priority: number): ToolbarMeasureItem {
  const node = document.createElement('button');
  node.id = id;
  return { node, width, priority };
}

test('narrow toolbar retains named core actions and the command entry', () => {
  const dom = installDom();
  try {
    const items = [
      makeItem('open', 55, 0),
      makeItem('search', 55, 0),
      makeItem('export', 55, 1),
      makeItem('freeze', 90, 2),
      makeItem('commands', 55, 0),
    ];
    const shown = AdaptiveToolbar.choose(items, 180, 5);
    assert.deepEqual(
      [...shown].map((node) => node.id),
      ['open', 'search', 'commands'],
    );
  } finally {
    dom.restore();
  }
});

test('available container width admits useful actions in priority order', () => {
  const dom = installDom();
  try {
    const items = [
      makeItem('open', 55, 0),
      makeItem('search', 55, 0),
      makeItem('export', 55, 1),
      makeItem('freeze', 90, 2),
      makeItem('commands', 55, 0),
    ];
    assert.deepEqual(
      [...AdaptiveToolbar.choose(items, 235, 5)].map((node) => node.id),
      ['open', 'search', 'commands', 'export'],
    );
    assert.deepEqual(
      [...AdaptiveToolbar.choose(items, 330, 5)].map((node) => node.id),
      ['open', 'search', 'commands', 'export', 'freeze'],
    );
  } finally {
    dom.restore();
  }
});

test('core controls remain available for wrapping even below a single-row minimum', () => {
  const dom = installDom();
  try {
    const items = [
      makeItem('open', 55, 0),
      makeItem('search', 55, 0),
      makeItem('export', 55, 1),
      makeItem('freeze', 90, 2),
      makeItem('commands', 55, 0),
    ];
    assert.deepEqual(
      [...AdaptiveToolbar.choose(items, 60, 5)].map((node) => node.id),
      ['open', 'search', 'commands'],
    );
  } finally {
    dom.restore();
  }
});

test('toolbar gap accounting includes fractional text widths at the boundary', () => {
  const dom = installDom();
  try {
    const list = [
      makeItem('open', 55.5, 0),
      makeItem('commands', 55.5, 0),
      makeItem('sort', 55.5, 1),
    ];
    assert.equal(AdaptiveToolbar.choose(list, 176.49, 5).size, 2);
    assert.equal(AdaptiveToolbar.choose(list, 176.5, 5).size, 3);
  } finally {
    dom.restore();
  }
});

test('initToolbarSettings defers initial /api/interface long-poll until after startup delay and honors dispose', async () => {
  const dom = installDom({ fromIndexHtml: true });
  const origFetch = globalThis.fetch;
  const fetched: string[] = [];
  Reflect.set(globalThis, 'fetch', async (input: string | URL | Request, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    fetched.push(url);
    return new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
    });
  });
  try {
    const ribbon = {
      ribbon: false,
      setLayout: () => undefined,
    };

    const early = initToolbarSettings({
      ribbon,
      token: 'tok',
      canReloadLanguage: () => false,
      initialWatchDelayMs: 60,
    });
    assert.ok(early);
    // Initial non-persisted pageshow and focus must not bypass startup deferral.
    const pageShowEvent = Object.assign(new Event('pageshow'), { persisted: false });
    window.dispatchEvent(pageShowEvent);
    window.dispatchEvent(new Event('focus'));
    assert.equal(fetched.length, 0, 'startup must not open /api/interface synchronously');
    early.dispose();
    await new Promise<void>((resolve) => setTimeout(resolve, 90));
    assert.equal(fetched.length, 0, 'dispose before delay must cancel deferred watch');

    const active = initToolbarSettings({
      ribbon,
      token: 'tok',
      canReloadLanguage: () => false,
      initialWatchDelayMs: 25,
    });
    assert.ok(active);
    assert.equal(fetched.length, 0);
    await new Promise<void>((resolve) => setTimeout(resolve, 50));
    assert.ok(
      fetched.some((u) => u.startsWith('/api/interface?wait=1')),
      `expected deferred /api/interface?wait=1 poll, got: ${JSON.stringify(fetched)}`,
    );
    active.dispose();
  } finally {
    Reflect.set(globalThis, 'fetch', origFetch);
    dom.restore();
  }
});

test('clicking toolbarLayoutToggle during initial defer window initializes BroadcastChannel on demand and broadcasts change', async () => {
  const dom = installDom({ fromIndexHtml: true });
  const origFetch = globalThis.fetch;
  const origBC = Object.getOwnPropertyDescriptor(globalThis, 'BroadcastChannel');
  const receivedByPeer: unknown[] = [];

  class FakeBroadcastChannel {
    static readonly peers: FakeBroadcastChannel[] = [];
    closed = false;
    onmessage: ((event: MessageEvent) => void) | null = null;
    constructor() {
      FakeBroadcastChannel.peers.push(this);
    }
    postMessage(data: unknown): void {
      for (const peer of FakeBroadcastChannel.peers) {
        if (peer !== this && !peer.closed) {
          peer.onmessage?.(new MessageEvent('message', { data }));
        }
      }
    }
    close(): void {
      this.closed = true;
    }
  }

  Object.defineProperty(globalThis, 'BroadcastChannel', {
    value: FakeBroadcastChannel,
    configurable: true,
    writable: true,
  });

  const peer = new FakeBroadcastChannel();
  peer.onmessage = (event) => {
    receivedByPeer.push(event.data);
  };

  Reflect.set(globalThis, 'fetch', async (input: string | URL | Request, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (init?.method === 'POST' && url === '/api/interface') {
      const epoch = document.documentElement.dataset.cacheEpoch ?? '';
      return new Response(JSON.stringify({ ribbon: true, cacheEpoch: epoch }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
    });
  });

  try {
    let ribbonState = false;
    const settings = initToolbarSettings({
      ribbon: {
        get ribbon() {
          return ribbonState;
        },
        setLayout: (next) => {
          ribbonState = next;
        },
      },
      token: 'tok',
      canReloadLanguage: () => false,
      initialWatchDelayMs: 5000,
    });
    assert.ok(settings);
    const toggle = document.getElementById('toolbarLayoutToggle');
    assert.ok(toggle);

    // Click immediately before the 5000 ms defer window elapses.
    toggle.click();
    await new Promise<void>((resolve) => setTimeout(resolve, 20));

    assert.equal(ribbonState, true);
    assert.deepEqual(receivedByPeer, ['changed'], 'cross-tab BroadcastChannel message must not be dropped');
    settings.dispose();
  } finally {
    peer.close();
    Reflect.set(globalThis, 'fetch', origFetch);
    if (origBC) Object.defineProperty(globalThis, 'BroadcastChannel', origBC);
    else Reflect.deleteProperty(globalThis, 'BroadcastChannel');
    dom.restore();
  }
});
