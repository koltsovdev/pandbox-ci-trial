import {join, relative, isAbsolute} from 'node:path';

const GUIDE_HELPER_TIMEOUT_MS = 5000;
export function instructionDirectory(instructions, environment, home = environment.HOME || '/home/sandbox') {
  return environment[instructions.variable] || join(home, instructions.directory);
}

export const guideFailureCode = error => typeof error?.code === 'string' && /^[A-Za-z_]{1,64}$/.test(error.code) ? error.code : 'guide_write_failed';

function helperArguments(profile, instructions) {
  const name = relative(profile.home, instructionDirectory(instructions, profile.environment, profile.home));
  if (!name || name === '..' || name.startsWith('../') || isAbsolute(name)) throw Object.assign(Error('Agent context home is invalid'), {code:'agent_context_path_invalid'});
  return ['agent-guide', '-root', profile.home, '-name', name, '-files', instructions.files.join(',')];
}

async function writeGuide(instructions, profile, guide, startFileHelper) {
  const helper = startFileHelper('guide', helperArguments(profile, instructions), 1);
  const timer = setTimeout(() => { void helper.abort(); }, GUIDE_HELPER_TIMEOUT_MS);
  try {
    await helper.write(Buffer.from(guide));
    helper.child.stdin.end();
    await helper.completed;
  } finally { clearTimeout(timer); }
}

// Discovery and failure isolation use the same path for every registry entry.
export async function writeAgentGuides(agents, profile, guide, {startFileHelper, reportFailure = () => {}}) {
  for (const [kind, {instructions}] of Object.entries(agents)) {
    try { await writeGuide(instructions, profile, guide, startFileHelper); }
    catch (error) {
      // Reporting must never turn a refused instruction write into a launch gate.
      try { await reportFailure(kind, guideFailureCode(error)); } catch { /* Best effort audit. */ }
    }
  }
}
