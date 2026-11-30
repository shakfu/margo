// Mounts the real App to check the launch-time model restore, which no
// logic-module test reaches: it lives in an App.svelte $effect.
import { describe, test, expect, beforeEach, afterEach, vi } from 'vitest';

const { bindings } = vi.hoisted(() => {
  const stub: Record<string, unknown> = {
    Providers: async () => ['openai'],
    Models: async () => ['gpt-a', 'gpt-b'],
    OutputDir: async () => '',
    StartupWorkspaceDir: async () => '',
  };
  // Any binding not named in `stub` resolves to an empty list.
  const bindings = () => new Proxy({}, {
    get: (_t, name) => {
      if (name === 'then') return undefined;
      return stub[name as string] ?? (async () => []);
    },
    has: () => true,
  });
  return { bindings };
});
vi.mock('../wailsjs/go/main/App.js', bindings);
vi.mock('../wailsjs/runtime/runtime.js', bindings);

const SETTINGS_KEY = 'margo:settings:v1';
let app: Record<string, unknown> | undefined;
let unmountApp: (() => void) | undefined;

async function launch(saved: Record<string, unknown>) {
  localStorage.setItem(SETTINGS_KEY, JSON.stringify(saved));
  vi.resetModules();
  // Import svelte after the reset so App and mount() share one runtime.
  const { flushSync, mount, unmount, tick } = await import('svelte');
  const { get } = await import('svelte/store');
  const store = await import('./lib/store');
  const App = (await import('./App.svelte')).default;
  app = mount(App, { target: document.body });
  unmountApp = () => unmount(app!);
  // Let onMount's binding calls and the Models() promise settle.
  for (let i = 0; i < 5; i++) {
    await tick();
    await new Promise(r => setTimeout(r, 0));
  }
  flushSync();
  return { ...store, get };
}

beforeEach(() => localStorage.clear());
afterEach(() => {
  unmountApp?.();
  app = unmountApp = undefined;
  document.body.innerHTML = '';
});

describe('App restores the remembered model on launch', () => {
  test('a stale saved model is replaced by the remembered one', async () => {
    const store = await launch({
      provider: 'openai',
      model: 'gpt-a',
      lastModelByProvider: { openai: 'gpt-b' },
    });
    expect(store.get(store.effectiveSettings).model).toBe('gpt-b');
    // Saved, so the next launch starts on it.
    expect(JSON.parse(localStorage.getItem(SETTINGS_KEY)!).model).toBe('gpt-b');
  });

  test('a remembered model missing from the catalog is left alone', async () => {
    const store = await launch({
      provider: 'openai',
      model: 'gpt-a',
      lastModelByProvider: { openai: 'retired-model' },
    });
    expect(store.get(store.effectiveSettings).model).toBe('gpt-a');
  });

  test('an empty saved provider falls back to the first one', async () => {
    const store = await launch({});
    expect(store.get(store.settings).provider).toBe('openai');
  });
});
