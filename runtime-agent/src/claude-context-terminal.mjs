import { contextSettings } from './claude-context.mjs';
import { configureTerminal } from './claude-terminal-settings.mjs';
await configureTerminal(contextSettings());
