import { instructionDirectory } from './agent-guide.mjs';
import { constants } from 'node:fs';
import { mkdir, open } from 'node:fs/promises';
import { join } from 'node:path';

// Terminal Claude reads the managed threshold from the user settings file;
// headless turns receive it as a flag and never touch this file.
function terminalSettingsWarning(error) {
  const code = error.code === 'ELOOP' ? 'settings_symlink' :
    error instanceof SyntaxError || error.code === 'INVALID_SETTINGS' ? 'settings_invalid' : 'settings_io_error';
  console.warn('Claude context settings warning (' + code + '): could not apply managed settings; starting Claude.');
}
const NEW_SETTINGS_MODE = 0o600;
const settingsError = (message, code) => Object.assign(Error(message), {code});
// The settings are written through the opened file, never by pathname:
// O_NOFOLLOW leaves a symlinked settings.json alone (settings_symlink), and a
// path replaced after open is never touched. O_RDWR keeps a read-only file
// unchanged. Only a file this launch created with O_EXCL counts as empty
// settings; an existing file that is empty, partly written or unreadable is
// reported and left unchanged. The write itself is not atomic.
async function openTerminalSettings(path) {
  try { return {file: await open(path, constants.O_RDWR | constants.O_NOFOLLOW), created: false}; }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  return {file: null, created: false};
}
async function createTerminalSettings(path) {
  try { return {file: await open(path, constants.O_RDWR | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, NEW_SETTINGS_MODE), created: true}; }
  catch (error) {
    if (error.code !== 'EEXIST') throw error;
    // Another launch created it first: read what it holds, never assume {}.
    const opened = await openTerminalSettings(path);
    if (!opened.file) throw settingsError('settings removed during update', 'ESTALE');
    return opened;
  }
}
async function readTerminalSettings(file) {
  if (!(await file.stat()).isFile()) throw settingsError('settings is not a regular file', 'INVALID_SETTINGS');
  const value = JSON.parse(await file.readFile('utf8'));
  if (!value || Array.isArray(value) || typeof value !== 'object') throw settingsError('invalid settings shape', 'INVALID_SETTINGS');
  return value;
}
// Returns false when the managed key already matches, so no write happens.
function applyManagedSetting(value, settings) {
  if (settings.auto_compact ? value.autoCompactWindow === settings.threshold : !Object.hasOwn(value, 'autoCompactWindow')) return false;
  if (settings.auto_compact) value.autoCompactWindow = settings.threshold;
  else delete value.autoCompactWindow;
  return true;
}
async function writeTerminalSettings(file, value) {
  // Claude Code writes the same two-space layout.
  const data = Buffer.from(JSON.stringify(value, null, 2) + '\n');
  let offset = 0;
  while (offset < data.length) {
    const {bytesWritten} = await file.write(data, offset, data.length - offset, offset);
    if (!bytesWritten) throw settingsError('settings write made no progress', 'EIO');
    offset += bytesWritten;
  }
  await file.truncate(data.length);
}
export async function configureTerminal(settings, environment = process.env, warn = terminalSettingsWarning) {
  let file;
  try {
    const directory = instructionDirectory({variable: 'CLAUDE_CONFIG_DIR', directory: '.claude'}, environment);
    await mkdir(directory, {recursive: true, mode: 0o700});
    const path = join(directory, 'settings.json');
    let opened = await openTerminalSettings(path);
    if (!opened.file) {
      if (!applyManagedSetting({}, settings)) return; // nothing to record: no file
      opened = await createTerminalSettings(path);
    }
    file = opened.file;
    const value = opened.created ? {} : await readTerminalSettings(file);
    if (applyManagedSetting(value, settings)) await writeTerminalSettings(file, value);
  } catch (error) {
    warn(error);
  } finally {
    if (file) await file.close().catch(error => warn(error));
  }
}
