// The console imports exactly this module (manifest `ui.entry`, served at
// /api/v1/plugins/memory/ui/index.js). A slot names its component in the
// manifest — `ui.slots` maps a slot id to an exported name, so "MemoryInvocationPanel"
// is what fills the `invocation.panel` slot — and since manifest API 1.1 a page names its
// component too, through `ui.pages[].component`, which is how "MemoriesPage" fills
// the page "/". React and the SDK stay external; this file must export components
// only, nothing with side effects.
export { MemoriesPage } from './MemoriesPage';
export { SetupPage } from './SetupPage';
export { DreamingPage } from './DreamingPage';
export { MemoryInvocationPanel } from './MemoryInvocationPanel';
export { MemoryPersonaPanel } from './MemoryPersonaPanel';
export { MemoryAgentPanel } from './MemoryAgentPanel';
export type { MemoryInvocationPanelProps } from './MemoryInvocationPanel';
export type { MemoryPersonaPanelProps } from './MemoryPersonaPanel';
export type { MemoryAgentPanelProps } from './MemoryAgentPanel';
