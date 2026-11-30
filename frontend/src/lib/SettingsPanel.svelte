<script lang="ts">
  // SettingsPanel is the right-pane settings + Cmd+, modal shell.
  // It owns the top-level Tabs (Models / Roles / General / MCP) and
  // delegates each tab's content to a focused subcomponent under
  // ./settings/. Compositional split replaces the prior 1100-LoC
  // monolith; see lib/settings/*.svelte for the section-level code.
  //
  // mode controls scope:
  //   - 'workspace' (right sidebar): inputs read effectiveSettings and
  //     write via setEffectiveOverride. Personas / Knowledge / Tools /
  //     MCP servers tabs only render in this mode.
  //   - 'global' (Cmd+, dialog): inputs read/write the raw global
  //     settings. Trusted-tools and General tabs only render here.
  import { createTabs, melt } from '@melt-ui/svelte';
  import ProviderSettings from './settings/ProviderSettings.svelte';
  import PersonasSection from './settings/PersonasSection.svelte';
  import KnowledgeSection from './settings/KnowledgeSection.svelte';
  import ToolsSection from './settings/ToolsSection.svelte';
  import TrustedToolsSection from './settings/TrustedToolsSection.svelte';
  import MCPServersSection from './settings/MCPServersSection.svelte';
  import GeneralSettings from './settings/GeneralSettings.svelte';
  import { settings, DEFAULT_WORKSPACE_ID } from './store';
  import { tierAllows } from './tier';

  interface Props {
    providers?: string[];
    models?: string[];
    busy?: boolean;
    outputDir?: string;
    onReset?: () => void;
    onModelsRefreshed?: (provider: string) => void;
    mode?: 'workspace' | 'global';
  }

  let {
    providers = [],
    models = [],
    busy = false,
    outputDir = '',
    onReset = () => {},
    onModelsRefreshed = () => {},
    mode = 'global'
  }: Props = $props();

  // "models" — provider / model / system / sampling / thinking.
  // "agents" — personas, knowledge, tools (workspace) OR trusted (global).
  // "mcp"    — MCP server lifecycle. Workspace-only (server attach
  //            scoping is global today, but the tab still makes sense in
  //            the right pane since it directly affects the tools the
  //            active workspace can use; future per-workspace server
  //            scoping will land naturally here).
  // "general" — appearance / output / reset. Global only.
  const {
    elements: { root: tabsRoot, list: tabsList, trigger: tabsTrigger, content: tabsContent },
    states: { value: activeTab },
  } = createTabs({ defaultValue: 'models' });

  // Default's sidebar edits, except provider and model, live in sessionOverrides.
  let sessionScoped = $derived(mode === 'workspace' && $settings.activeWorkspaceId === DEFAULT_WORKSPACE_ID);

  let showMcp = $derived(mode === 'workspace' && tierAllows($settings.uiTier, 'mcpServers'));
  // Entries stay visible at any tier: they skip the permission prompt, so
  // the user must always be able to revoke them.
  let showTrusted = $derived(
    mode === 'global' &&
    (tierAllows($settings.uiTier, 'trustedTools') || ($settings.autoApproveTools ?? []).length > 0)
  );
  // In global mode the Roles tab holds only the trusted-tools section.
  let showRoles = $derived(mode === 'workspace' || showTrusted);

  // A tier change can remove the open tab; melt then renders no content.
  $effect(() => {
    if (($activeTab === 'mcp' && !showMcp) || ($activeTab === 'agents' && !showRoles)) {
      activeTab.set('models');
    }
  });
</script>

<div class="flex flex-col h-full bg-bg-elev border-l border-border overflow-y-auto" use:melt={$tabsRoot}>
  <div class="px-3.5 pt-3.5 pb-2 font-semibold text-[0.9rem]">Settings</div>
  <div use:melt={$tabsList} class="flex border-b border-border px-2 gap-0.5" aria-label="Settings tabs">
    <button class="tab-trigger" use:melt={$tabsTrigger('models')}>Models</button>
    {#if showRoles}
      <button class="tab-trigger" use:melt={$tabsTrigger('agents')}>Roles</button>
    {/if}
    {#if showMcp}
      <button class="tab-trigger" use:melt={$tabsTrigger('mcp')}>MCP</button>
    {/if}
    {#if mode === 'global'}
      <button class="tab-trigger" use:melt={$tabsTrigger('general')}>General</button>
    {/if}
  </div>

  <!-- Models tab -->
  <div use:melt={$tabsContent('models')}>
    {#if sessionScoped}
      <p class="px-3.5 pt-2.5 text-[0.72rem] text-fg-faint leading-snug">
        Default workspace: system prompt, sampling and thinking reset on restart.
        Provider and model are saved. Set lasting values in Margo &gt; Settings.
      </p>
    {/if}
    <ProviderSettings {providers} {models} {busy} {mode} {onModelsRefreshed} />
  </div>

  <!-- Roles tab -->
  <div use:melt={$tabsContent('agents')}>
    {#if mode === 'workspace'}
      <PersonasSection />
      <KnowledgeSection />
      <ToolsSection />
    {/if}
    {#if showTrusted}
      <TrustedToolsSection />
    {/if}
  </div>

  <!-- MCP tab — workspace mode only (status is global, but the user
       reaches this UI from the workspace sidebar). -->
  {#if showMcp}
    <div use:melt={$tabsContent('mcp')}>
      <MCPServersSection />
    </div>
  {/if}

  <!-- General tab — global mode only -->
  {#if mode === 'global'}
    <div use:melt={$tabsContent('general')}>
      <GeneralSettings {outputDir} {onReset} />
    </div>
  {/if}
</div>
