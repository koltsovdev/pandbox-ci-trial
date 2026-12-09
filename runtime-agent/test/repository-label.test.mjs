import test from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { chmod, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { repositoryLabel, repositoryLabelFromRemote } from '../src/agent.mjs';

const execFileAsync = promisify(execFile);

test('repository labels preserve namespaces and discard credentials and URL suffixes', () => {
	assert.equal(repositoryLabelFromRemote('https://user:secret@gitlab.com/group/subgroup/repo.git?token=fixture-secret#fragment'), 'group/subgroup/repo');
	assert.equal(repositoryLabelFromRemote('ssh://git@gitlab.com/group/subgroup/repo.git'), 'group/subgroup/repo');
	assert.equal(repositoryLabelFromRemote('git@gitlab.com:group/subgroup/repo.git'), 'group/subgroup/repo');
	assert.equal(repositoryLabelFromRemote('file:///workspace/repo'), 'workspace/repo');
	assert.equal(repositoryLabelFromRemote('https://gitlab.com/group/%2e%2e/repo.git'), '');
});

test('repository lookup uses trusted git in the payload identity', async () => {
	const root = await mkdtemp(join(tmpdir(), 'pandbox-repository-label-'));
	const uid = process.getuid() === 0 ? 1000 : process.getuid();
	const gid = process.getgid() === 0 ? 1000 : process.getgid();
	const repo = join(root, 'repo');
	const emptyRepo = join(root, 'empty-repo');
	const tools = join(root, 'tools');
	const marker = join(root, 'untrusted-git-ran');
	try {
		await chmod(root, 0o777);
		await mkdir(tools, { mode: 0o777 });
		await writeFile(join(tools, 'git'), `#!/bin/sh\ntouch '${marker}'\nexit 0\n`, { mode: 0o755 });
		await execFileAsync('/usr/bin/git', ['init', repo], { uid, gid, env: { PATH: '/usr/bin:/bin', HOME: '/tmp' } });
		await execFileAsync('/usr/bin/git', ['init', emptyRepo], { uid, gid, env: { PATH: '/usr/bin:/bin', HOME: '/tmp' } });
		await execFileAsync('/usr/bin/git', ['-C', repo, 'remote', 'add', 'origin', 'https://gitlab.com/group/subgroup/repo.git?token=secret'], { uid, gid, env: { PATH: '/usr/bin:/bin', HOME: '/tmp' } });
		const oldPath = process.env.PATH;
		process.env.PATH = `${tools}:${oldPath}`;
		try {
			assert.deepEqual(await repositoryLabel(repo, { uid, gid, home: '/tmp' }), { status: 'found', label: 'group/subgroup/repo' });
		} finally {
			process.env.PATH = oldPath;
		}
		await assert.rejects(import('node:fs/promises').then(({ stat }) => stat(marker)), error => error.code === 'ENOENT');
		assert.deepEqual(await repositoryLabel(emptyRepo, { uid, gid, home: '/tmp' }), { status: 'none' });
		assert.deepEqual(await repositoryLabel(root, { uid, gid, home: '/tmp' }), { status: 'error' });
	} finally {
		await execFileAsync('/bin/rm', ['-rf', '--', repo, emptyRepo], { uid, gid }).catch(() => {});
		await rm(root, { recursive: true, force: true });
	}
});
