// Tests for store.ts migration logic. The store has been touched in
// nearly every recent CHANGELOG entry; the migration paths run at
// every app start and any regression silently corrupts user data.
// This file is the regression net for the cases REVIEW §7.5 called
// out as the highest-value first frontend tests.
//
// Pattern: seed localStorage with a stale persisted shape, dynamically
// re-import store.ts so loadSettings runs against that seed, assert
// the migrated output. vi.resetModules() between tests ensures each
// case sees a fresh module state.

import { describe, test, expect, beforeEach, vi } from 'vitest';

const SETTINGS_KEY = 'margo:settings:v1';
const DEFAULT_WORKSPACE_ID = 'default';

async function freshStore() {
  // Re-import so the module-level `const initialSettings = loadSettings()`
  // re-runs against the current localStorage.
  vi.resetModules();
  return await import('./store');
}

beforeEach(() => {
  localStorage.clear();
});

describe('loadSettings — empty / default cases', () => {
  test('returns defaults when localStorage is empty', async () => {
    const { loadSettings, DEFAULT_WORKSPACE_ID: defaultWsId } = await freshStore();
    const s = loadSettings();
    expect(s.activeWorkspaceId).toBe(defaultWsId);
    expect(s.workspaces.length).toBeGreaterThan(0);
    expect(s.workspaces.some(w => w.id === defaultWsId)).toBe(true);
    // Builtins are always present in the personas array, even from a
    // cold start (defaults seed them).
    expect(s.personas.length).toBeGreaterThan(0);
    expect(s.personas.every(p => p.id)).toBe(true);
  });

  test('returns defaults when localStorage holds malformed JSON', async () => {
    localStorage.setItem(SETTINGS_KEY, '{not json');
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.activeWorkspaceId).toBe(DEFAULT_WORKSPACE_ID);
    expect(Array.isArray(s.workspaces)).toBe(true);
  });
});

describe('loadSettings — workspace invariants', () => {
  test('Default workspace is re-asserted when missing', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      // User somehow lost the Default workspace; loadSettings must
      // re-inject it so the rest of the app doesn't see an empty list.
      workspaces: [{ id: 'project-a', name: 'Project A', createdAt: 1, updatedAt: 1 }],
      activeWorkspaceId: 'project-a',
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.workspaces.some(w => w.id === DEFAULT_WORKSPACE_ID)).toBe(true);
    // The user's chosen workspace stays selected — re-asserting Default
    // does not yank the active selection.
    expect(s.activeWorkspaceId).toBe('project-a');
  });

  test('invalid activeWorkspaceId falls back to Default', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: 'deleted-workspace-id',
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.activeWorkspaceId).toBe(DEFAULT_WORKSPACE_ID);
  });

  test('workspace.defaultPersonaId pointing at a missing persona is cleared', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      workspaces: [
        { id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 },
        { id: 'ws-x', name: 'X', createdAt: 1, updatedAt: 1, defaultPersonaId: 'ghost-persona' },
      ],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    const wsX = s.workspaces.find(w => w.id === 'ws-x');
    expect(wsX).toBeDefined();
    // The dangling id is removed but the workspace row survives — this
    // is the idempotent-cleanup pattern called out in the inline
    // comments at the load path.
    expect(wsX!.defaultPersonaId).toBeUndefined();
  });
});

describe('loadSettings — legacy agent → persona migration (§9.4)', () => {
  test('user-created non-builtin agents become custom personas with a tool hint appended', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
      personas: [],
      agents: [{
        id: 'agent-custom',
        name: 'Researcher',
        description: 'Reads the web',
        systemPrompt: 'You are a researcher.',
        tools: ['web_fetch'],
        autoApprove: [],
        workspaceId: DEFAULT_WORKSPACE_ID,
        builtin: false,
      }],
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    // The migrated persona keeps the agent's id so any chat referencing
    // the old agentId can transparently use it as personaId.
    const migrated = s.personas.find(p => p.id === 'agent-custom');
    expect(migrated).toBeDefined();
    expect(migrated!.name).toBe('Researcher');
    expect(migrated!.builtin).toBe(false);
    // Tool hint surfaces the old allowlist so the user knows to enable
    // those tools in Settings → Tools.
    expect(migrated!.systemPrompt).toContain('web_fetch');
    expect(migrated!.systemPrompt).toContain('/agent');
    // The agents array is drained on migration; nothing user-defined
    // should survive there.
    expect(s.agents.every(a => a.builtin)).toBe(true);
  });

  test('builtin personas are re-asserted with current ship versions (user cannot delete them)', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
      personas: [],
      agents: [],
    }));
    const { loadSettings, BUILTIN_PERSONAS } = await freshStore();
    const s = loadSettings();
    // Every shipped builtin must appear in the returned personas list,
    // even though the persisted shape had personas: [].
    for (const b of BUILTIN_PERSONAS) {
      expect(s.personas.some(p => p.id === b.id && p.builtin)).toBe(true);
    }
  });

  test('legacy-but-removed builtin agent ids are dropped on load (idempotent)', async () => {
    // §9.4 interim builds briefly placed "Quarto Author" and
    // "Time-aware assistant" into BUILTIN_PERSONAS. Removing them
    // later left their ids (now hand-collected in
    // LEGACY_BUILTIN_AGENT_IDS) in localStorage as "custom" personas.
    // Loading must drop them rather than resurrecting them.
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
      personas: [
        { id: 'builtin-quarto-author', name: 'Quarto Author (stale)', systemPrompt: 'old', builtin: false },
        { id: 'builtin-time-aware',    name: 'Time-aware (stale)',    systemPrompt: 'old', builtin: false },
      ],
      agents: [],
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.personas.some(p => p.id === 'builtin-quarto-author')).toBe(false);
    expect(s.personas.some(p => p.id === 'builtin-time-aware')).toBe(false);
  });
});

describe('per-provider model memory', () => {
  test('modelForProvider prefers the remembered model', async () => {
    const { modelForProvider } = await freshStore();
    const remembered = { openai: 'gpt-5.5', anthropic: 'claude-opus-4-7' };
    expect(modelForProvider('openai', ['gpt-5.4-nano', 'gpt-5.5'], remembered)).toBe('gpt-5.5');
  });

  test('modelForProvider falls back to the catalog default when the memory is stale', async () => {
    const { modelForProvider } = await freshStore();
    // The remembered model is no longer offered — a retired model, or a
    // catalog refresh that dropped it.
    const remembered = { openai: 'gpt-4-retired' };
    expect(modelForProvider('openai', ['gpt-5.4-nano', 'gpt-5.5'], remembered)).toBe('gpt-5.4-nano');
  });

  test('modelForProvider handles an unknown provider and an empty catalog', async () => {
    const { modelForProvider } = await freshStore();
    expect(modelForProvider('mystery', ['a', 'b'], {})).toBe('a');
    expect(modelForProvider('openai', [], { openai: 'x' })).toBe('');
  });

  test('loadSettings seeds the memory from a pre-upgrade single model field', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      provider: 'anthropic',
      model: 'claude-opus-4-7',
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
    }));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.lastModelByProvider.anthropic).toBe('claude-opus-4-7');
  });

  test('loadSettings does not clobber an existing memory entry', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      provider: 'anthropic',
      model: 'claude-haiku-4-5',
      lastModelByProvider: { anthropic: 'claude-opus-4-7' },
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
    }));
    const { loadSettings } = await freshStore();
    expect(loadSettings().lastModelByProvider.anthropic).toBe('claude-opus-4-7');
  });

  test('loadSettings repairs a malformed memory field', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify({
      lastModelByProvider: 'not-an-object',
      workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
      activeWorkspaceId: DEFAULT_WORKSPACE_ID,
    }));
    const { loadSettings } = await freshStore();
    expect(loadSettings().lastModelByProvider).toEqual({});
  });

  test('a fresh install starts with an empty memory', async () => {
    const { loadSettings } = await freshStore();
    expect(loadSettings().lastModelByProvider).toEqual({});
  });
});

// The reported bug, end to end: pick a model in the Default workspace,
// restart, watch it revert to the catalog's first entry.
//
// This exercises the real chain rather than the pure helper — persisted
// settings, the session-scoped override path, and the effectiveSettings
// projection — because the fault was in how those compose, not in any
// one of them.
describe('remembered model survives a restart', () => {
  const persistedAfterPickingLuna = {
    provider: 'openai',
    // Saved before Default picks reached this field, so it holds
    // whatever was last written globally.
    model: 'gpt-5.4-nano',
    lastModelByProvider: { openai: 'gpt-5.6-luna' },
    workspaces: [{ id: DEFAULT_WORKSPACE_ID, name: 'Default', createdAt: 0, updatedAt: 0 }],
    activeWorkspaceId: DEFAULT_WORKSPACE_ID,
  };

  test('the memory survives the reload even though settings.model does not', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify(persistedAfterPickingLuna));
    const { loadSettings } = await freshStore();
    const s = loadSettings();
    expect(s.lastModelByProvider.openai).toBe('gpt-5.6-luna');
    // This is the stale value the picker used to snap back to.
    expect(s.model).toBe('gpt-5.4-nano');
  });

  test('a fresh session starts on the stale model and is then restored', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify(persistedAfterPickingLuna));
    const store = await freshStore();
    const { get } = await import('svelte/store');

    // Session overrides start empty on every launch, so the effective
    // model is the stale one. This is the reverted state the user saw.
    expect(get(store.effectiveSettings).model).toBe('gpt-5.4-nano');

    // The catalog arrives and contains the remembered model.
    const catalog = ['gpt-5.4-nano', 'gpt-5.4-mini', 'gpt-5.6-luna'];
    const want = store.modelToRestore(
      'openai',
      catalog,
      get(store.settings).lastModelByProvider,
      get(store.effectiveSettings).model,
    );
    expect(want).toBe('gpt-5.6-luna');

    // App.svelte applies it through the same path a user pick takes.
    store.setEffectiveOverride('model', want);
    expect(get(store.effectiveSettings).model).toBe('gpt-5.6-luna');

    // And it is now a no-op, so it cannot fight a later in-session pick.
    expect(
      store.modelToRestore('openai', catalog, get(store.settings).lastModelByProvider, get(store.effectiveSettings).model),
    ).toBe('');
  });

  test('a cold start with only the seed leaves the selection alone', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify(persistedAfterPickingLuna));
    const store = await freshStore();
    const { get } = await import('svelte/store');

    // Before the live fetch lands, Models() returns the embedded seed,
    // which has no gpt-5.6-luna. Restoring a fallback here would
    // overwrite the memory and recreate the bug.
    const seedOnly = ['gpt-5.4-nano', 'gpt-5.4-mini', 'gpt-5.4'];
    expect(
      store.modelToRestore('openai', seedOnly, get(store.settings).lastModelByProvider, 'gpt-5.4-nano'),
    ).toBe('');
    expect(get(store.settings).lastModelByProvider.openai).toBe('gpt-5.6-luna');
  });

  test('an in-session pick updates the memory, so the next restart restores it', async () => {
    localStorage.setItem(SETTINGS_KEY, JSON.stringify(persistedAfterPickingLuna));
    const store = await freshStore();
    const { get } = await import('svelte/store');

    store.rememberModel('openai', 'gpt-5.5-pro');
    store.setEffectiveOverride('model', 'gpt-5.5-pro');
    expect(get(store.settings).lastModelByProvider.openai).toBe('gpt-5.5-pro');

    // Simulate the next launch: overrides gone, memory intact.
    const catalog = ['gpt-5.4-nano', 'gpt-5.5-pro', 'gpt-5.6-luna'];
    expect(
      store.modelToRestore('openai', catalog, get(store.settings).lastModelByProvider, 'gpt-5.4-nano'),
    ).toBe('gpt-5.5-pro');
  });
});

// Default-workspace sidebar picks of provider and model persist; the
// other overridable keys stay session-scoped.
describe('Default workspace provider/model picks persist', () => {
  test('a pick survives a restart', async () => {
    let store = await freshStore();
    const { get } = await import('svelte/store');
    store.setEffectiveOverride('provider', 'anthropic');
    store.setEffectiveOverride('model', 'claude-opus-5-5');

    store = await freshStore();
    expect(get(store.settings).provider).toBe('anthropic');
    expect(get(store.effectiveSettings).model).toBe('claude-opus-5-5');
  });

  test('a stale session override cannot shadow the pick', async () => {
    const store = await freshStore();
    const { get } = await import('svelte/store');
    store.sessionOverrides.set({ model: 'old-model' });
    store.setEffectiveOverride('model', 'new-model');
    expect(get(store.sessionOverrides)).toEqual({});
    expect(get(store.effectiveSettings).model).toBe('new-model');
  });

  test('other keys stay session-scoped', async () => {
    let store = await freshStore();
    const { get } = await import('svelte/store');
    store.setEffectiveOverride('system', 'scratch prompt');
    expect(get(store.effectiveSettings).system).toBe('scratch prompt');
    expect(get(store.settings).system).toBe('');

    store = await freshStore();
    expect(get(store.effectiveSettings).system).toBe('');
  });

  test('a named workspace keeps its own override, not the global', async () => {
    const store = await freshStore();
    const { get } = await import('svelte/store');
    const id = store.addWorkspace('W');
    store.setActiveWorkspace(id);
    store.setEffectiveOverride('model', 'ws-model');
    expect(get(store.settings).model).toBe('');
    expect(get(store.effectiveSettings).model).toBe('ws-model');
  });
});
