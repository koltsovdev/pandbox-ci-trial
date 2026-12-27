#!/usr/bin/env python3
"""Controlled failures of the canonical prepared updater; Docker tests are separate."""
import contextlib
import copy
import datetime
import time
import io
import errno
import fcntl
import importlib.util
import json
import os
import re
import runpy
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import tarfile
import unittest
from unittest.mock import patch
from unittest.mock import Mock
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).parent))
import update_diagnostics
import update_engine
import coordination
import desktop_binds
import release
spec = importlib.util.spec_from_file_location('update', Path(__file__).with_name('prepared-update.py'))
u = importlib.util.module_from_spec(spec)
spec.loader.exec_module(u)


def image(number):
    return 'sha256:' + f'{number:064x}'


PROBE_SOCKET_KEY = 'PANDBOX_ENVIRONMENT_PROBE_SOCKET'
PROBE_SOCKET_PATH = '/var/lib/pandbox/ipc/probe/confirmation.sock'


class SystemdPool(unittest.TestCase):
    def test_budget_and_host_boundary(self):
        pool = u.systemd_pool
        self.assertEqual(pool.limits(dict(NCPU=10, MemTotal=27269222400)), (750, 20804 << 20))
        self.assertEqual(pool.limits(dict(NCPU=1, MemTotal=2 << 30)), (50, 1 << 30))
        with patch.object(pool, 'local_systemd', return_value=False):
            self.assertEqual(pool.prepare('ignored', {}), {})
        with patch.object(pool, 'local_systemd', return_value=True):
            self.assertEqual(pool.prepare('ignored', dict(CgroupDriver='cgroupfs')), {})
            with self.assertRaises(ValueError):
                pool.prepare('../foreign', dict(CgroupDriver='systemd', CgroupVersion='2'))
            with self.assertRaisesRegex(ValueError, 'rootful'):
                pool.prepare('a' * 32, dict(CgroupDriver='systemd', CgroupVersion='2', SecurityOptions=['name=rootless']))

    def test_only_a_verified_owned_slice_is_mounted(self):
        pool = u.systemd_pool
        info = dict(CgroupDriver='systemd', CgroupVersion='2', NCPU=10, MemTotal=20 << 30)
        installation = 'a' * 32
        name = 'pandbox' + installation + '.slice'
        with tempfile.TemporaryDirectory() as directory, patch.object(pool, 'local_systemd', return_value=True), \
                patch.object(pool, 'UNITS', Path(directory)), patch.object(pool, 'CGROUPS', Path(directory) / 'cgroups'):
            group, unit = pool.CGROUPS / name, pool.UNITS / name
            def control(*args):
                if args[0] == 'list-unit-files':
                    return ''
                if args[0] == 'show':
                    return {'--property=ControlGroup': '/' + name, '--property=UnitFileState': 'enabled',
                            '--property=NeedDaemonReload': 'no'}[args[2]]
                if args == ('enable', '--now', name) and not group.exists():
                    group.mkdir(parents=True)
                    (group / 'cgroup.events').write_text('populated 1')
                    (group / 'cpu.max').write_text('750000 100000')
                    (group / 'memory.max').write_text(str(16 << 30))
                    (group / 'memory.swap.max').write_text('0')
                self.assertIn(args[0], ('daemon-reload', 'enable'))
            with patch.object(pool, 'control', side_effect=control) as systemctl:
                overlay = pool.prepare(installation, info)
                systemctl.reset_mock()
                self.assertEqual(overlay, pool.prepare(installation, info))
                self.assertTrue(all(call.args[0] == 'show' for call in systemctl.call_args_list))
                self.assertEqual(set(overlay), set(u.SERVICES))
                for service in u.SERVICES:
                    self.assertEqual(overlay[service]['volumes'], [dict(type='bind', source=str(group),
                        target='/run/pandbox-slice', read_only=True, bind=dict(create_host_path=False))])
                original = unit.read_text()
                for line in ('Before=docker.service', 'CPUQuota=750%', 'MemoryMax=17179869184', 'MemorySwapMax=0'):
                    self.assertIn(line, original.splitlines())
                # A newer kernel can report slightly more available memory.
                # Keep the tighter, live budget through an ordinary update.
                for larger in (dict(info, NCPU=12), dict(info, MemTotal=info['MemTotal'] + 2 * pool.MIB)):
                    self.assertEqual(pool.prepare(installation, larger), overlay)
                self.assertTrue(all(call.args[0] == 'show' for call in systemctl.call_args_list))
                for smaller in (dict(info, NCPU=3), dict(info, MemTotal=info['MemTotal'] - 2 * pool.MIB)):
                    with self.assertRaisesRegex(pool.BusySlice, 'close sandboxes'):
                        pool.prepare(installation, smaller)
                self.assertEqual(unit.read_text(), original)
                (group / 'memory.max').write_text('max')
                with self.assertRaisesRegex(ValueError, 'did not apply'):
                    pool.prepare(installation, info)
                unit.write_text('# foreign')
                with self.assertRaisesRegex(ValueError, 'unmanaged'):
                    pool.prepare(installation, info)
                self.assertEqual(unit.read_text(), '# foreign')



class SliceHost:
    """Temporary unit and cgroup directories with a recorded fake systemctl."""

    INSTALLATION = 'b' * 32
    INFO = dict(CgroupDriver='systemd', CgroupVersion='2', NCPU=10, MemTotal=20 << 30)

    def __init__(self, case):
        self.pool = u.systemd_pool
        directory = Path(case.enterContext(tempfile.TemporaryDirectory()))
        self.units, self.cgroups = directory / 'units', directory / 'cgroups'
        self.units.mkdir()
        self.cgroups.mkdir()
        self.name = self.pool.slice_name(self.INSTALLATION)
        self.unit, self.group = self.units / self.name, self.cgroups / self.name
        self.listed, self.enabled, self.reload, self.populated = [], False, 'no', False
        self.calls = []
        case.enterContext(patch.object(self.pool, 'local_systemd', return_value=True))
        case.enterContext(patch.object(self.pool, 'UNITS', self.units))
        case.enterContext(patch.object(self.pool, 'CGROUPS', self.cgroups))
        case.enterContext(patch.object(self.pool, 'control', side_effect=self.control))

    def control(self, *args):
        self.calls.append(args)
        if args[0] == 'list-unit-files':
            return '\n'.join(name + ' enabled' for name in self.listed)
        if args[0] == 'show':
            return {'--property=ControlGroup': '/' + self.name if self.group.exists() else '',
                    '--property=UnitFileState': 'enabled' if self.enabled else 'disabled',
                    '--property=NeedDaemonReload': self.reload}[args[2]]
        if args[0] == 'daemon-reload':
            self.reload = 'no'
            return ''
        assert args == ('enable', '--now', self.name), args
        # systemd applies the installed unit to the slice cgroup.
        lines = self.unit.read_text().splitlines()
        value = {line.split('=', 1)[0]: line.split('=', 1)[1] for line in lines if '=' in line}
        self.cgroup(int(value['CPUQuota'].rstrip('%')) * 1000, value['MemoryMax'])
        self.enabled = True
        return ''

    def cgroup(self, quota, memory, period='100000', swap='0'):
        self.group.mkdir(exist_ok=True)
        (self.group / 'cgroup.events').write_text('populated %d\nfrozen 0\n' % self.populated)
        (self.group / 'cpu.max').write_text(f'{quota} {period}\n')
        (self.group / 'memory.max').write_text(f'{memory}\n')
        (self.group / 'memory.swap.max').write_text(swap + '\n')

    def occupy(self):
        self.populated = True
        events = self.group / 'cgroup.events'
        events.write_text(events.read_text().replace('populated 0', 'populated 1'))

    def prepare(self, **info):
        return self.pool.prepare(self.INSTALLATION, dict(self.INFO, **info))

    def verbs(self):
        return [call[0] for call in self.calls]


class SystemdPoolRefusals(unittest.TestCase):
    def setUp(self):
        self.host = SliceHost(self)

    def test_unit_path_must_be_an_owned_regular_file(self):
        host = self.host
        host.unit.symlink_to(host.units / 'elsewhere.slice')
        with self.assertRaisesRegex(ValueError, 'unexpected systemd unit path'):
            host.prepare()
        host.unit.unlink()
        host.unit.mkdir()
        with self.assertRaisesRegex(ValueError, 'unexpected systemd unit path'):
            host.prepare()
        host.unit.rmdir()
        content = host.pool.unit_content(host.INSTALLATION, 750, 16 << 30)
        host.unit.write_text(content)
        for mode in (0o664, 0o646):
            host.unit.chmod(mode)
            with self.assertRaisesRegex(ValueError, 'unmanaged'):
                host.prepare()
        host.unit.chmod(0o644)
        with patch.object(host.pool.os, 'geteuid', return_value=os.geteuid() + 1):
            with self.assertRaisesRegex(ValueError, 'unmanaged'):
                host.prepare()
        self.assertEqual(host.unit.read_text(), content)
        self.assertNotIn('enable', host.verbs())

    def test_a_name_taken_without_our_unit_is_refused(self):
        host = self.host
        host.listed = [host.name]
        with self.assertRaisesRegex(ValueError, 'already in use'):
            host.prepare()
        host.listed = []
        host.group.mkdir()
        with self.assertRaisesRegex(ValueError, 'already in use'):
            host.prepare()
        # A unit without this installation's header is not ours either.
        host.unit.write_text(host.pool.unit_content('c' * 32, 750, 16 << 30))
        with self.assertRaisesRegex(ValueError, 'unmanaged'):
            host.prepare()
        self.assertEqual(list(host.units.iterdir()), [host.unit])
        self.assertNotIn('enable', host.verbs())

    def test_an_occupied_slice_keeps_only_exact_live_limits(self):
        host = self.host
        host.prepare(NCPU=4)
        installed = host.unit.read_text()
        host.occupy()
        # More capacity keeps the occupied slice while its limits agree.
        self.assertEqual(host.prepare(), host.pool.bindings(host.INSTALLATION))
        quota, memory = host.pool.limits(dict(host.INFO, NCPU=4))
        for live in (dict(swap='max'), dict(period='50000'), dict(quota=quota * 1000 + 500),
                     dict(quota=10_000)):
            with self.subTest(**live):
                host.cgroup(**dict(dict(quota=quota * 1000, memory=memory), **live))
                with self.assertRaises(host.pool.BusySlice):
                    host.prepare()
        host.cgroup(quota * 1000, memory)
        for state in (dict(enabled=False), dict(reload='yes')):
            with self.subTest(**state), patch.multiple(host, **state):
                with self.assertRaises(host.pool.BusySlice):
                    host.prepare()
        self.assertEqual(host.unit.read_text(), installed)

    def test_an_installed_unit_needs_the_memory_floor(self):
        host = self.host
        small = host.pool.POOL_MIN_MEMORY_BYTES
        self.assertEqual(host.prepare(MemTotal=small), {})
        self.assertEqual(host.calls, [])
        host.prepare()
        with self.assertRaisesRegex(ValueError, 'no longer has enough memory'):
            host.prepare(MemTotal=small)

    def test_a_pending_reload_activates_the_same_unit_again(self):
        host = self.host
        overlay = host.prepare()
        host.calls.clear()
        self.assertEqual(host.prepare(), overlay)
        self.assertNotIn('daemon-reload', host.verbs())
        host.reload = 'yes'
        self.assertEqual(host.prepare(), overlay)
        self.assertEqual([verb for verb in host.verbs() if verb != 'show'], ['daemon-reload', 'enable'])

    def test_an_unapplied_limit_is_refused(self):
        host = self.host
        host.prepare()
        (host.group / 'memory.swap.max').write_text('max\n')
        with self.assertRaisesRegex(ValueError, 'did not apply'):
            host.prepare()

    def test_a_failed_write_leaves_neither_a_temporary_file_nor_a_unit(self):
        host = self.host
        with patch.object(host.pool.os, 'replace', side_effect=OSError(errno.EIO, 'fixture')):
            with self.assertRaises(OSError):
                host.prepare()
        self.assertEqual(list(host.units.iterdir()), [])
        synced = []
        fsync = os.fsync
        with patch.object(host.pool.os, 'fsync', side_effect=lambda fd: (synced.append(stat.S_ISDIR(os.fstat(fd).st_mode)), fsync(fd))):
            host.prepare()
        # The unit file first, then its directory.
        self.assertEqual(synced, [False, True])
        self.assertEqual(oct(host.unit.stat().st_mode & 0o777), '0o644')
        self.assertEqual(list(host.units.iterdir()), [host.unit])

    def test_a_check_takes_the_same_decision_without_changing_the_unit(self):
        host = self.host
        check = lambda **info: host.pool.prepare(host.INSTALLATION, dict(host.INFO, **info), apply=False)
        self.assertEqual(check(), host.pool.bindings(host.INSTALLATION))
        self.assertEqual(list(host.units.iterdir()), [])
        self.assertFalse(host.group.exists())
        host.prepare(NCPU=4)
        installed = host.unit.read_text()
        host.calls.clear()
        # Resizing a free slice is allowed later; the check leaves it as is.
        self.assertEqual(check(), host.pool.bindings(host.INSTALLATION))
        self.assertEqual(host.unit.read_text(), installed)
        self.assertLessEqual(set(host.verbs()), {'show'})
        host.occupy()
        with self.assertRaises(host.pool.BusySlice):
            check(NCPU=2)
        # An unchanged active unit is read back, so a broken limit is found early.
        (host.group / 'memory.swap.max').write_text('max\n')
        with self.assertRaisesRegex(ValueError, 'did not apply'):
            check(NCPU=4)
        (host.group / 'memory.swap.max').write_text('0\n')
        host.reload = 'yes'
        self.assertEqual(check(NCPU=4), host.pool.bindings(host.INSTALLATION))
        self.assertEqual(host.reload, 'yes')
        self.assertNotIn('enable', host.verbs())
        self.assertNotIn('daemon-reload', host.verbs())
        self.assertEqual(host.unit.read_text(), installed)

    def test_an_occupied_slice_is_not_reloaded_over_other_live_limits(self):
        host = self.host
        host.prepare()
        installed = host.unit.read_text()
        quota, memory = host.pool.limits(host.INFO)
        host.occupy()
        # The unit file is already the target, as after an interrupted change.
        host.reload = 'yes'
        for live in (dict(quota=quota * 1000 // 2), dict(period='50000'), dict(memory=memory // 2), dict(swap='max')):
            with self.subTest(**live):
                host.cgroup(**dict(dict(quota=quota * 1000, memory=memory), **live))
                host.calls.clear()
                for apply in (False, True):
                    with self.assertRaises(host.pool.BusySlice):
                        host.pool.prepare(host.INSTALLATION, host.INFO, apply=apply)
                self.assertLessEqual(set(host.verbs()), {'show'})
                self.assertEqual(host.unit.read_text(), installed)
        # The same live limits: the pending reload completes as usual.
        host.cgroup(quota * 1000, memory)
        self.assertEqual(host.prepare(), host.pool.bindings(host.INSTALLATION))
        self.assertIn('daemon-reload', host.verbs())

    def test_no_write_or_activation_starts_without_time_to_finish_it(self):
        host = self.host
        now = time.monotonic()
        with patch.object(host.pool.time, 'monotonic', return_value=now):
            for deadline in (now, now + host.pool.ACTIVATION_RESERVE_SECONDS - 1):
                with self.assertRaises(host.pool.SystemctlError) as caught:
                    host.pool.prepare(host.INSTALLATION, host.INFO, deadline=deadline)
                self.assertEqual(caught.exception.reason, 'deadline')
            self.assertEqual(list(host.units.iterdir()), [])
            self.assertNotIn('daemon-reload', host.verbs())
            # A check needs no such reserve, and enough time lets the write start.
            host.pool.prepare(host.INSTALLATION, host.INFO, apply=False, deadline=now + 1)
            host.pool.prepare(host.INSTALLATION, host.INFO, deadline=now + host.pool.ACTIVATION_RESERVE_SECONDS)
        self.assertTrue(host.unit.exists())


class SystemctlReasons(unittest.TestCase):
    def test_each_failure_names_only_its_verb_and_outcome(self):
        pool = u.systemd_pool
        secret = 'fixture-private-output'
        for side_effect, reason, message in (
                (subprocess.CalledProcessError(4, ['systemctl'], output=secret, stderr=secret), 'failed',
                 'systemctl show failed with exit status 4'),
                (subprocess.TimeoutExpired(['systemctl'], 10, output=secret, stderr=secret), 'timed out',
                 'systemctl show timed out'),
                (FileNotFoundError(errno.ENOENT, secret), 'could not run', 'systemctl show could not run')):
            with self.subTest(reason=reason), patch.object(pool.subprocess, 'run', side_effect=side_effect):
                with self.assertRaises(pool.SystemctlError) as caught:
                    pool.control('show', 'unit.slice', '--property=ControlGroup', '--value')
                self.assertEqual((caught.exception.verb, caught.exception.reason), ('show', reason))
                self.assertEqual(str(caught.exception), message)
                self.assertIsNone(caught.exception.__cause__)
                self.assertTrue(caught.exception.__suppress_context__)
                self.assertNotIn(secret, str(caught.exception))

    def test_the_calls_of_one_preparation_share_the_callers_deadline(self):
        pool = u.systemd_pool
        timeouts = []
        def run(args, timeout, **kwargs):
            timeouts.append(timeout)
            raise subprocess.TimeoutExpired(args, timeout)
        token = pool.DEADLINE.set(1000.0)
        self.addCleanup(pool.DEADLINE.reset, token)
        with patch.object(pool.subprocess, 'run', side_effect=run):
            for now, reason in ((970.0, 'timed out'), (996.0, 'deadline'), (1000.0, 'deadline')):
                with self.subTest(now=now), patch.object(pool.time, 'monotonic', return_value=now):
                    with self.assertRaises(pool.SystemctlError) as caught:
                        pool.control('daemon-reload')
                    self.assertEqual(caught.exception.reason, reason)
        # The full step limit, then only the remaining time; none once it is over.
        self.assertEqual(timeouts, [pool.SYSTEMCTL_TIMEOUT_SECONDS, 4.0])
        host = SliceHost(self)
        deadline = time.monotonic() + 600
        with patch.object(pool, 'control', side_effect=lambda *args: (host.calls.append(pool.DEADLINE.get()), host.control(*args))[1]):
            host.pool.prepare(host.INSTALLATION, host.INFO, deadline=deadline)
        self.assertEqual(set(call for call in host.calls if not isinstance(call, tuple)), {deadline})
        self.assertEqual(pool.DEADLINE.get(), 1000.0)

class ComposeEnvironmentContract(unittest.TestCase):
    def test_application_compose_environment_keys_are_classified(self):
        # Fixed and computed keys keep their existing updater comparisons.
        fixed_and_computed = {
            'pandbox': {
                'DOCKER_HOST', 'PANDBOX_ENCRYPTION_KEY_FILE',
            },
            'tool-worker': {
                'BUILDX_CONFIG', 'DOCKER_CONFIG', 'PANDBOX_TOOL_WORKER_HEARTBEAT_FILE',
                'TMPDIR', 'XDG_CACHE_HOME', 'npm_config_cache',
            },
        }
        shared = {
            'PANDBOX_DEPLOYMENT_OWNER', 'PANDBOX_ENGINE_ID', 'PANDBOX_MONGO_URI',
            'PANDBOX_RESOURCE_LABELS', 'PANDBOX_SANDBOX_BASE_IMAGE', 'PANDBOX_TOOL_PLATFORM',
        }
        settings = (u.ENVIRONMENT - u.RETIRED_KEYS) | set(u.OPTIONAL_LOGGING)
        constants = set(u.RELEASE_CONSTANTS)
        self.assertEqual(u.RELEASE_CONSTANTS[PROBE_SOCKET_KEY], PROBE_SOCKET_PATH)
        compose = Path(__file__).with_name('compose.yaml').read_text()
        # Installed updaters check every rendered key against the running
        # services. Keep the base environment from the compatible updater
        # frozen here. New host observations belong in launch overrides.
        compatible = {
            'GRAYLOG_ADDR', 'GRAYLOG_ENV', 'GRAYLOG_TRANSPORT', 'GRAYLOG_ENDPOINT',
            'GRAYLOG_OUTBOX_DIR', 'PANDBOX_LOG_LEVEL', 'PANDBOX_DEPLOYMENT_OWNER',
            'PANDBOX_MONGO_URI', 'PANDBOX_SANDBOX_BASE_IMAGE', 'PANDBOX_ENVIRONMENT_PROBE_SOCKET',
            'PANDBOX_CODEX_CATALOG_URL', 'PANDBOX_GITLAB_CLI_CATALOG_URL', 'PANDBOX_ENGINE_ID',
            'PANDBOX_TOOL_PLATFORM', 'PANDBOX_RESOURCE_LABELS',
        }
        service_keys = {
            'pandbox': {'PANDBOX_ENCRYPTION_KEY_FILE', 'DOCKER_HOST', 'PANDBOX_PUBLIC_ORIGIN', 'PANDBOX_GITLAB_URL'},
            'tool-worker': {'PANDBOX_TOOL_WORKER_HEARTBEAT_FILE', 'DOCKER_CONFIG', 'BUILDX_CONFIG',
                            'XDG_CACHE_HOME', 'npm_config_cache', 'TMPDIR'},
        }
        _, marker, services = compose.partition('\nservices:\n')
        self.assertTrue(marker, 'expected the Compose services mapping')
        services = re.split(r'(?m)^(?=\S)', services, maxsplit=1)[0]
        blocks = re.split(r'(?m)^  (?=\S)', services)
        seen_settings = set()
        seen_constants = set()
        for service in u.SERVICES:
            with self.subTest(service=service):
                block, = [block for block in blocks if block.startswith(service + ':\n')]
                fields = re.split(r'(?m)^    (?=\S)', block)
                environment, = [field for field in fields if field.startswith('environment:\n')]
                keys = set()
                # Compose uses a block mapping here. Fail on unfamiliar syntax
                # so the guard cannot silently skip an environment entry.
                for line in environment.splitlines()[1:]:
                    if not line.strip() or line.lstrip().startswith('#'):
                        continue
                    entry = re.fullmatch(r'      ([A-Za-z_][A-Za-z0-9_]*):[ \t]+(\S.*)', line)
                    self.assertIsNotNone(entry, f'{service} has an unsupported environment entry')
                    key = entry[1]
                    self.assertNotIn(key, keys)
                    keys.add(key)
                    if key in constants:
                        expected = u.RELEASE_CONSTANTS[key]
                        single_quoted = "'" + expected.replace("'", "''") + "'"
                        self.assertIn(entry[2].strip(), (expected, json.dumps(expected), single_quoted),
                                      f'{service}/{key} must match the release constant')
                self.assertEqual(keys, compatible | service_keys[service])
                known = shared | fixed_and_computed[service]
                self.assertEqual((known | set(u.OPTIONAL_LOGGING) | {PROBE_SOCKET_KEY}) - keys, set())
                seen_settings.update(keys & settings)
                seen_constants.update(keys & constants)
                self.assertEqual(keys - settings - constants - known, set(),
                                 f'{service} has unclassified environment keys')
                volumes, = [field for field in fields if field.startswith('volumes:\n')]
                self.assertIn('      - pandbox-probe-ipc:/var/lib/pandbox/ipc', volumes.splitlines())
                # Only the Manager reads the optional metrics settings, read-only.
                metrics = '      - ${PANDBOX_STATE_DIR:?set PANDBOX_STATE_DIR}/metrics:/run/pandbox-metrics:ro'
                self.assertEqual(metrics in volumes.splitlines(), service == 'pandbox')
        self.assertEqual(compose.count('/run/pandbox-metrics'), 1)
        self.assertEqual(seen_settings, settings)
        self.assertEqual(seen_constants, constants)


class FixedDefaultsProjection(unittest.TestCase):
    def setUp(self):
        self.labels = {u.FIXED_DEFAULTS_LABEL: u.FIXED_DEFAULTS_VERSION}
        self.image = image(7)
        self.engine = Mock()
        self.baked = {'PANDBOX_LISTEN_ADDR': '0.0.0.0:8080', 'PANDBOX_WEB_DIR': '/app/web'}
        self.engine.inspect.return_value = {'Id': self.image, 'Config': {'Labels': self.labels,
                                                                        'Env': [f'{k}={v}' for k, v in self.baked.items()]}}
        self.installation = {'url': 'https://fixture.invalid'}
        self.saved = dict(u.RETIRED_ENVIRONMENT['pandbox'], PANDBOX_COOKIE_SECURE='true')
        self.saved.update(u.RETIRED_ENVIRONMENT['tool-worker'])

    def project(self, service, env, labels, saved):
        env = dict(self.baked, **env) if service == 'pandbox' else env
        return u.fixed_defaults_environment(self.engine, self.installation, service, env, labels, self.image, saved)

    def test_fixed_candidate_keeps_legacy_projection_for_rollback(self):
        before = dict(self.saved)
        for service, values in u.RETIRED_ENVIRONMENT.items():
            old = {key: self.saved[key] for key in values}
            if service == 'pandbox':
                old.update(self.baked)
            self.assertEqual(self.project(service, old, {}, self.saved), old)
            self.assertEqual(self.project(service, {}, self.labels, self.saved), old)
            self.assertEqual(self.project(service, old, {}, self.saved), old)
        self.assertEqual(self.saved, before)
        self.engine.inspect.assert_called_once_with('image', self.image)

    def test_refuses_noncanonical_or_missing_saved_settings(self):
        for override in ({'PANDBOX_COOKIE_SECURE': 'false'}, {'PANDBOX_LIFECYCLE_WORKERS': '8'},
                         {'PANDBOX_EXECUTION_OUTPUT_STORAGE_LIMIT_BYTES': '8388608'}):
            with self.subTest(override=override), self.assertRaisesRegex(u.Refusal, 'unsupported retired installation setting'):
                self.project('pandbox', {}, self.labels, dict(self.saved, **override))
        del self.saved['PANDBOX_WORKSPACE_BUILD_CACHE']
        with self.assertRaisesRegex(u.Refusal, 'unsupported retired installation setting'):
            self.project('tool-worker', {}, self.labels, self.saved)

    def test_requires_immutable_image_proof_and_absent_live_settings(self):
        with self.assertRaisesRegex(u.Refusal, 'exposes a retired setting'):
            self.project('pandbox', {'PANDBOX_LIFECYCLE_WORKERS': '4'}, self.labels, self.saved)
        with self.assertRaisesRegex(u.Refusal, 'unproven fixed installation defaults'):
            self.project('pandbox', {}, {u.FIXED_DEFAULTS_LABEL: 'unrecognized'}, self.saved)
        self.engine = Mock()
        self.engine.inspect.return_value = {'Id': self.image, 'Config': {'Labels': {}}}
        with self.assertRaisesRegex(u.Refusal, 'unproven fixed installation defaults'):
            self.project('pandbox', {}, self.labels, self.saved)

    def test_refuses_rendered_and_live_manager_image_default_drift(self):
        with self.assertRaisesRegex(u.Refusal, 'unsupported Manager image default drift'):
            u.fixed_defaults_environment(self.engine, self.installation, 'pandbox', self.baked, self.labels,
                                         self.image, self.saved, rendered=True)
        with self.assertRaisesRegex(u.Refusal, 'unsupported Manager image default drift'):
            self.project('pandbox', {'PANDBOX_LISTEN_ADDR': '0.0.0.0:9090'}, self.labels, self.saved)
        self.engine = Mock()
        self.engine.inspect.return_value = {'Id': self.image, 'Config': {'Labels': self.labels}}
        with self.assertRaisesRegex(u.Refusal, 'unsupported Manager image default drift'):
            self.project('pandbox', {}, self.labels, self.saved)

    def test_refuses_invalid_installed_origin(self):
        self.installation['url'] = 'https://fixture.invalid/path'
        with self.assertRaisesRegex(u.Refusal, 'invalid installed origin'):
            self.project('pandbox', {}, self.labels, self.saved)

    def test_http_cookie_and_explicit_canonical_quota(self):
        self.installation['url'] = 'http://fixture.invalid:8080'
        fresh = self.project('pandbox', {}, self.labels, None)
        self.assertEqual(fresh['PANDBOX_COOKIE_SECURE'], 'false')
        self.assertEqual(fresh['PANDBOX_EXECUTION_OUTPUT_STORAGE_LIMIT_BYTES'], '')
        saved = dict(fresh, PANDBOX_EXECUTION_OUTPUT_STORAGE_LIMIT_BYTES='1073741824')
        self.assertEqual(self.project('pandbox', {}, self.labels, saved), saved)


class OriginalConfigOwnership(unittest.TestCase):
    def test_cli_failure_keeps_role_and_code_without_private_local_paths(self):
        with tempfile.TemporaryDirectory() as root:
            private = Path(root) / 'Synthetic Person canary@example.invalid'
            private.mkdir(mode=0o700)
            metadata = private / 'installation.json'
            metadata.write_text('{}')
            metadata.chmod(0o644)
            evidence = Path(root) / 'diagnostics.json'
            result = subprocess.run([sys.executable, str(Path(u.__file__)), '--capture-settings',
                                     '--state-dir', str(private), '--diagnostics', str(evidence)],
                                    capture_output=True, timeout=5)
            self.assertEqual(result.returncode, 1)
            failure = json.loads(result.stderr)
            self.assertEqual(failure['reason'], 'protected_file_permissions')
            self.assertEqual(failure['details']['input_role'], 'installation_metadata')
            exported = result.stdout + result.stderr + evidence.read_bytes()
            for secret in (str(private), 'Synthetic Person', 'canary@example.invalid'):
                self.assertNotIn(secret.encode(), exported)
            self.assertEqual(u.safe_failure('protected input: /tmp/Synthetic Person/state'),
                             'historical_failure_details_unavailable')

    def test_only_initial_root_installer_can_retain_a_callers_protected_config(self):
        path=Path('/validated/original.json')
        metadata=SimpleNamespace(st_mode=stat.S_IFREG|0o600,st_uid=12345)
        with patch.object(Path,'lstat',return_value=metadata),patch.object(u.os,'getuid',return_value=0):
            u.original_config_input(path,initial_install=True)
            with self.assertRaises(u.Refusal):u.original_config_input(path)
        with patch.object(Path,'lstat',return_value=metadata),patch.object(u.os,'getuid',return_value=54321):
            with self.assertRaises(u.Refusal):u.original_config_input(path,initial_install=True)

    def test_initial_installer_still_refuses_symlinks_and_unprotected_config(self):
        for mode in (stat.S_IFLNK|0o600,stat.S_IFDIR|0o600,stat.S_IFREG|0o644):
            with patch.object(Path,'lstat',return_value=SimpleNamespace(st_mode=mode,st_uid=12345)),patch.object(u.os,'getuid',return_value=0):
                with self.assertRaises(u.Refusal):u.original_config_input(Path('/validated/original.json'),initial_install=True)

    def test_completed_command_failure_and_unknown_timeout_remain_distinct(self):
        engine = object.__new__(u.Engine)
        result = SimpleNamespace(returncode=1,stderr='sensitive provider error',stdout='')
        with patch.object(u.subprocess, 'run', return_value=result):
            with self.assertRaisesRegex(u.CommandFailure, 'operation_failed') as caught:
                engine.call_raw(['docker','compose','up'])
            self.assertNotIn('sensitive', str(caught.exception))
        with patch.object(u.subprocess, 'run', side_effect=u.subprocess.TimeoutExpired('docker', 1)):
            with self.assertRaises(u.Refusal) as caught: engine.call_raw(['docker','compose','up'])
            self.assertNotIsInstance(caught.exception, u.CommandFailure)
        with patch.object(u.subprocess, 'run', return_value=SimpleNamespace(returncode=-15,stderr='',stdout='')):
            with self.assertRaisesRegex(u.Refusal, 'interrupted; outcome unknown') as caught:
                engine.call_raw(['docker','compose','up'])
            self.assertNotIsInstance(caught.exception, u.CommandFailure)


class FakeEngine:
    context = 'default'

    def __init__(self, fixture):
        self.fixture, self.calls = fixture, []
        self.untagged_launches = []
        self.deadline = 10**20

    def identity(self):
        return 'test-engine', 'linux/arm64'

    def inspect(self, kind, value):
        if kind == 'image':
            return copy.deepcopy(self.fixture.images[value])
        if kind == 'volume':
            return copy.deepcopy(self.fixture.volumes[value])
        return copy.deepcopy(self.fixture.containers[value])

    def call(self, args, timeout=30, env=None):
        self.calls.append(args)
        if args[:2] == ['ps', '-aq']:
            return ' '.join(self.fixture.containers)
        if args[:2] == ['volume', 'create']:
            labels = dict(args[i+1].split('=', 1) for i, arg in enumerate(args) if arg == '--label')
            self.fixture.volumes.setdefault(args[-1], dict(Name=args[-1], Labels=labels, Driver='local'))
            return args[-1]
        if args[:2] == ['volume', 'ls']:
            return '\n'.join(self.fixture.volumes)
        if args[0] == 'network':
            return ''
        if args[0] == 'create' and args[-2:] == ['environment-probe', 'smoke']:
            return 'c'*64
        if args == ['start', '--attach', 'c'*64]:
            if getattr(self.fixture, 'hostile_ipc', False):
                raise u.CommandFailure('socket chmod rejected')
            return ''
        if args == ['rm', '--force', 'c'*64]:
            return ''
        if args[:2] == ['compose', 'version']:
            return '2.40.1-desktop.1'
        if args[:2] == ['version', '--format']:
            return '29.0.1'
        if args[0] == 'events':
            return getattr(self.fixture, 'docker_events', '')
        if args[0] == 'pull':
            return ''
        if args[0] == 'exec' and 'bootstrap-status' in args:
            return json.dumps(dict(setup_state='active',installation_id='a'*32))
        if args[:4] == ['exec', 'tool-worker', '/bin/sh', '-ceu'] and 'deploy-hold' in args[4]:
            marker = self.fixture.state/'worker'/u.DEPLOY_HOLD
            return marker.read_text() if marker.is_file() else ''
        if args[0] == 'exec' and 'version' in args:
            item = next(item for item in self.fixture.containers.values() if item['Id'] == args[1])
            return json.dumps(dict(revision=self.fixture.images[item['Image']]['Config']['Labels']['org.opencontainers.image.revision']))
        if args[0] == 'exec' and args[-1] == 'healthcheck':
            return ''
        if args[0] == 'exec' and args[2] == 'mongosh':
            marker = getattr(self.fixture, 'marker', None)
            return json.dumps(marker) + '\n'
        if args[0] == 'logs':
            return getattr(self.fixture, 'manager_logs', '')
        if args[0] == 'compose':
            if 'stop' in args:
                for service in u.SERVICES:
                    if service in self.fixture.containers:
                        self.fixture.containers[service]['State']['Running'] = False
            if 'up' in args:
                self.fixture.environments.append(env)
                overlay = next((Path(value) for flag, value in zip(args, args[1:])
                                if flag == '--file' and value.endswith('/generation.json')), None)
                labels = json.loads(overlay.read_text())['services'] if overlay else {}
                # Host observations also use an overlay on rollback. Only
                # the cutover label identifies a candidate launch.
                if not any(u.CUTOVER_LABEL in spec.get('labels', {}) for spec in labels.values()):
                    self.untagged_launches.append(args)
                for service, key in [('pandbox','PANDBOX_APP_IMAGE'),('tool-worker','PANDBOX_WORKER_IMAGE')]:
                    if service not in args:
                        continue
                    if service not in self.fixture.containers:
                        self.fixture.containers[service] = copy.deepcopy(self.fixture.templates[service])
                    self.fixture.containers[service]['Image'] = env[key]
                    self.fixture.containers[service]['State']['Running'] = '--no-start' not in args
                    self.fixture.containers[service]['State']['Status'] = 'created' if '--no-start' in args else 'running'
                    self.fixture.containers[service]['State']['Restarting'] = False
                    container_labels = self.fixture.containers[service]['Config']['Labels']
                    container_labels.pop(u.CUTOVER_LABEL, None)
                    container_labels.update(labels.get(service, {}).get('labels', {}))
            return ''
        raise AssertionError(args)


class PullDiagnostics(unittest.TestCase):
    def test_cli_causes_and_bounded_redacted_stderr(self):
        cases = [
            ('unauthorized: authentication required', 'registry_unauthorized'),
            ('denied: requested access to the resource is denied', 'registry_access_denied'),
            ('pull access denied for registry.invalid/keychain: requested access to the resource is denied', 'registry_access_denied'),
            ('unexpected status code 429 Too Many Requests', 'registry_rate_limited'),
            ('unexpected status code 503 Service Unavailable', 'registry_http_error'),
            ('x509: certificate signed by unknown authority', 'tls_verification_failed'),
            ('dial tcp: lookup registry.invalid: no such host', 'dns_lookup_failed'),
            ('failed to extract layer: no space left on device', 'storage_exhausted'),
            ('read-only file system', 'filesystem_read_only'),
            ('manifest unknown', 'manifest_unavailable'),
            ('no matching manifest for linux/arm64 in the manifest list entries', 'platform_unavailable'),
            ('error getting credentials: executable file not found', 'credential_helper_unavailable'),
            ('error getting credentials: interaction is not allowed in login keychain', 'credential_helper_keychain'),
            ('error getting credentials: exit status 1', 'credential_helper_failed'),
            ('connection refused', 'connection_refused'),
            ('connection reset by peer', 'connection_reset'),
            ('context deadline exceeded', 'network_timeout'),
            ('unexpected EOF', 'unexpected_eof'),
            ('EOF', 'unexpected_eof'),
            ('PRIVATE_UNCLASSIFIED_PAYLOAD', 'operation_failed'),
        ]
        for message, category in cases:
            with self.subTest(category=category):
                details = u.pull_error_details(message, 1)
                self.assertEqual(details['category'], category)
                self.assertEqual(details['exit_status'], 1)
                self.assertTrue(details['stderr_excerpt'])
                if category != 'operation_failed':
                    self.assertNotEqual(details['stderr_excerpt'], '[unrecognized output redacted]')
                self.assertNotIn('PRIVATE_UNCLASSIFIED_PAYLOAD', json.dumps(details))
        secret = 'CANARY_PULL_PASSWORD'
        with patch.dict(os.environ, CI_REGISTRY_USER='fixture', CI_REGISTRY_PASSWORD=secret):
            raw = ('\x1b[31mError response from daemon: unauthorized: authentication required\x1b[0m\n'
                   'Head "https://user:URL_CANARY@registry.invalid/v2/image?token=QUERY_CANARY": unexpected status code 401\n'
                   'Authorization: Bearer HEADER_CANARY\nCookie: session=COOKIE_CANARY\n'
                   'error password=ASSIGNMENT_CANARY\nerror ' + secret + '\n'
                   'error local file /Users/private/PATH_CANARY/auth.json\n'
                   '{"error":"JSON_CANARY","access_token":"BODY_CANARY"}\n'
                   "error getting credentials: out: 'HELPER_CANARY'\n")
            details = u.pull_error_details(raw, 1)
        exported = json.dumps(details)
        for canary in ('URL_CANARY', 'QUERY_CANARY', 'HEADER_CANARY', 'COOKIE_CANARY', 'ASSIGNMENT_CANARY',
                       secret, 'PATH_CANARY', 'JSON_CANARY', 'BODY_CANARY', 'HELPER_CANARY'):
            self.assertNotIn(canary, exported)
        self.assertEqual(details['http_status'], 401)
        self.assertEqual(details['stderr_excerpt'], 'credential helper failed')
        with patch.dict(os.environ, CI_REGISTRY_USER='fixture', CI_REGISTRY_PASSWORD='tiny'):
            self.assertNotIn('Zml4dHVyZTp0aW55', json.dumps(u.pull_error_details('error registry auth Zml4dHVyZTp0aW55', 1)))
        unknown = u.pull_error_details('Error response from daemon: unsupported experimental transport "PRIVATE_DETAIL"', 7)
        self.assertEqual(unknown['category'], 'operation_failed')
        self.assertEqual('operation failed', unknown['stderr_excerpt'])
        self.assertNotIn('PRIVATE_DETAIL', json.dumps(unknown))
        large = u.pull_error_details('error no space left on device\n' * 10000, 1)
        self.assertTrue(large['stderr_truncated'])
        self.assertLessEqual(len(large['stderr_excerpt']), 2048)
        unicode_output = u.pull_error_details(('error '+'é'*500+'\n')*10, 1)
        self.assertLessEqual(len(unicode_output['stderr_excerpt'].encode('utf-8')), 2048)
        self.assertFalse(unicode_output['stderr_content_exported'])

    def test_unquoted_personal_and_provider_text_never_crosses_export_boundary(self):
        for raw in ('error account Jane Doe jane@example.invalid status 401',
                    'failed helper for Jane Doe at jane@example.invalid',
                    'error unknown PRIVATE_CANARY with 日本語 account name',
                    'unauthorized: user Jane Doe jane@example.invalid'):
            details = u.pull_error_details(raw, 1)
            exported = json.dumps(details)
            self.assertFalse(details['stderr_content_exported'])
            self.assertEqual(details['stderr_excerpt'], details['category'].replace('_', ' '))
            for canary in ('Jane', 'Doe', 'jane@example.invalid', 'PRIVATE_CANARY', '日本語'):
                self.assertNotIn(canary, exported)

    def test_completed_failure_timeout_launch_interruption_and_local_budget_are_distinct(self):
        engine = object.__new__(u.Engine)
        engine.context, engine.deadline = 'desktop-linux', 10**20
        args = ['pull', '--platform', 'linux/arm64', 'registry.invalid/manager@'+image(1)]
        cases = [
            (SimpleNamespace(returncode=1, stderr='unauthorized: authentication required', stdout=''), None, u.CommandFailure, 'registry_unauthorized'),
            (None, u.subprocess.TimeoutExpired('docker', 1, stderr=b'context deadline exceeded'), u.Refusal, 'docker_pull_timeout'),
            (None, FileNotFoundError(errno.ENOENT, 'PRIVATE_COMMAND_PATH'), u.Refusal, 'docker_cli_unavailable'),
            (SimpleNamespace(returncode=-15, stderr='PRIVATE_OUTPUT', stdout=''), None, u.Refusal, 'docker_pull_interrupted'),
        ]
        for result, error, kind, category in cases:
            with self.subTest(category=category), patch.object(u.subprocess, 'run', return_value=result, side_effect=error):
                with self.assertRaises(kind) as caught:
                    engine.call(args)
                self.assertEqual(caught.exception.details['category'], category)
                self.assertNotIn('PRIVATE', str(caught.exception)+json.dumps(caught.exception.details))
                if category == 'docker_cli_unavailable':
                    self.assertEqual(caught.exception.details['errno'], errno.ENOENT)
                if error:
                    self.assertIs(caught.exception.__cause__, error)
        engine.deadline = 0
        with patch.object(u.subprocess, 'run') as run:
            with self.assertRaises(u.Refusal) as caught: engine.call(args)
            self.assertEqual(caught.exception.details['category'], 'operation_budget_exhausted')
            run.assert_not_called()


class UpdateTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.state = Path(self.temporary.name) / 'state'
        self.state.mkdir(mode=0o700)
        (self.state/'worker').mkdir(mode=0o700)
        self.root = Path(self.temporary.name) / 'release'
        self.root.mkdir()
        for name in release.assets(Path(__file__).parent.parent)[1]:
            target = self.root / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(Path(__file__).parent.parent / name, target)
        self.installation = dict(manifest_version=4, install_stage='complete', handoff_state='external',
                                 installation_id='a'*32, project_name='test-v1', state_dir=str(self.state),
                                 engine_id='test-engine', docker_context='default', platform='linux/arm64',
                                 install_attempt_id='b'*32, url='http://127.0.0.1:12345')
        release.atomic_json(self.state/'installation.json', self.installation)
        release.atomic_json(self.state/'applied-release.json',dict(engine_id='test-engine',docker_context='default',config_digest='original-input-hash'))
        key = self.state/'key'
        key.write_text('PRIVATE_SYNTHETIC_KEY')
        key.chmod(0o440)
        self.value = dict(schema='2', kind='current', source_sha='a'*40, platform='linux/arm64', assets_digest=release.assets(self.root)[0])
        self.images = {}
        for index, component in enumerate(release.COMPONENTS):
            ref = 'registry.invalid/v1-release/' + component.replace('_','-') + '@' + image(index+1)
            self.value[component] = ref
            item = dict(Id=image(index+1), Os='linux', Architecture='arm64', RepoDigests=[ref], Config=dict(User='65532:65532' if component=='manager' else '', Labels={'org.opencontainers.image.revision':'a'*40}))
            self.images[ref] = self.images[item['Id']] = item
        self.images[self.value['sandbox_base']]['Config']['Labels']['io.pandbox.dependencies.base'] = self.value['sandbox_prerequisites']
        self.containers = {}
        self.volumes = {}
        for index, service in enumerate(('pandbox','tool-worker','mongo','docker-proxy')):
            labels = {'io.pandbox.install.managed':'true','io.pandbox.install.project':'test-v1',
                      'io.pandbox.install.state':str(self.state),'io.pandbox.install.attempt':'b'*32,
                      'com.docker.compose.service':service}
            env = {name:'' for name in u.ENVIRONMENT}
            env.update(PANDBOX_MONGO_URI='mongodb://mongo:27017/pandbox', PANDBOX_ENGINE_ID='test-engine',
                       PANDBOX_TOOL_PLATFORM='linux/arm64', PANDBOX_PUBLIC_ORIGIN=self.installation['url'],
                       PANDBOX_SANDBOX_BASE_IMAGE=image(103))
            mounts = [dict(Type='bind',Source=str(self.state/target.strip('/').replace('/','_')),Destination=target,RW=target!='/run/pandbox-docker-config') for target in (*u.MOUNTS,'/run/pandbox-worker','/var/run/docker.sock')]
            for item in mounts:
                if item['Destination'] in (*u.MOUNTS,'/run/pandbox-worker'):Path(item['Source']).mkdir(exist_ok=True)
            mounts.append(dict(Type='bind',Source=str(key),Destination='/run/secrets/pandbox_encryption_key',RW=False))
            self.containers[service] = dict(Id=service,Image=image(101+index), Config=dict(User='65532:65532',Labels=labels,Env=[k+'='+v for k,v in env.items()]),Mounts=mounts,
                State=dict(Running=True,Health=dict(Status='healthy')),NetworkSettings=dict(Networks={'test-v1_application':{}}),HostConfig=dict(PortBindings={'8080/tcp':[dict(HostIp='127.0.0.1',HostPort='12345')]}))
        for index in range(101,105):
            self.images[image(index)] = dict(Id=image(index),Os='linux',Architecture='arm64',Config=dict(Labels={'org.opencontainers.image.revision':'b'*40}))
        self.images[image(103)]['Config']['Labels']['io.pandbox.dependencies.base'] = image(104)
        self.environments = []
        self.templates = copy.deepcopy(self.containers)
        self.engine = FakeEngine(self)
        self.write_bundle()
        self.settings = u.capture(self.state,self.engine)
        self.preview = patch.object(u, 'verify_compose', return_value=None)
        self.preview.start()
        self.addCleanup(self.preview.stop)

    def write_bundle(self, pipeline=2):
        (self.root/'installer.env').write_text(''.join(k+'='+v+'\n' for k,v in self.value.items()))
        (self.root/'release.json').write_text(json.dumps(dict(schema=1,project_id=1,pipeline_id=pipeline,job_id=3,source_sha=self.value['source_sha'],platform='linux/arm64',manifest_sha256=release.digest(self.root/'installer.env'))))

    def test_real_cli_failure_keeps_component_and_provenance_before_any_cutover(self):
        cli = self.state/'docker-fixture'
        original = self.engine.call
        report_path = self.state/'pull-evidence.json'
        before = copy.deepcopy(self.containers)
        secret = 'CANARY_JOB_SCOPED_SECRET'
        for component in release.COMPONENTS:
            with self.subTest(component=component):
                cli.write_text('#!'+sys.executable+'\nimport sys\n'
                               'if sys.argv[-1] == '+repr(self.value[component])+':\n'
                               ' sys.stderr.write('+repr('Error response from daemon: unauthorized: authentication required '+secret+'\nerror account Jane Doe jane@example.invalid\nfailed SHORT_PROVIDER_CANARY\n')+')\n'
                               ' sys.exit(13)\n')
                cli.chmod(0o700)
                self.engine.diagnostics = u.Diagnostics(report_path)
                def call(args, **kwargs):
                    if args[0] == 'pull':
                        return u.Engine.call_raw(self.engine, [str(cli), '--context', self.engine.context, *args], **kwargs)
                    return original(args, **kwargs)
                trace = io.StringIO()
                with patch.object(self.engine, 'call', side_effect=call), patch.object(u.sys, 'stderr', trace), \
                     patch.dict(os.environ, CI_REGISTRY_PASSWORD=secret, CI_JOB_ID='991'):
                    with self.assertRaises(u.CommandFailure): self.apply()
                report = json.loads(report_path.read_text())
                failed = report['failures']['preparation']
                self.assertEqual(failed['component'], component)
                self.assertEqual(failed['image_ref'], self.value[component])
                self.assertEqual(failed['source_sha'], self.value['source_sha'])
                self.assertEqual(failed['producer'], dict(project_id=1, pipeline_id=2, job_id=3))
                self.assertEqual(failed['installation_id'], self.installation['installation_id'])
                self.assertEqual(failed['engine_id'], self.installation['engine_id'])
                self.assertEqual(failed['docker_context'], self.engine.context)
                self.assertEqual(failed['deployment_job_id'], 991)
                self.assertEqual(failed['details']['exit_status'], 13)
                self.assertEqual(failed['details']['category'], 'registry_unauthorized')
                self.assertEqual('registry unauthorized', failed['details']['stderr_excerpt'])
                self.assertEqual(failed['attempt'], 1)
                self.assertGreaterEqual(failed['duration_seconds'], 0)
                self.assertEqual(json.loads(trace.getvalue())['component'], component)
                for canary in (secret, 'Jane', 'Doe', 'jane@example.invalid', 'SHORT_PROVIDER_CANARY'):
                    self.assertNotIn(canary, trace.getvalue()+report_path.read_text())
                self.assertFalse(failed['details']['stderr_content_exported'])
                self.assertEqual(self.containers, before)
                self.assertEqual(self.environments, [])
                self.assertFalse((self.state/'deployment.json').exists())

    def test_pull_evidence_write_failure_keeps_original_failure_and_trace(self):
        path = self.state/'unwritable-pull-report.json'
        self.engine.diagnostics = u.Diagnostics(path)
        original_call, original_write = self.engine.call, u.atomic_json
        def call(args, **kwargs):
            if args[0] == 'pull':
                failure = u.CommandFailure('Docker operation_failed: docker pull --platform (exit 1)')
                failure.details = u.pull_error_details('Error response from daemon: no space left on device', 1)
                raise failure
            return original_call(args, **kwargs)
        def write(target, value):
            if target == path: raise PermissionError(errno.EACCES, 'PRIVATE_DIAGNOSTIC_ERROR')
            return original_write(target, value)
        trace = io.StringIO()
        with patch.object(self.engine, 'call', side_effect=call), patch.object(update_diagnostics, 'atomic_json', side_effect=write), \
             patch.object(u.sys, 'stderr', trace):
            with self.assertRaises(u.CommandFailure) as caught: self.apply()
        self.assertEqual(caught.exception.details['category'], 'storage_exhausted')
        events = [json.loads(line) for line in trace.getvalue().splitlines()]
        self.assertEqual(events[0]['event'], 'deployment_diagnostics_write_failed')
        self.assertFalse(events[0]['artifact_saved'])
        self.assertEqual(events[-1]['component'], 'manager')
        self.assertEqual(events[-1]['details']['category'], 'storage_exhausted')
        self.assertFalse(path.exists())
        self.assertNotIn('PRIVATE_DIAGNOSTIC_ERROR', trace.getvalue())
        self.assertEqual(self.environments, [])
        self.assertFalse((self.state/'deployment.json').exists())


    def receipt(self):
        return json.loads((self.state/'deployment.json').read_text())

    def apply(self):
        return u.update(self.state,self.engine,self.root,'1','2','a'*40)

    def previous(self):
        return dict(images=dict(manager=image(101),tool_worker=image(102),sandbox_base=image(103),sandbox_prerequisites=image(104)),source_sha='b'*40)

    def pending_rollback(self):
        with patch.object(u,'verify_running',side_effect=[u.CandidateFailure('original candidate failed'),u.CandidateFailure('original rollback host HTTP timeout')]):
            with self.assertRaisesRegex(u.Refusal,'recovery required'):self.apply()
        self.assertEqual(self.receipt()['update']['phase'],'rolling_back')
        self.engine.calls.clear()

    def test_delayed_healthy_recovery_uses_normal_policy_without_replacement(self):
        for lost_ack in (False, True):
            with self.subTest(lost_ack=lost_ack):
                self.setUp()
                if lost_ack:
                    # Simulate a committed cutover whose journal acknowledgement
                    # was lost, using the actual saved candidate identities.
                    with patch.object(u, 'worker_heartbeat_ready', return_value=True): self.apply()
                    receipt = self.receipt()
                    receipt['update']['phase'] = 'submitted'
                    release.atomic_json(self.state/'deployment.json', receipt)
                else:
                    self.pending_rollback()
                self.engine.calls.clear()
                clock = [1000.0]
                original_call, original_inspect, original_identity = self.engine.call, self.engine.inspect, self.engine.identity
                def delayed(function):
                    def run(*args, **kwargs):
                        clock[0] += .2
                        if args and isinstance(args[0], list) and args[0][-1] == 'healthcheck':
                            self.assertGreaterEqual(kwargs['timeout'], .2)
                        return function(*args, **kwargs)
                    return run
                with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
                     patch.object(self.engine, 'call', side_effect=delayed(original_call)), \
                     patch.object(self.engine, 'inspect', side_effect=delayed(original_inspect)), \
                     patch.object(self.engine, 'identity', side_effect=delayed(original_identity)), \
                     patch.object(u, 'worker_heartbeat_ready', return_value=True):
                    if lost_ack: self.assertEqual(self.apply(), 'updated')
                    else:
                        with self.assertRaisesRegex(u.Refusal, 'candidate remains rejected'): self.apply()
                self.assertGreater(clock[0], 1002)
                self.assertEqual(self.receipt()['update']['phase'], 'committed' if lost_ack else 'rolled_back')
                self.assertFalse(any('stop' in call or 'up' in call for call in self.engine.calls))
                self.assertTrue(any(call[-1] == 'healthcheck' for call in self.engine.calls))

    def test_exhausted_local_budget_never_starts_a_healthcheck(self):
        clock = [1000.0]
        original = self.engine.call
        def delayed(args, **kwargs):
            result = original(args, **kwargs)
            if 'bootstrap-status' in args: clock[0] += 100
            return result
        self.engine.diagnostics = u.Diagnostics()
        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(self.engine, 'call', side_effect=delayed), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True):
            with self.assertRaisesRegex(u.ObservationFailure, 'Local verification budget exhausted'):
                u.verify_running(self.engine, self.installation, self.settings, self.previous())
        self.assertFalse(any(call[-1] == 'healthcheck' for call in self.engine.calls))
        self.assertEqual(self.engine.diagnostics.value['failures']['candidate']['details']['category'], 'verification_budget_exhausted')

    def test_diagnostic_io_failure_does_not_prevent_required_rollback(self):
        diagnostic_path = self.state/'unwritable-evidence.json'
        self.engine.diagnostics = u.Diagnostics(diagnostic_path)
        original_write, original_call, real_verify = u.atomic_json, self.engine.call, u.verify_running
        def write(path, value):
            if path == diagnostic_path: raise PermissionError(errno.EACCES, 'PRIVATE_FAILURE_TEXT')
            return original_write(path, value)
        def call(args, **kwargs):
            if args[-1] == 'healthcheck' and self.containers['pandbox']['Image'] == image(1):
                raise u.HealthcheckFailure(dict(category='http_rejected', http_status=503, exit_status=1))
            return original_call(args, **kwargs)
        def bounded(*args, **kwargs):
            minimum = u.MIN_READINESS_ATTEMPT_SECONDS if kwargs.get('phase') == 'candidate' else 0
            kwargs['seconds'] = minimum + .01
            return real_verify(*args, **kwargs)
        # Drive the clock explicitly so diagnostic I/O cannot change the
        # outcome of the one permitted candidate observation.
        clock = [1000.0]
        def advance(seconds):
            clock[0] += seconds
        warning = io.StringIO()
        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), patch.object(u.time, 'sleep', side_effect=advance), \
             patch.object(update_diagnostics, 'atomic_json', side_effect=write), patch.object(self.engine, 'call', side_effect=call), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True), patch.object(u, 'verify_running', side_effect=bounded), \
             patch.object(u.sys, 'stderr', warning):
            with self.assertRaisesRegex(u.Refusal, 'rolled_back.*http_rejected'): self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'rolled_back')
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertEqual(len(self.environments), 2)
        self.assertEqual(self.engine.diagnostics.value['failures']['candidate']['details']['http_status'], 503)
        self.assertFalse(diagnostic_path.exists())
        exported = json.loads(warning.getvalue())
        self.assertEqual(exported['event'], 'deployment_diagnostics_write_failed')
        self.assertIs(exported['artifact_saved'], False)
        self.assertEqual(exported['errno'], errno.EACCES)
        self.assertNotIn('PRIVATE', warning.getvalue())

    def exercise_candidate_binding_drift(self, change_id=False, change_mount=False):
        self.engine.diagnostics = u.Diagnostics()
        clock = [1000.0]
        attempts = []
        original_call, original_rollback = self.engine.call, u.rollback

        def call(args, **kwargs):
            result = original_call(args, **kwargs)
            if args[0] == 'compose' and 'up' in args:
                manager = self.containers['pandbox']
                is_candidate = bool(manager['Config']['Labels'].get(u.CUTOVER_LABEL))
                manager['State']['Health']['Status'] = 'starting' if is_candidate else 'healthy'
                if not is_candidate:
                    manager['HostConfig']['PortBindings']['8080/tcp'] = u.expected_bindings(self.settings)
            return result

        def advance(seconds):
            clock[0] += seconds
            attempts.append(seconds)
            if len(attempts) == 6:
                self.containers['pandbox']['HostConfig']['PortBindings']['8080/tcp'] = []

        def rollback(*args, **kwargs):
            if change_id:
                self.containers['pandbox']['Id'] = 'replacement-id'
            if change_mount:
                key = next(item for item in self.containers['pandbox']['Mounts']
                           if item['Destination'] == '/run/secrets/pandbox_encryption_key')
                key['RW'] = True
            return original_rollback(*args, **kwargs)

        with patch.object(self.engine, 'call', side_effect=call), patch.object(u, 'rollback', side_effect=rollback), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True), \
             patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), patch.object(u.time, 'sleep', side_effect=advance):
            expected = ('rollback identity or outcome unconfirmed' if change_id or change_mount
                        else 'rolled_back: candidate Manager port bindings changed')
            with self.assertRaisesRegex(u.Refusal, expected):
                self.apply()
        self.assertEqual(len(attempts), 6)
        intent = self.receipt()['update']
        self.assertEqual(intent['failure_reason'], 'candidate_binding_drift')
        failure = self.engine.diagnostics.value['failures']['candidate']
        self.assertEqual((failure['attempt'], failure['reason']), (7, 'candidate_binding_drift'))
        return intent

    def test_seventh_snapshot_binding_drift_rolls_back_exact_candidate(self):
        intent = self.exercise_candidate_binding_drift()
        self.assertEqual(intent['outcome'], 'rollback_verified')
        self.assertEqual(intent['running_release']['source_sha'], 'b' * 40)
        self.assertEqual(self.containers['pandbox']['Image'], image(101))

    def test_binding_exception_does_not_follow_replaced_candidate_id(self):
        intent = self.exercise_candidate_binding_drift(change_id=True)
        self.assertEqual(intent['phase'], 'submitted')
        self.assertEqual(intent['outcome'], 'indeterminate')
        self.assertEqual(intent['reason'], 'candidate_identity_unproven')
        self.assertEqual(len(self.environments), 1)

    def test_binding_exception_does_not_allow_a_changed_key_mount(self):
        intent = self.exercise_candidate_binding_drift(change_mount=True)
        self.assertEqual((intent['outcome'], intent['reason']), ('indeterminate', 'cutover_runtime_unproven'))
        self.assertEqual(len(self.environments), 1)

    def exercise_interrupted_binding_drift(self, immediately_after_up):
        self.containers['tool-worker']['State'].update(Running=False, Status='exited')
        original_replace = u.replace_services
        original_rollback = u.rollback

        def replace(engine, installation, settings, record):
            original_replace(engine, installation, settings, record)
            candidate = u.CUTOVER_LABEL in self.containers['pandbox']['Config']['Labels']
            self.containers['pandbox']['HostConfig']['PortBindings']['8080/tcp'] = [] if candidate else u.expected_bindings(settings)
            if candidate and immediately_after_up:
                raise KeyboardInterrupt()

        def interrupt_rollback(*args, **kwargs):
            if not immediately_after_up:
                raise KeyboardInterrupt()
            return original_rollback(*args, **kwargs)

        with patch.object(u, 'replace_services', side_effect=replace), \
             patch.object(u, 'rollback', side_effect=interrupt_rollback), self.assertRaises(KeyboardInterrupt):
            self.apply()
        intent = self.receipt()['update']
        self.assertEqual(intent['phase'], 'submitted')
        self.assertNotIn('failure_reason', intent)
        self.assertEqual('candidate_containers' in intent, not immediately_after_up)
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
        self.engine.calls.clear()
        with patch.object(u, 'replace_services', side_effect=replace), \
             patch.object(u, 'worker_heartbeat_ready') as heartbeat, \
             self.assertRaisesRegex(u.Refusal, 'rolled_back: candidate Manager port bindings changed'):
            self.apply()
        heartbeat.assert_not_called()
        receipt = self.receipt()
        restored = receipt['update']
        self.assertEqual((restored['outcome'], restored['failure_reason']), ('rollback_verified', 'candidate_binding_drift'))
        self.assertEqual(restored['running_release']['source_sha'], 'b' * 40)
        self.assertEqual(restored['candidate_generation'], intent['candidate_generation'])
        self.assertEqual(restored['candidate_containers'], {'pandbox': 'pandbox', 'tool-worker': 'tool-worker'})
        self.assertEqual(self.containers['tool-worker']['State']['Status'], 'created')
        self.assertFalse(any(call[:2] == ['exec', 'tool-worker'] for call in self.engine.calls))
        self.assertIsNone(u.deploy_hold(self.state))

    def test_resume_binding_drift_after_up_before_receipt_has_ids(self):
        self.exercise_interrupted_binding_drift(immediately_after_up=True)

    def test_resume_binding_drift_after_detection_before_rollback_is_written(self):
        self.exercise_interrupted_binding_drift(immediately_after_up=False)

    def test_submitted_recovery_refuses_same_image_under_replaced_id_or_generation(self):
        for fault in ('id', 'generation', 'generation_before_ids_were_written'):
            with self.subTest(fault=fault):
                self.setUp()
                with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                    self.apply()
                receipt = self.receipt()
                intent = receipt['update']
                manager = self.containers['pandbox']
                if fault == 'id':
                    manager['Id'] = 'replacement-manager'
                else:
                    manager['Config']['Labels'][u.CUTOVER_LABEL] = 'foreign-generation'
                    if fault == 'generation_before_ids_were_written':
                        del intent['candidate_containers']
                        release.atomic_json(self.state/'deployment.json', receipt)
                with patch.object(u, 'verify_running') as verify, self.assertRaises(u.Refusal) as caught:
                    self.apply()
                verify.assert_not_called()
                self.assertEqual(caught.exception.code, 'candidate_identity_unproven')
                self.assertEqual(self.receipt()['update']['outcome'], 'indeterminate')
                self.assertEqual(self.receipt()['current']['source_sha'], 'b' * 40)
                self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
                self.assertEqual(len(self.environments), 1)

    def test_recovery_verification_rechecks_ids_after_reading_the_intent(self):
        with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            self.apply()
        verify = u.verify_running

        def replace_before_verification(*args, **kwargs):
            self.assertEqual(kwargs['phase'], 'recovery')
            self.containers['tool-worker']['Id'] = 'substituted-worker'
            return verify(*args, **kwargs)

        with patch.object(u, 'verify_running', side_effect=replace_before_verification), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True), patch.object(u, 'verify_worker_hold') as hold, \
             self.assertRaises(u.Refusal) as caught:
            self.apply()
        hold.assert_not_called()
        self.assertEqual(caught.exception.code, 'candidate_identity_unproven')
        self.assertEqual(self.receipt()['update']['outcome'], 'indeterminate')
        self.assertEqual(len(self.environments), 1)

    def test_lost_deployment_lock_leaves_indeterminate_receipt(self):
        original = self.engine.call
        paths = [self.state / name for name in ('install.lock', 'deployment.lock')]
        with contextlib.ExitStack() as stack:
            locks = [stack.enter_context(path.open('a')) for path in paths]
            for lock in locks:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.engine.operation_locks = {path: lock.fileno() for path, lock in zip(paths, locks)}

            def lose_lock(args, **kwargs):
                result = original(args, **kwargs)
                if args[0] == 'compose' and 'up' in args:
                    fcntl.flock(locks[1], fcntl.LOCK_UN)
                return result

            with patch.object(self.engine, 'call', side_effect=lose_lock):
                with self.assertRaisesRegex(u.Refusal, 'lock was lost'):
                    self.apply()
            intent = self.receipt()['update']
            self.assertEqual((intent['phase'], intent['outcome'], intent['reason']),
                             ('submitted', 'indeterminate', 'cutover_lock_lost'))
            self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
            held = copy.deepcopy(self.containers)
            self.engine.calls.clear()
            fcntl.flock(locks[1], fcntl.LOCK_EX | fcntl.LOCK_NB)
            with patch.object(u, 'worker_heartbeat_ready', return_value=True):
                self.assertEqual(self.apply(), 'updated')
            self.assertEqual(self.receipt()['update']['phase'], 'committed')
            self.assertEqual(self.containers, held)
            self.assert_no_compose_mutation()
            self.assertIsNone(u.deploy_hold(self.state))

    def test_lost_installation_lock_never_overwrites_a_concurrent_writer(self):
        for busy in (False, True):
            with self.subTest(busy=busy):
                self.setUp()
                self.engine.diagnostics = u.Diagnostics()
                original = self.engine.call
                path = self.state / 'install.lock'
                with path.open('a') as lock, path.open('a') as other:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    self.engine.operation_locks = {path: lock.fileno()}

                    def lose_lock(args, **kwargs):
                        result = original(args, **kwargs)
                        if args[0] == 'compose' and 'up' in args:
                            fcntl.flock(lock, fcntl.LOCK_UN)
                            if busy:
                                fcntl.flock(other, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        return result

                    with patch.object(self.engine, 'call', side_effect=lose_lock):
                        with self.assertRaisesRegex(u.Refusal, 'lock was lost'):
                            self.apply()
                self.assertEqual(self.receipt()['update'].get('reason'), None if busy else 'cutover_lock_lost')
                self.assertEqual(self.engine.diagnostics.value['failures']['candidate']['reason'], 'cutover_lock_lost')
                self.assertEqual(len(self.environments), 1)

    def test_rollback_reserve_is_held_until_candidate_fails(self):
        clock = [1000.0]
        self.engine.deadline = 1180.0

        def verify(*args, **kwargs):
            if kwargs.get('phase', 'candidate') == 'candidate':
                self.assertEqual(self.engine.deadline, 1060.0)
                clock[0] = self.engine.deadline
                raise u.CandidateFailure('candidate readiness budget exhausted')
            self.assertEqual(self.engine.deadline, 1180.0)

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), patch.object(u, 'verify_running', side_effect=verify):
            with self.assertRaisesRegex(u.Refusal, 'rolled_back'):
                self.apply()
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')

    def test_early_candidate_failure_caps_rollback_from_its_start(self):
        clock = [1000.0]
        self.engine.deadline = 1540.0

        def verify(*args, **kwargs):
            if kwargs.get('phase', 'candidate') == 'candidate':
                self.assertEqual(self.engine.deadline, 1420.0)
                clock[0] += 5
                raise u.CandidateFailure('candidate stopped early')
            self.assertEqual(self.engine.deadline, 1125.0)

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'verify_running', side_effect=verify), self.assertRaisesRegex(u.Refusal, 'rolled_back'):
            self.apply()
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')

    def exercise_candidate_readiness_deadline(self, stage, job_deadline=1180.0, expires_at=1060.0,
                                              recovering=False, step_budget=1):
        clock = [1000.0]
        self.engine.deadline = job_deadline
        self.engine.diagnostics = u.Diagnostics()
        actual = object.__new__(u.Engine)
        actual.context = self.engine.context
        original_call = self.engine.call
        volume = 'test-v1_' + u.PROBE_VOLUME if stage == 'worker_probe' else None
        ran_out = []

        def verify_compose(engine, installation, settings, record, **kwargs):
            return volume if record['images']['manager'] == image(1) else None

        def raw(command, timeout, env):
            args = command[3:]
            if (args[-2:] == ['environment-probe', 'check'] or stage == 'manager_healthcheck'
                    and args[-1] == 'healthcheck' and self.containers['pandbox']['Image'] == image(1)):
                self.assertEqual(timeout, step_budget)
                clock[0] += timeout
                ran_out.append(stage)
                with patch.object(u.subprocess, 'run', side_effect=subprocess.TimeoutExpired(command, timeout)):
                    return u.Engine.call_raw(actual, command, timeout, env)
            output = original_call(args, timeout=timeout, env=env)
            if volume and args[0] == 'compose' and 'up' in args:
                for service in u.SERVICES:
                    item = self.containers[service]
                    item['Config']['Env'] = [entry for entry in item['Config']['Env'] if not entry.startswith(PROBE_SOCKET_KEY + '=')]
                    item['Mounts'] = [mount for mount in item['Mounts'] if mount['Destination'] != u.PROBE_MOUNT]
                    if self.containers['pandbox']['Image'] == image(1):
                        item['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
                        item['Mounts'].append(dict(Type='volume', Name=volume, Destination=u.PROBE_MOUNT, RW=True))
            if volume and args[-1] == 'healthcheck' and self.containers['pandbox']['Image'] == image(1):
                clock[0] = self.engine.deadline - step_budget
            return output

        def call(args, timeout=30, env=None):
            actual.deadline = self.engine.deadline
            if (stage in ('inventory', 'slow_inventory') and not ran_out and args[:2] == ['ps', '-aq'] and self.engine.deadline == expires_at
                    and (self.state/'deployment.json').exists()):
                intent = self.receipt()['update']
                if intent.get('candidate_containers'):
                    ran_out.append(stage)
                    if stage == 'slow_inventory':
                        clock[0] += 30
                        raise u.DockerCallTimeout('Docker inventory observation timed out')
                    clock[0] = self.engine.deadline
            if stage == 'manager_healthcheck' and args[-1] == 'healthcheck' and self.containers['pandbox']['Image'] == image(1):
                clock[0] = self.engine.deadline - step_budget
            return u.Engine.call(actual, args, timeout, env)

        actual.call_raw = raw
        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), patch.object(self.engine, 'call', side_effect=call), \
             patch.object(u, 'verify_compose', side_effect=verify_compose), patch.object(u, 'probe_preflight'), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True):
            if recovering:
                with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                    self.apply()
                self.assertEqual(self.receipt()['update']['phase'], 'submitted')
                self.engine.calls.clear()
            with self.assertRaises(u.Refusal) as caught:
                self.apply()
        self.assertEqual(ran_out, [stage])
        intent = self.receipt()['update']
        if not recovering or stage not in ('inventory', 'slow_inventory') and step_budget == u.READINESS_CHECK_SECONDS:
            self.assertIn('rolled_back: candidate readiness budget exhausted', str(caught.exception))
            self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_not_ready'))
            self.assertEqual(self.containers['pandbox']['Image'], image(101))
            self.assertIsNone(u.deploy_hold(self.state))
        else:
            reason = 'cutover_observation_timed_out' if stage == 'slow_inventory' else 'cutover_budget_exhausted'
            self.assertEqual(caught.exception.code, reason)
            self.assert_submitted_refusal(reason)
        if not recovering:
            self.assertEqual(self.engine.diagnostics.value['failures']['candidate']['reason'], 'candidate_not_ready')

    def test_candidate_inventory_crossing_its_deadline_rolls_back(self):
        self.exercise_candidate_readiness_deadline('inventory')

    def test_candidate_inventory_uses_the_shorter_readiness_deadline(self):
        self.exercise_candidate_readiness_deadline('inventory', job_deadline=1250.0, expires_at=1090.0)

    def test_candidate_worker_probe_crossing_its_deadline_rolls_back(self):
        self.exercise_candidate_readiness_deadline('worker_probe')

    def test_submitted_recovery_inventory_timeout_does_not_roll_back(self):
        self.exercise_candidate_readiness_deadline('inventory', recovering=True)

    def test_submitted_recovery_reports_a_slow_inventory_call_as_a_timeout(self):
        self.exercise_candidate_readiness_deadline('slow_inventory', recovering=True)

    def test_submitted_recovery_only_counts_timeouts_with_a_full_step_budget(self):
        for stage in ('manager_healthcheck', 'worker_probe'):
            for step_budget in (1, u.READINESS_CHECK_SECONDS):
                with self.subTest(stage=stage, step_budget=step_budget):
                    self.setUp()
                    self.exercise_candidate_readiness_deadline(stage, recovering=True, step_budget=step_budget)

    def test_candidate_identity_mismatch_at_the_deadline_does_not_roll_back(self):
        clock = [1000.0]
        self.engine.deadline = 1180.0
        original_observe = u.observe

        def observe(engine, installation, recovery=False):
            inventory = original_observe(engine, installation, recovery)
            if self.engine.deadline == 1060.0 and (self.state/'deployment.json').exists():
                if self.receipt()['update'].get('candidate_containers'):
                    clock[0] = self.engine.deadline
                    inventory['pandbox']['Id'] = 'different-manager'
            return inventory

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'observe', side_effect=observe), self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'candidate_identity_unproven')
        self.assertEqual(self.receipt()['update']['outcome'], 'indeterminate')
        self.assertEqual(len(self.environments), 1)

    def exercise_cutover_deadline(self, stage, reproof=None, binding_drift=False, recovering=False):
        clock = [1000.0]
        self.engine.deadline = 1180.0
        self.containers['tool-worker']['State'].update(Running=False, Status='exited')
        actual = object.__new__(u.Engine)
        actual.context = self.engine.context
        engine_call = self.engine.call
        real_verify = u.verify_running
        real_authority = u.assert_cutover_authority
        real_identity = self.engine.identity
        observed_expiry = []
        verified = []

        def expire():
            self.assertEqual(self.engine.deadline, 1060.0)
            self.assertFalse(observed_expiry)
            observed_expiry.append(stage)
            clock[0] = self.engine.deadline

        def raw(command, timeout, env):
            args = command[3:]
            result = engine_call(args, timeout=timeout, env=env)
            if args[0] == 'compose' and stage in ('dispatched_stop', 'dispatched_up') and stage.removeprefix('dispatched_') in args:
                expire()
                with patch.object(u.subprocess, 'run', side_effect=subprocess.TimeoutExpired(command, timeout)):
                    return u.Engine.call_raw(actual, command, timeout, env)
            if binding_drift and args[0] == 'compose' and 'up' in args:
                manager = self.containers['pandbox']
                manager['HostConfig']['PortBindings']['8080/tcp'] = ([] if manager['Image'] == image(1)
                                                                  else u.expected_bindings(self.settings))
            return result

        def call(args, timeout=30, env=None):
            actual.deadline = self.engine.deadline
            in_cutover = actual.deadline == 1060.0 and not observed_expiry
            if in_cutover and args[:2] == ['ps', '-aq'] and (self.state/'deployment.json').exists():
                intent = self.receipt()['update']
                if intent['phase'] == 'submitted':
                    manager = self.containers['pandbox']
                    if (stage == 'post_up' and manager['Image'] == image(1) and not intent.get('candidate_containers')
                            or stage == 'post_stop' and not manager['State']['Running']):
                        expire()
            if in_cutover and args[0] == 'compose':
                if stage == 'unstarted_up' and 'up' in args or stage == 'unstarted_stop' and 'stop' in args:
                    expire()
            return u.Engine.call(actual, args, timeout, env)

        def verify(*args, **kwargs):
            real_verify(*args, **kwargs)
            if kwargs.get('phase') == ('recovery' if recovering else 'candidate'):
                verified.append(True)

        def authority(engine, installation):
            if stage == 'final_authority' and verified and not observed_expiry:
                expire()
            if reproof == 'lost_lock' and observed_expiry and engine.deadline > 1060.0:
                raise u.Refusal('fixture lost its deployment lock', code='cutover_lock_lost')
            real_authority(engine, installation)

        def identity():
            if observed_expiry:
                if self.engine.deadline == 1060.0:
                    self.engine.call(['info'])  # The Engine refuses before dispatch.
                elif reproof == 'foreign_engine':
                    return 'wrong-engine', self.installation['platform']
                elif reproof == 'engine_unavailable':
                    raise u.Refusal('fixture Engine unavailable')
            return real_identity()

        actual.call_raw = raw
        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(self.engine, 'call', side_effect=call), patch.object(self.engine, 'identity', side_effect=identity), \
             patch.object(u, 'assert_cutover_authority', side_effect=authority), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True):
            if recovering:
                with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                    self.apply()
                self.assertEqual(self.receipt()['update']['phase'], 'submitted')
            with patch.object(u, 'verify_running', side_effect=verify), self.assertRaises(u.Refusal):
                self.apply()
        self.assertEqual(observed_expiry, [stage])
        actions = [action for args in self.engine.calls if args[0] == 'compose'
                   for action in ('stop', 'up') if action in args]
        return self.receipt()['update'], actions

    def test_post_up_deadline_without_candidate_ids_rolls_back(self):
        for binding_drift in (False, True):
            with self.subTest(binding_drift=binding_drift):
                self.setUp()
                intent, actions = self.exercise_cutover_deadline('post_up', binding_drift=binding_drift)
                reason = 'candidate_binding_drift' if binding_drift else 'candidate_not_ready'
                self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', reason))
                self.assertEqual(actions, ['stop', 'up', 'stop', 'up', 'up'])

    def test_final_candidate_authority_deadline_rolls_back(self):
        intent, actions = self.exercise_cutover_deadline('final_authority')
        self.assertEqual(intent['outcome'], 'rollback_verified')
        self.assertEqual(actions, ['stop', 'up', 'stop', 'up', 'up'])

    def test_rollback_timeout_reproof_refuses_an_unknown_engine_or_lost_lock(self):
        for fault in ('foreign_engine', 'engine_unavailable', 'lost_lock'):
            with self.subTest(fault=fault):
                self.setUp()
                intent, actions = self.exercise_cutover_deadline('post_up', reproof=fault)
                reason = 'cutover_lock_lost' if fault == 'lost_lock' else 'cutover_engine_unproven'
                self.assertEqual((intent['phase'], intent['outcome'], intent['reason']), ('submitted', 'indeterminate', reason))
                self.assertEqual(actions, ['stop', 'up'])

    def test_dispatched_stop_or_up_timeout_remains_indeterminate(self):
        for action in ('stop', 'up'):
            with self.subTest(action=action):
                self.setUp()
                intent, actions = self.exercise_cutover_deadline('dispatched_' + action)
                self.assertEqual((intent['phase'], intent['outcome'], intent['reason']),
                                 ('submitted', 'indeterminate', 'cutover_mutation_unconfirmed'))
                self.assertEqual(actions, ['stop'] if action == 'stop' else ['stop', 'up'])

    def test_safe_deadline_after_stop_restores_the_previous_stopped_worker(self):
        for stage in ('post_stop', 'unstarted_up'):
            with self.subTest(stage=stage):
                self.setUp()
                intent, actions = self.exercise_cutover_deadline(stage)
                self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_not_ready'))
                self.assertEqual(actions, ['stop', 'stop', 'up', 'up'])
                self.assertEqual(self.containers['tool-worker']['State']['Status'], 'created')

    def test_deadline_before_any_mutation_never_restarts_the_old_release(self):
        intent, actions = self.exercise_cutover_deadline('unstarted_stop')
        self.assertEqual((intent['phase'], intent['reason']), ('submitted', 'verification_budget_exhausted'))
        self.assertEqual(actions, [])

    def test_recovered_submitted_final_authority_deadline_does_not_roll_back(self):
        intent, actions = self.exercise_cutover_deadline('final_authority', recovering=True)
        self.assertEqual((intent['phase'], intent['reason']), ('submitted', 'cutover_budget_exhausted'))
        self.assertEqual(actions, ['stop', 'up'])
        self.assertTrue(all(self.containers[service]['State']['Running'] for service in u.SERVICES))
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))

    def test_recovered_submitted_compose_config_failure_does_not_prove_candidate_failure(self):
        with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            self.apply()
        failed = []

        def verify_compose(*_args, **_kwargs):
            if not failed:
                failed.append(True)
                raise u.CommandFailure('compose config exited unsuccessfully')

        with patch.object(u, 'verify_compose', side_effect=verify_compose), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True), self.assertRaises(u.CommandFailure):
            self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'submitted')
        self.assertEqual(self.containers['pandbox']['Image'], image(1))

    def exercise_recovered_submitted_inventory_cutoff(self, proof_available):
        clock = [1000.0]
        self.engine.deadline = 1180.0
        replace = u.replace_services
        observe = u.observe
        captured = []

        def interrupt_after_up(*args):
            replace(*args)
            raise KeyboardInterrupt()

        def observe_at_cutoff(engine, installation, recovery=False):
            if not captured:
                clock[0] = 1060.0
                if not proof_available:
                    captured.append(None)
                    raise u.DockerCallTimeout('fixture inventory timed out before the containers were observed')
                inventory = observe(engine, installation, recovery)
                captured.append({service: inventory[service]['Id'] for service in u.SERVICES})
                return inventory
            return observe(engine, installation, recovery)

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True):
            with patch.object(u, 'replace_services', side_effect=interrupt_after_up), self.assertRaises(KeyboardInterrupt):
                self.apply()
            intent = self.receipt()['update']
            self.assertEqual(intent['phase'], 'submitted')
            self.assertNotIn('candidate_containers', intent)
            self.engine.calls.clear()
            with patch.object(u, 'observe', side_effect=observe_at_cutoff), self.assertRaises(u.Refusal) as caught:
                self.apply()
        self.assertEqual(len(captured), 1)
        return self.receipt()['update'], captured[0], caught.exception

    def test_recovery_inventory_proves_both_candidates_at_the_cutoff_without_rolling_back(self):
        intent, candidates, failure = self.exercise_recovered_submitted_inventory_cutoff(proof_available=True)
        self.assertEqual(candidates, {service: self.containers[service]['Id'] for service in u.SERVICES})
        self.assertEqual(failure.code, 'cutover_budget_exhausted')
        self.assertNotIn('failure_reason', intent)
        self.assertEqual(len(self.environments), 1)
        self.assert_submitted_refusal()

    def test_recovery_inventory_timing_out_before_proof_never_mutates_services(self):
        intent, _, failure = self.exercise_recovered_submitted_inventory_cutoff(proof_available=False)
        self.assertEqual(failure.code, 'candidate_identity_unproven')
        self.assertEqual((intent['phase'], intent['outcome']), ('submitted', 'indeterminate'))
        self.assertEqual(self.containers['pandbox']['Image'], image(1))
        self.assertEqual(len(self.environments), 1)
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))

    def test_submitted_recovery_with_insufficient_time_keeps_the_serving_candidate(self):
        for seconds_left in (141, 130, 110, 60, 30, 20):
            with self.subTest(seconds_left=seconds_left):
                self.setUp()
                clock = [1000.0]
                self.engine.deadline = 1300.0
                replace_services = u.replace_services
                engine_call = self.engine.call
                engine = object.__new__(u.Engine)
                engine.context = self.engine.context

                def interrupt_after_up(*args):
                    replace_services(*args)
                    raise KeyboardInterrupt()

                def raw(command, timeout, env):
                    args = command[3:]
                    duration = 15 if args[0] == 'compose' and 'stop' in args else 0.7
                    result = engine_call(args, timeout=timeout, env=env)
                    clock[0] += min(duration, timeout)
                    if duration > timeout:
                        raise u.DockerCallTimeout('fixture Docker operation timed out after dispatch')
                    return result

                def call(args, timeout=30, env=None):
                    engine.deadline = self.engine.deadline
                    return u.Engine.call(engine, args, timeout, env)

                engine.call_raw = raw
                with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
                     patch.object(u, 'worker_heartbeat_ready', return_value=True):
                    with patch.object(u, 'replace_services', side_effect=interrupt_after_up), self.assertRaises(KeyboardInterrupt):
                        self.apply()
                    self.assertEqual(self.receipt()['update']['phase'], 'submitted')
                    before = copy.deepcopy(self.containers)
                    self.engine.calls.clear()
                    self.engine.deadline = clock[0] + seconds_left
                    self.engine.diagnostics = u.Diagnostics()
                    with patch.object(self.engine, 'call', side_effect=call), self.assertRaises(u.Refusal) as caught:
                        self.apply()

                self.assertFalse(any(args[0] == 'exec' and args[-1] == 'healthcheck' for args in self.engine.calls))
                self.assertEqual(self.containers, before)
                self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
                self.assert_submitted_refusal()

    def assert_no_compose_mutation(self):
        self.assertEqual([action for args in self.engine.calls if args[0] == 'compose'
                          for action in ('stop', 'up') if action in args], [])

    def assert_submitted_refusal(self, reason='cutover_budget_exhausted'):
        self.assert_no_compose_mutation()
        intent = self.receipt()['update']
        self.assertEqual((intent['phase'], intent['outcome'], intent['reason']), ('submitted', 'indeterminate', reason))
        self.assertTrue(all(self.containers[service]['State']['Running'] for service in u.SERVICES))
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))

    def test_submitted_recovery_checks_the_full_reserve_even_after_proving_candidate_failure(self):
        for fault in ('candidate_binding_drift', 'candidate_not_ready'):
            for seconds_left in (119.99, 120):
                with self.subTest(fault=fault, seconds_left=seconds_left):
                    self.setUp()
                    clock = [1000.0]
                    self.engine.deadline = 1300.0
                    replace_services = u.replace_services

                    def replace(engine, installation, settings, record):
                        replace_services(engine, installation, settings, record)
                        manager = self.containers['pandbox']
                        candidate = bool(record.get('cutover_generation'))
                        manager['HostConfig']['PortBindings']['8080/tcp'] = (
                            [] if candidate and fault == 'candidate_binding_drift' else u.expected_bindings(settings))
                        if candidate:
                            if fault == 'candidate_not_ready':
                                manager.update(RestartCount=3)
                                manager['State']['Restarting'] = True
                            raise KeyboardInterrupt()

                    with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
                         patch.object(u, 'replace_services', side_effect=replace), \
                         patch.object(u, 'worker_heartbeat_ready', return_value=True):
                        with self.assertRaises(KeyboardInterrupt):
                            self.apply()
                        self.engine.calls.clear()
                        self.engine.deadline = clock[0] + seconds_left
                        with patch.object(u, 'verify_candidate_running') as verify, self.assertRaises(u.Refusal) as caught:
                            self.apply()
                        verify.assert_not_called()
                    if seconds_left < u.ROLLBACK_SECONDS:
                        self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
                        self.assert_submitted_refusal()
                    else:
                        intent = self.receipt()['update']
                        self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', fault))
                        self.assertEqual(self.containers['pandbox']['Image'], image(101))
                        self.assertIsNone(u.deploy_hold(self.state))

    def test_candidate_with_no_readiness_attempt_reports_budget_exhaustion(self):
        with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            self.apply()
        intent = self.receipt()['update']
        with self.assertRaisesRegex(u.CandidateDeadlineFailure, 'before the first attempt') as caught:
            u.verify_running(self.engine, self.installation, self.settings, intent['desired'],
                             intent=intent, seconds=u.MIN_READINESS_ATTEMPT_SECONDS)
        self.assertEqual(caught.exception.details['category'], 'verification_budget_exhausted')

    def exercise_submitted_health_recovery(self, service, status, *, heartbeat=True, transient=False,
                                           started_at='2026-01-01T00:00:00Z'):
        clock = [1000.0]
        self.engine.deadline = 1300.0
        self.engine.diagnostics = u.Diagnostics()
        replace = u.replace_services

        def replace_services(*args):
            replace(*args)
            for name in u.SERVICES:
                self.containers[name]['State']['Health']['Status'] = 'healthy'

        def advance(seconds):
            clock[0] += seconds
            if transient and clock[0] >= 1002:
                self.containers[service]['State']['Health']['Status'] = 'starting'

        def worker_heartbeat(*_):
            return heartbeat if self.containers['pandbox']['Image'] == image(1) else True

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u.time, 'sleep', side_effect=advance), \
             patch.object(u, 'replace_services', side_effect=replace_services), \
             patch.object(u, 'worker_heartbeat_ready', side_effect=worker_heartbeat):
            with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                self.apply()
            self.assertEqual(self.receipt()['update']['phase'], 'submitted')
            state = self.containers[service]['State']
            state['Health']['Status'] = status
            if started_at is not None:
                state['StartedAt'] = started_at
            self.engine.calls.clear()
            with self.assertRaises(u.Refusal) as caught:
                self.apply()
        self.assertGreaterEqual(self.engine.deadline - clock[0], u.ROLLBACK_SECONDS)
        return caught.exception

    def test_submitted_recovery_rolls_back_persistent_unhealthy_services(self):
        for service in u.SERVICES:
            with self.subTest(service=service):
                self.setUp()
                failure = self.exercise_submitted_health_recovery(service, 'unhealthy')
                self.assertIn('rolled_back:', str(failure))
                intent = self.receipt()['update']
                self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_not_ready'))
                evidence = self.engine.diagnostics.value['failures']['recovery']['details']
                self.assertEqual(evidence['persistent_failures'], [dict(service=service, check='docker_unhealthy')])

    def test_submitted_recovery_rolls_back_a_persistently_missing_worker_heartbeat(self):
        failure = self.exercise_submitted_health_recovery('tool-worker', 'healthy', heartbeat=False)
        self.assertIn('rolled_back:', str(failure))
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')
        evidence = self.engine.diagnostics.value['failures']['recovery']['details']
        self.assertEqual(evidence['persistent_failures'], [dict(service='tool-worker', check='worker_heartbeat_not_ready')])

    def test_submitted_recovery_keeps_starting_and_transient_services(self):
        for status in ('starting', 'unhealthy'):
            with self.subTest(initial_status=status):
                self.setUp()
                failure = self.exercise_submitted_health_recovery('pandbox', status, transient=True)
                self.assertEqual(failure.code, 'candidate_failure_unproven')
                self.assertIn('candidate failure could not be established', str(failure))
                self.assert_submitted_refusal('candidate_failure_unproven')

    def test_submitted_recovery_requires_an_observed_worker_heartbeat_failure(self):
        failure = self.exercise_submitted_health_recovery('tool-worker', 'healthy', heartbeat=None)
        self.assertEqual(failure.code, 'candidate_failure_unproven')
        self.assert_submitted_refusal('candidate_failure_unproven')

    def test_submitted_recovery_requires_a_health_snapshot_with_a_start_identity(self):
        failure = self.exercise_submitted_health_recovery('pandbox', 'unhealthy', started_at=None)
        self.assertEqual(failure.code, 'candidate_failure_unproven')
        self.assert_submitted_refusal('candidate_failure_unproven')

    def test_worker_probe_is_bounded_by_the_fixture_deadline(self):
        engine = object.__new__(u.Engine)
        engine.context = 'default'
        engine.deadline = 1100.0
        engine.call_raw = Mock()
        with patch.object(u.time, 'monotonic', return_value=1000.0):
            with u.bounded_deadline(engine, 1000.0 + u.READINESS_CHECK_SECONDS):
                u.check_worker_probe(engine, {'Id': 'exact-worker'})
            with u.bounded_deadline(engine, 1003.0):
                u.check_worker_probe(engine, {'Id': 'exact-worker'})
        self.assertEqual([call.args[1] for call in engine.call_raw.call_args_list], [5, 3])
        self.assertTrue(all('exact-worker' in call.args[0] for call in engine.call_raw.call_args_list))
        self.assertEqual(engine.deadline, 1100.0)

    def test_preflight_has_its_own_window_before_the_candidate_deadline(self):
        clock = [1000.0]
        self.engine.deadline = 1171.0

        def smoke(*_):
            self.assertEqual(self.engine.deadline, 1045.0)
            clock[0] += 6

        def verify(*_, **kwargs):
            self.assertEqual(self.engine.deadline, 1051.0)
            self.assertEqual(self.engine.deadline - clock[0], 45.0)
            self.assertEqual(self.receipt()['update']['phase'], 'submitted')

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'probe_preflight', side_effect=smoke), patch.object(u, 'verify_running', side_effect=verify):
            self.assertEqual(self.apply(), 'updated')

    def test_preflight_leaving_insufficient_reserve_refuses_before_quiesce(self):
        clock = [1000.0]
        self.engine.deadline = 1140.0

        def smoke(*_):
            clock[0] += 21

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'probe_preflight', side_effect=smoke), self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
        self.assertFalse((self.state / 'deployment.json').exists())
        self.assertIsNone(u.deploy_hold(self.state))
        self.assertEqual(self.environments, [])

    def test_fourteen_second_candidate_window_never_dispatches_compose_stop(self):
        clock = [1000.0]
        self.engine.deadline = 1140.0

        def smoke(*_):
            clock[0] += 6

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(u, 'probe_preflight', side_effect=smoke) as preflight, patch.object(u, 'verify_running'), \
             self.assertRaises(u.Refusal) as caught:
            self.apply()
        preflight.assert_called_once()
        self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
        self.assertFalse((self.state / 'deployment.json').exists())
        self.assertIsNone(u.deploy_hold(self.state))
        self.assertFalse(any(call[0] == 'compose' and 'stop' in call for call in self.engine.calls))

    def test_insufficient_rollback_reserve_refuses_before_quiesce(self):
        self.engine.deadline = time.monotonic() + u.ROLLBACK_SECONDS - 1
        with self.assertRaisesRegex(u.Refusal, 'insufficient deployment time'):
            self.apply()
        self.assertFalse((self.state / 'deployment.json').exists())
        self.assertEqual(self.environments, [])

    def test_deploy_deadline_counts_time_spent_before_entering_the_updater(self):
        policy = self.root / 'ci/job-policy.json'
        policy.parent.mkdir()
        policy.write_text(json.dumps({'script_seconds': 720}))
        started = datetime.datetime.fromtimestamp(10000, datetime.timezone.utc).isoformat()
        for job in ('deploy:v1', 'deploy:v1:manual'):
            with self.subTest(job=job), patch.dict(os.environ, {'CI_JOB_NAME': job, 'CI_JOB_STARTED_AT': started}), \
                 patch.object(u.time, 'time', return_value=10640), patch.object(u.time, 'monotonic', return_value=5000), \
                 patch.object(u, 'ROOT', self.root), patch.object(u, 'Engine') as engine:
                u.stored_engine(self.state)
                engine.assert_called_once_with(context='default', deadline=5070)

    def test_crash_loop_rollback_does_not_start_a_previously_stopped_worker(self):
        self.containers['tool-worker']['State'].update(Running=False, Status='exited')
        original = self.engine.call

        def crash_candidate(args, **kwargs):
            result = original(args, **kwargs)
            if args[0] == 'compose' and 'up' in args:
                manager = self.containers['pandbox']
                if manager['Config']['Labels'].get(u.CUTOVER_LABEL):
                    manager['State']['Restarting'] = True
                    manager['RestartCount'] = 3
            return result

        with patch.object(self.engine, 'call', side_effect=crash_candidate), patch.object(u, 'worker_heartbeat_ready') as heartbeat:
            with self.assertRaisesRegex(u.Refusal, 'rolled_back: the candidate Manager is repeatedly restarting'):
                self.apply()
            heartbeat.assert_not_called()
        intent = self.receipt()['update']
        self.assertEqual(intent['outcome'], 'rollback_verified')
        self.assertEqual(intent['previous_worker'], dict(container_id='tool-worker', running=False))
        self.assertEqual(self.containers['tool-worker']['Image'], image(102))
        self.assertEqual(self.containers['tool-worker']['State']['Status'], 'created')
        self.assertFalse(any(call[:2] == ['exec', 'tool-worker'] for call in self.engine.calls))
        self.assertFalse(any('tool-worker' in call and '--no-start' not in call
                             for call in self.engine.untagged_launches))

    def test_authoritative_journal_io_failure_still_refuses_cutover(self):
        original = u.atomic_json
        def write(path, value):
            if path == self.state/'deployment.json': raise PermissionError(errno.EACCES, 'journal unavailable')
            return original(path, value)
        with patch.object(u, 'atomic_json', side_effect=write):
            with self.assertRaises(PermissionError): self.apply()
        self.assertFalse(any('stop' in call or 'up' in call for call in self.engine.calls))
        self.assertEqual(self.containers['pandbox']['Image'], image(101))

    def test_real_verifier_uses_exact_container_healthcheck_without_host_network(self):
        bind_address = '192.0.2.10'
        self.settings['compose']['PANDBOX_BIND_ADDRESS'] = bind_address
        self.containers['pandbox']['HostConfig']['PortBindings']['8080/tcp'][0]['HostIp'] = bind_address
        self.containers['pandbox']['Id']='exact-manager'
        with patch.object(u,'worker_heartbeat_ready',return_value=True),patch('socket.socket.connect',side_effect=AssertionError('Runner HTTP is unavailable')):
            u.verify_running(self.engine,self.installation,self.settings,self.previous())
        self.assertIn(['exec','exact-manager','/app/pandbox','healthcheck'],self.engine.calls)

    def test_wrong_release_or_changed_container_cannot_satisfy_health_verification(self):
        for fault in ('image','revision','replaced_container'):
            with self.subTest(fault=fault):
                self.setUp()
                expected=self.previous()
                if fault=='image':expected['images']['manager']=image(999)
                if fault=='revision':expected['source_sha']='c'*40
                original=self.engine.call
                def call(args,**kwargs):
                    result=original(args,**kwargs)
                    if args[-1]=='healthcheck' and fault=='replaced_container':self.containers['pandbox']['Id']='other-manager'
                    return result
                with patch.object(self.engine,'call',side_effect=call),patch.object(u,'worker_heartbeat_ready',return_value=True):
                    with self.assertRaises(u.Refusal):u.verify_running(self.engine,self.installation,self.settings,expected,seconds=.01)
                if fault!='replaced_container':self.assertFalse(any(call[-1]=='healthcheck' for call in self.engine.calls))

    def test_readiness_errors_keep_distinct_candidate_and_rollback_evidence_without_secrets(self):
        path=self.state/'safe-evidence.json'
        self.engine.diagnostics=u.Diagnostics(path)
        original=self.engine.call
        def call(args,**kwargs):
            if args[0]=='exec' and args[-1]=='healthcheck':
                if self.containers['pandbox']['Image']==image(1):
                    raise u.HealthcheckFailure(dict(category='http_rejected',http_status=503,exit_status=1))
                raise u.HealthcheckFailure(dict(category='http_timeout',exit_status=1))
            return original(args,**kwargs)
        verify=u.verify_running
        def bounded(*args,**kwargs):
            minimum = u.MIN_READINESS_ATTEMPT_SECONDS if kwargs.get('phase') == 'candidate' else 0
            kwargs['seconds'] = minimum + .01
            return verify(*args,**kwargs)
        clock=[0.0]
        def advance(seconds): clock[0]+=seconds
        # Allow exactly one synthetic readiness attempt per release.
        with patch.object(u.time,'monotonic',side_effect=lambda:clock[0]),patch.object(u.time,'sleep',side_effect=advance),patch.object(self.engine,'call',side_effect=call),patch.object(u,'worker_heartbeat_ready',return_value=True),patch.object(u,'verify_running',side_effect=bounded):
            with self.assertRaisesRegex(u.Refusal,'recovery required'):self.apply()
        report=json.loads(path.read_text())
        self.assertEqual(report['failures']['candidate']['details']['http_status'],503)
        self.assertEqual(report['failures']['rollback']['details']['category'],'http_timeout')
        self.assertIn('http_rejected',self.receipt()['update']['failure'])
        self.assertIn('http_timeout',self.receipt()['update']['rollback_failure'])
        self.assertNotIn('PRIVATE_SYNTHETIC_KEY',path.read_text())
        self.assertNotIn('compose',report)

    def test_healthy_previous_release_finishes_rollback_without_replacement(self):
        self.pending_rollback()
        saved=copy.deepcopy(self.receipt()['update'])
        with patch.object(u,'worker_heartbeat_ready',return_value=True):
            with self.assertRaisesRegex(u.Refusal,'candidate remains rejected'):self.apply()
        receipt=self.receipt()
        self.assertEqual(receipt['update']['phase'],'rolled_back')
        self.assertEqual(receipt['update']['failure'],saved['failure'])
        self.assertEqual(receipt['update']['rollback_failure'],saved['rollback_failure'])
        self.assertFalse(any('stop' in call or 'up' in call for call in self.engine.calls))
        self.assertEqual(receipt['update']['desired'],saved['desired'])

    def test_old_pending_rollback_is_reconciled_before_new_pipeline_admission(self):
        self.pending_rollback()
        old=copy.deepcopy(self.receipt()['update'])
        for i,component in enumerate(release.COMPONENTS,201):
            ref='registry.invalid/v1-release/'+component+'@'+image(i)
            item=copy.deepcopy(self.images[self.value[component]])
            item.update(Id=image(i),RepoDigests=[ref]);item['Config']['Labels']['org.opencontainers.image.revision']='c'*40
            self.images[ref]=self.images[image(i)]=item
            self.value[component]=ref
        self.images[self.value['sandbox_base']]['Config']['Labels']['io.pandbox.dependencies.base']=self.value['sandbox_prerequisites']
        self.value['source_sha']='c'*40;self.write_bundle()
        provenance=json.loads((self.root/'release.json').read_text());provenance['pipeline_id']=3
        (self.root/'release.json').write_text(json.dumps(provenance))
        with patch.object(u,'worker_heartbeat_ready',return_value=True):
            self.assertEqual(u.update(self.state,self.engine,self.root,'1','3','c'*40),'updated')
        receipt=self.receipt()
        self.assertEqual(receipt['current']['source_sha'],'c'*40)
        self.assertEqual(receipt['current']['pipeline_id'],3)
        self.assertEqual(receipt['history'][-1]['desired']['manifest_sha256'],old['desired']['manifest_sha256'])
        self.assertEqual(receipt['history'][-1]['failure'],old['failure'])
        self.assertEqual(receipt['history'][-1]['rollback_failure'],old['rollback_failure'])
        self.assertEqual(len([call for call in self.engine.calls if call[0]=='compose']),2)

    def test_uncertain_recovery_keeps_old_journal_and_records_the_operation(self):
        self.pending_rollback()
        before=self.receipt()
        path=self.state/'safe-evidence.json';self.engine.diagnostics=u.Diagnostics(path)
        with patch.object(self.engine,'identity',side_effect=[('test-engine','linux/arm64'),u.Refusal('Engine unavailable')]):
            with self.assertRaisesRegex(u.Refusal,'Docker Engine could not be observed'):self.apply()
        before['update'].update(outcome='indeterminate', reason='cutover_engine_unproven')
        self.assertEqual(self.receipt(),before)
        report=json.loads(path.read_text())
        self.assertEqual(report['operations'][0]['phase'],'rolling_back')
        self.assertEqual(report['events'][-1]['phase'],'recovery')
        self.assertEqual(report['events'][-1]['operation_id'],u.operation_id(self.receipt()['update']))

    def test_healthcheck_failures_are_classified_without_exporting_raw_output(self):
        engine=object.__new__(u.Engine)
        for raw,category in [('unexpected status 503 Service Unavailable','http_rejected'),('Get https://user:SECRET@example.invalid: context deadline exceeded','http_timeout'),('dial tcp: connection refused SECRET','connection_refused')]:
            result=SimpleNamespace(returncode=1,stdout='',stderr=json.dumps(dict(msg='healthcheck failed',error=raw)))
            with patch.object(u.subprocess,'run',return_value=result):
                with self.assertRaises(u.HealthcheckFailure) as caught:engine.call_raw(['docker','exec','exact','/app/pandbox','healthcheck'])
                self.assertEqual(caught.exception.details['category'],category)
                self.assertNotIn('SECRET',str(caught.exception)+json.dumps(caught.exception.details))
        result=SimpleNamespace(returncode=1,stdout='',stderr='Error response from daemon: SECRET')
        with patch.object(u.subprocess,'run',return_value=result):
            with self.assertRaises(u.ObservationFailure):engine.call_raw(['docker','exec','exact','/app/pandbox','healthcheck'])

    def test_unavailable_healthcheck_exec_retains_pending_intent_without_rollback(self):
        self.engine.diagnostics=u.Diagnostics(self.state/'safe-evidence.json')
        original=self.engine.call
        def call(args,**kwargs):
            if args[0]=='exec' and args[-1]=='healthcheck':raise u.ObservationFailure('docker_exec_failed',1)
            return original(args,**kwargs)
        with patch.object(self.engine,'call',side_effect=call),patch.object(u,'worker_heartbeat_ready',return_value=True):
            with self.assertRaisesRegex(u.ObservationFailure,'docker_exec_failed'):self.apply()
        self.assertEqual(self.receipt()['update']['phase'],'submitted')
        self.assertEqual(len([call for call in self.engine.calls if call[0]=='compose' and
                              ('stop' in call or 'up' in call)]), 2)
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(self.receipt()['update']))
        report=json.loads((self.state/'safe-evidence.json').read_text())
        self.assertEqual(report['failures']['candidate']['outcome'],'indeterminate')
        self.assertEqual(report['operations'][-1]['phase'],'submitted')

    def test_pending_rollback_still_refuses_corrupted_assets_and_foreign_configuration(self):
        for fault in ('assets','key','installation','image'):
            with self.subTest(fault=fault):
                self.setUp();self.pending_rollback()
                receipt=self.receipt()
                if fault=='assets':(Path(receipt['update']['previous']['root'])/'deploy/compose.yaml').write_text('corrupted')
                elif fault=='key':(self.state/'key').chmod(0o400)
                elif fault=='installation':
                    receipt['update']['installation_id']='foreign';release.atomic_json(self.state/'deployment.json',receipt)
                else:self.containers['pandbox']['Image']=image(999)
                before=(self.state/'deployment.json').read_bytes()
                with self.assertRaises((u.Refusal,ValueError)):self.apply()
                if fault == 'image':
                    expected = json.loads(before)
                    expected['update'].update(outcome='indeterminate', reason='candidate_identity_unproven')
                    self.assertEqual(self.receipt(), expected)
                else:
                    self.assertEqual((self.state/'deployment.json').read_bytes(),before)
                self.assertFalse(any('stop' in call or 'up' in call for call in self.engine.calls))

    def test_diagnostic_evidence_is_bounded_and_keeps_candidate_and_rollback_causes(self):
        report=u.Diagnostics(self.state/'safe-evidence.json')
        report.record(phase='candidate',outcome='failed',details=dict(category='http_rejected',http_status=503))
        for attempt in range(200):report.record(phase='rollback',outcome='waiting',attempt=attempt)
        report.record(phase='rollback',outcome='failed',details=dict(category='http_timeout'))
        self.assertEqual(len(report.value['events']),64)
        self.assertEqual(report.value['failures']['candidate']['details']['http_status'],503)
        self.assertEqual(report.value['failures']['rollback']['details']['category'],'http_timeout')

    def test_first_pool_release_refuses_open_rooms_before_any_stop(self):
        self.images[self.value['manager']]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
        before = copy.deepcopy(self.containers)
        with patch.object(u, 'open_rooms', return_value=(True, [])) as rooms, \
             self.assertRaisesRegex(u.Refusal, 'Please close all rooms') as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'open_rooms')
        rooms.assert_called_once_with(self.engine, self.installation, 'mongo')
        self.assertEqual(self.containers, before)
        self.assertFalse(any(args[0] == 'compose' for args in self.engine.calls))
        self.assertFalse((self.state/'deployment.json').exists())

    def test_room_opened_before_the_cutover_stop_returns_the_previous_release(self):
        self.images[self.value['manager']]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
        with patch.object(u, 'open_rooms', side_effect=[(False, []), (False, ['sandbox'])]), patch.object(u, 'verify_running'), \
             self.assertRaisesRegex(u.Refusal, 'rolled_back: Please close all rooms') as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'open_rooms')
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertEqual(self.receipt()['update']['phase'], 'rolled_back')

    def test_cli_reports_the_room_guidance_on_stderr(self):
        for code, text in (('open_rooms', u.ROOMS_OPEN), ('rooms_unconfirmed', u.ROOMS_UNCONFIRMED)):
            stderr = io.StringIO()
            with self.subTest(code=code), patch.object(u, 'main', side_effect=u.Refusal(text, code=code)), \
                 patch.object(u.sys, 'stderr', stderr), self.assertRaises(SystemExit) as exited:
                u.cli()
            self.assertEqual(exited.exception.code, 1)
            self.assertEqual(json.loads(stderr.getvalue()), dict(status='failed', reason=code, message=text,
                                                                 details=dict(error_type='Refusal')))

    def test_unreadable_rooms_after_the_stop_return_the_previous_release(self):
        self.images[self.value['manager']]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
        with patch.object(u, 'open_rooms', side_effect=[(False, []), u.Refusal('Mongo stopped')]), \
             patch.object(u, 'verify_running'), self.assertRaisesRegex(u.Refusal, 'rolled_back: Open rooms could not be checked') as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'rooms_unconfirmed')
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertTrue(self.containers['pandbox']['State']['Running'])

    @patch.object(u, 'mac_physical_cpus', lambda: '')
    def test_systemd_slice_cutover_and_return_to_earlier_images(self):
        self.images[image(1)]['Config']['Labels'][u.systemd_pool.LABEL] = 'true'
        candidate = dict(images=self.value, root=str(self.root), cutover_generation='candidate')
        overlays = []
        call = self.engine.call
        def observe(args, **kwargs):
            if args[0] == 'info':
                return json.dumps(dict(CgroupDriver='systemd', CgroupVersion='2'))
            if args[0] == 'compose' and 'up' in args:
                files = [Path(path) for flag, path in zip(args, args[1:]) if flag == '--file']
                overlays.append(json.loads(files[-1].read_text())['services'] if len(files) > 1 else {})
            return call(args, **kwargs)
        mount = dict(source='/sys/fs/cgroup/test.slice', target=u.systemd_pool.MOUNT, read_only=True)
        overlay = {service: dict(volumes=[mount]) for service in u.SERVICES}
        with patch.object(u.systemd_pool, 'local_systemd', return_value=True), \
             patch.object(u.systemd_pool, 'prepare', side_effect=[ValueError('foreign'), u.systemd_pool.BusySlice('busy'), overlay]) as prepare, \
             patch.object(self.engine, 'call', side_effect=observe):
            with self.assertRaises(u.CandidateFailure) as foreign:
                u.replace_services(self.engine, self.installation, self.settings, candidate)
            self.assertEqual(foreign.exception.code, 'sandbox_slice_unavailable')
            with self.assertRaises(u.CandidateFailure) as busy:
                u.replace_services(self.engine, self.installation, self.settings, candidate)
            self.assertEqual(busy.exception.code, u.ROOMS_OPEN_CODE)
            # The slice is written only after the confirmed stop; a refusal starts nothing.
            self.assertEqual(sum('stop' in args for args in self.engine.calls), 2)
            self.assertFalse(any('up' in args for args in self.engine.calls))
            u.replace_services(self.engine, self.installation, self.settings, candidate)
            u.replace_services(self.engine, self.installation, self.settings, dict(self.previous(), root=str(self.root)))
            u.replace_services(self.engine, self.installation, self.settings, dict(candidate, cutover_generation=None, restore_slice=True))
        self.assertEqual(prepare.call_count, 3)
        self.assertEqual(overlays, [{service: dict(volumes=[mount], labels={u.CUTOVER_LABEL: 'candidate'})
                                    for service in u.SERVICES}, {}, u.systemd_pool.bindings('a' * 32)])

    def slice_update(self, *outcomes):
        """Run update() on a systemd Engine; prepare returns or raises outcomes in order."""
        self.images[self.value['manager']]['Config']['Labels'][u.systemd_pool.LABEL] = 'true'
        self.prepared = []
        call = self.engine.call
        def observe(args, **kwargs):
            if args == ['info', '--format', '{{json .}}']:
                return json.dumps(dict(CgroupDriver='systemd', CgroupVersion='2'))
            return call(args, **kwargs)
        queue = list(outcomes)
        def prepare(installation, info, *, apply, deadline):
            self.prepared.append(dict(apply=apply, deadline=deadline, engine_deadline=self.engine.deadline,
                                      stopped=sum('stop' in args for args in self.engine.calls)))
            outcome = queue.pop(0)
            if isinstance(outcome, BaseException):
                raise outcome
            return outcome() if callable(outcome) else outcome
        return (patch.object(u.systemd_pool, 'local_systemd', return_value=True),
                patch.object(u.systemd_pool, 'prepare', side_effect=prepare),
                patch.object(self.engine, 'call', side_effect=observe))

    def slice_overlay(self):
        return u.systemd_pool.bindings(self.installation['installation_id'])

    def test_a_busy_slice_refuses_a_new_update_before_anything_stops(self):
        before = copy.deepcopy(self.containers)
        local, prepare, engine = self.slice_update(u.systemd_pool.BusySlice('busy'))
        with local, prepare, engine, self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertNotIsInstance(caught.exception, u.CandidateFailure)
        self.assertEqual(caught.exception.code, u.ROOMS_OPEN_CODE)
        self.assertNotIn('rolled_back', str(caught.exception))
        # This is no pool transition: the check does not depend on one.
        self.assertEqual([(step['apply'], step['stopped']) for step in self.prepared], [(False, 0)])
        self.assertFalse(any(action in args for args in self.engine.calls for action in ('stop', 'up', 'start')))
        self.assertEqual(self.containers, before)
        self.assertFalse((self.state / 'deployment.json').exists())
        self.assertIsNone(u.deploy_hold(self.state))

    def test_an_unusable_slice_refuses_a_new_update_with_its_reason(self):
        before = copy.deepcopy(self.containers)
        local, prepare, engine = self.slice_update(ValueError('synthetic slice state'))
        with local, prepare, engine, self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertNotIsInstance(caught.exception, u.CandidateFailure)
        # The CLI reports only the closed reason, never the cause.
        self.assertEqual(u.safe_failure(caught.exception), u.SLICE_UNAVAILABLE_CODE)
        self.assertFalse(any('stop' in args for args in self.engine.calls))
        self.assertEqual(self.containers, before)

    def test_a_slice_taken_after_the_check_returns_the_previous_release(self):
        local, prepare, engine = self.slice_update(self.slice_overlay(), u.systemd_pool.BusySlice('busy'))
        with local, prepare, engine, patch.object(u, 'verify_running'), \
                self.assertRaisesRegex(u.Refusal, 'rolled_back: Please close all rooms') as caught:
            self.apply()
        self.assertEqual(caught.exception.code, u.ROOMS_OPEN_CODE)
        self.assertEqual([(step['apply'], step['stopped']) for step in self.prepared], [(False, 0), (True, 1)])
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertTrue(self.containers['pandbox']['State']['Running'])
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')

    def test_the_slice_deadline_after_the_stop_returns_the_previous_release(self):
        exhausted = u.systemd_pool.SystemctlError('enable', 'deadline', 'timed out at the deadline')
        local, prepare, engine = self.slice_update(self.slice_overlay(), exhausted)
        deadline = self.engine.deadline
        with local, prepare, engine, patch.object(u, 'verify_running'), \
                self.assertRaisesRegex(u.Refusal, 'rolled_back: candidate readiness budget exhausted'):
            self.apply()
        intent = self.receipt()['update']
        self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_not_ready'))
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        # Both decisions share the candidate budget; the rollback reserve stays outside it.
        for step in self.prepared:
            self.assertEqual(step['deadline'], step['engine_deadline'])
            self.assertLessEqual(step['deadline'], deadline - u.ROLLBACK_SECONDS)

    def test_a_docker_timeout_reading_the_image_after_the_stop_returns_the_previous_release(self):
        self.assert_slice_read_after_the_stop_returns(
            'image', u.DockerCallTimeout('Docker operation unavailable: image inspect'), 'candidate_not_ready')

    def test_a_docker_timeout_reading_the_engine_after_the_stop_returns_the_previous_release(self):
        self.assert_slice_read_after_the_stop_returns(
            'info', u.DockerCallTimeout('Docker operation unavailable: info'), 'candidate_not_ready')

    def test_an_unexpected_answer_after_the_stop_returns_the_previous_release(self):
        for kind, answer in (('image', lambda value: dict(value, Config=None)),
                             ('image', lambda value: dict(value, Config=dict(value['Config'], Labels=['x']))),
                             # An empty list is no answer either, not a Manager without the slice.
                             ('image', lambda value: dict(value, Config=dict(value['Config'], Labels=[]))),
                             ('info', lambda value: json.dumps([value]))):
            with self.subTest(kind=kind):
                self.setUp()
                self.assert_slice_read_after_the_stop_returns(kind, answer, u.SLICE_UNAVAILABLE_CODE)

    def assert_slice_read_after_the_stop_returns(self, kind, fault, reason):
        """One read of the slice decision fails after the confirmed stop only.

        Before it and for the rollback the Engine answers normally.
        """
        local, prepare, engine = self.slice_update(self.slice_overlay())
        # The candidate's Manager image ID, as the cutover names it.
        manager, faults = image(1), [fault]
        stopped = lambda: any('stop' in args for args in self.engine.calls)
        def answer(value):
            failure = faults.pop()
            if isinstance(failure, BaseException):
                raise failure
            return failure(value)
        candidate = manager
        with local, prepare, engine:
            inspect, call = self.engine.inspect, self.engine.call
            def faulty_inspect(kind_, value):
                result = inspect(kind_, value)
                return answer(result) if kind == 'image' and kind_ == 'image' and value == manager and faults and stopped() else result
            def faulty_call(args, **kwargs):
                result = call(args, **kwargs)
                return answer(json.loads(result)) if kind == 'info' and args[0] == 'info' and faults and stopped() else result
            with patch.object(self.engine, 'inspect', side_effect=faulty_inspect), \
                    patch.object(self.engine, 'call', side_effect=faulty_call), patch.object(u, 'verify_running'), \
                    self.assertRaisesRegex(u.Refusal, 'rolled_back: ') as caught:
                self.apply()
        self.assertFalse(faults)
        # The check before the stop ran, the slice was never applied.
        self.assertEqual([step['apply'] for step in self.prepared], [False])
        self.assertFalse([env for env in self.environments if env['PANDBOX_APP_IMAGE'] == candidate])
        intent = self.receipt()['update']
        self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', reason))
        # The closed projection keeps the reason for the CLI and the history.
        self.assertEqual(u.safe_failure(intent['failure_reason']), reason)
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertTrue(self.containers['pandbox']['State']['Running'])

    def test_a_slow_successful_slice_leaves_no_candidate_start(self):
        self.assert_no_candidate_start_after_a_slow_slice(self.slice_overlay)

    def test_a_slow_step_without_a_slice_overlay_leaves_no_candidate_start(self):
        # On cgroupfs, or for a Manager image without the label, Docker can
        # still spend the time while nothing is written.
        self.assert_no_candidate_start_after_a_slow_slice(dict)

    def test_a_slow_step_without_a_slice_decision_leaves_no_candidate_start(self):
        self.assert_no_candidate_start_after_a_slow_slice(lambda: None)

    def assert_no_candidate_start_after_a_slow_slice(self, overlay):
        clock = [time.monotonic()]
        def slow():
            # The calls succeed, but leave exactly the margin that
            # verify_running does not enter for a first attempt.
            clock[0] = self.engine.deadline - u.MIN_READINESS_ATTEMPT_SECONDS
            return overlay()
        local, prepare, engine = self.slice_update(overlay(), slow)
        candidate = image(1)
        with local, prepare, engine, patch.object(u, 'verify_running'), \
                patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
                self.assertRaisesRegex(u.Refusal, 'rolled_back: candidate readiness budget exhausted'):
            self.apply()
        self.assertEqual([step['apply'] for step in self.prepared], [False, True])
        self.assertFalse([env for env in self.environments if env['PANDBOX_APP_IMAGE'] == candidate])
        self.assertTrue([env for env in self.environments if env['PANDBOX_APP_IMAGE'] == image(101)])
        intent = self.receipt()['update']
        self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_not_ready'))
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertTrue(self.containers['pandbox']['State']['Running'])

    def test_a_resumed_cutover_prepares_the_slice_only_after_its_stop(self):
        local, prepare, engine = self.slice_update(self.slice_overlay(), KeyboardInterrupt(), self.slice_overlay())
        with local, prepare, engine, patch.object(u, 'worker_heartbeat_ready', return_value=True):
            with self.assertRaises(KeyboardInterrupt):
                self.apply()
            self.assertEqual(self.receipt()['update']['phase'], 'submitted')
            self.assertFalse(self.containers['pandbox']['State']['Running'])
            self.prepared.clear()
            self.engine.calls.clear()
            with patch.object(u, 'verify_running'):
                self.assertEqual(self.apply(), 'updated')
        self.assertEqual([(step['apply'], step['stopped']) for step in self.prepared], [(True, 1)])
        self.assertEqual(self.containers['pandbox']['Image'], image(1))

    def test_first_systemd_pool_after_cgroupfs_only_release(self):
        for ref in (image(101), image(1)):
            self.images[ref]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
        self.images[image(1)]['Config']['Labels'][u.systemd_pool.LABEL] = 'true'
        with patch.object(u.systemd_pool, 'local_systemd', return_value=True):
            for driver in ('systemd', 'cgroupfs'):
                with patch.object(self.engine, 'call', return_value=driver), patch.object(u, 'observe', return_value=self.containers):
                    def transition():
                        return u.pool_transition(self.engine, self.previous()['images'], dict(manager=image(1)), self.installation)
                    self.assertEqual(transition(), driver == 'systemd')
                    self.images[image(101)]['Config']['Labels'][u.systemd_pool.LABEL] = 'true'
                    self.assertEqual(transition(), driver == 'systemd')
                    with patch.dict(self.containers['pandbox'], Mounts=[dict(Destination=u.systemd_pool.MOUNT)]):
                        self.assertFalse(transition())

    def test_rooms_are_checked_only_on_the_first_pool_release(self):
        for previous, desired, first in ((None, None, False), ('true', 'true', False), (None, 'true', True)):
            with self.subTest(previous=previous, desired=desired):
                self.images[image(101)]['Config']['Labels'][u.POOL_IMAGE_LABEL] = previous
                self.images[image(1)]['Config']['Labels'][u.POOL_IMAGE_LABEL] = desired
                self.assertEqual(u.pool_transition(self.engine, self.previous()['images'], dict(manager=image(1)), self.installation), first)

    def test_first_pool_release_checks_rooms_before_the_stop_and_again_before_the_start(self):
        self.images[self.value['manager']]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
        steps = []
        def rooms(*args):
            steps.append('rooms')
            return False, []
        compose = u.compose
        def ordered(engine, settings, release, args):
            steps.extend(step for step in ('stop', 'up') if step in args)
            return compose(engine, settings, release, args)
        with patch.object(u, 'open_rooms', side_effect=rooms), patch.object(u, 'compose', side_effect=ordered), \
             patch.object(u, 'verify_running'):
            self.assertEqual(self.apply(), 'updated')
        self.assertEqual(steps, ['rooms', 'stop', 'rooms', 'up'])
        self.assertEqual(self.receipt()['update']['phase'], 'committed')

    def test_interrupted_first_pool_update_rechecks_only_after_the_stop(self):
        class Interrupted(BaseException):
            pass
        for code, reply in ((u.ROOMS_OPEN_CODE, (True, [])), (u.ROOMS_UNCONFIRMED_CODE, u.Refusal('Mongo is slow'))):
            with self.subTest(code=code):
                self.setUp()
                self.images[self.value['manager']]['Config']['Labels'][u.POOL_IMAGE_LABEL] = 'true'
                # Interrupted after the stop, before the recheck: both writers are stopped.
                with patch.object(u, 'open_rooms', side_effect=[(False, []), Interrupted()]), self.assertRaises(Interrupted):
                    self.apply()
                self.assertEqual(self.receipt()['update']['phase'], 'submitted')
                self.assertFalse(any(self.containers[service]['State']['Running'] for service in u.SERVICES))
                # The retry has no plain first check: the room is found after the
                # stop and the previous release runs again, with the reason.
                with patch.object(u, 'open_rooms', side_effect=[reply]) as rooms, patch.object(u, 'verify_running'), \
                     self.assertRaisesRegex(u.Refusal, 'rolled_back') as caught:
                    self.apply()
                self.assertEqual((caught.exception.code, rooms.call_count), (code, 1))
                self.assertTrue(all(self.containers[service]['State']['Running'] for service in u.SERVICES))
                self.assertEqual(self.containers['pandbox']['Image'], image(101))
                # Once the rooms are closed, the update goes through.
                with patch.object(u, 'open_rooms', return_value=(False, [])), patch.object(u, 'verify_running'):
                    self.assertEqual(self.apply(), 'updated')

    def test_room_check_skips_the_managers_own_confirmation_sessions(self):
        go = (Path(__file__).parent.parent / 'internal/session/environment_probe.go').read_text()
        self.assertIn('const EnvironmentProbeOwner = "%s"' % u.PROBE_OWNER, go)
        self.assertIn('owner_id:{$ne:"%s"}' % u.PROBE_OWNER, u.OPEN_ROOMS)

    def test_open_rooms_count_sessions_and_sandboxes_but_not_login_or_system_containers(self):
        def row(id, state='exited', role='', confirmation='', session='', unit=''):
            return json.dumps(dict(id=id, state=state, role=role, confirmation=confirmation, session=session, unit=unit))
        rows = [row('w', role='workspace'), row('s', role='service'), row('c', role='workspace', confirmation='true'),
                row('l', 'running', role='login'), row('i', 'running', role='tool-installer'),
                row('x', role='tool-installer'), row('a', 'running', role='tool-installer', session='auth-cleanup-1'),
                row('u', 'running', unit='attempt'), row('v', unit='attempt')]
        engine = SimpleNamespace(call=Mock(side_effect=['banner\ntrue\n', '\n'.join(rows)]))
        self.assertEqual(u.open_rooms(engine, self.installation, 'mongo'), (True, ['w', 's', 'i', 'u']))
        self.assertIn('label=io.pandbox.installation-id=' + 'a'*32, engine.call.call_args_list[1].args[0])
        for reply in (['["room"]', ''], u.Refusal('exec failed')):
            engine = SimpleNamespace(call=Mock(side_effect=reply))
            with self.subTest(reply=reply), self.assertRaisesRegex(u.Refusal, 'could not be checked') as caught:
                u.require_closed_rooms(engine, self.installation, 'mongo')
            self.assertEqual(caught.exception.code, 'rooms_unconfirmed')

    def test_update_repeat_and_exact_scope(self):
        with patch.object(u,'verify_running'):
            self.assertEqual(self.apply(),'updated')
            self.assertEqual(self.apply(),'already_current')
        mutating = [args for args in self.engine.calls if args[0]=='compose']
        self.assertEqual(len(mutating),2)
        self.assertEqual(mutating[-1][-5:],['-d','--no-build','--no-deps','pandbox','tool-worker'])
        self.assertNotIn('mongo',mutating[-1])
        self.assertEqual((self.state/'key').read_text(),'PRIVATE_SYNTHETIC_KEY')
        self.assertEqual((self.state/'key').stat().st_mode & 0o777,0o440)

    def test_ci_ownership_is_not_projected(self):
        with patch.dict(os.environ,dict(PANDBOX_RESOURCE_MANAGED='true',PANDBOX_RESOURCE_OWNER='ci-job',PANDBOX_RESOURCE_LABELS='PRIVATE_CI_LABEL',COMPOSE_FILE='evil',DOCKER_HOST='evil',GRAYLOG_TRANSPORT='http',GRAYLOG_ENDPOINT='https://ambient.invalid/gelf',GRAYLOG_OUTBOX_DIR='/ambient')):
            env=u.compose_environment(self.settings,dict(images={key:image(index) for index,key in enumerate(release.COMPONENTS)}))
        self.assertFalse(any(name.startswith(('COMPOSE_','PANDBOX_RESOURCE_')) for name in env))
        self.assertNotIn('DOCKER_HOST',env)
        self.assertFalse(any(name in env for name in u.OPTIONAL_LOGGING))

    def test_optional_logging_preserves_http_and_rejects_service_conflicts(self):
        expected={'GRAYLOG_TRANSPORT':'http','GRAYLOG_ENDPOINT':'https://receiver.invalid/gelf'}
        for service in u.SERVICES:
            self.containers[service]['Config']['Env'].extend(k+'='+v for k,v in expected.items())
        values,_=u.effective_settings(self.installation,self.containers)
        for key,value in expected.items():self.assertEqual(values[key],value)
        self.containers['tool-worker']['Config']['Env']=[x for x in self.containers['tool-worker']['Config']['Env'] if not x.startswith('GRAYLOG_TRANSPORT=')]
        with self.assertRaisesRegex(u.Refusal,'setting conflict'):u.effective_settings(self.installation,self.containers)

    def compose_graph(self, settings):
        graph = dict(services={}, networks={'application': {'name': 'test-v1_application'}},
                     secrets={'pandbox_encryption_key': {'file': str(self.state/'key')}})
        level = settings['compose'].get('PANDBOX_LOG_LEVEL', 'info')
        for service in u.SERVICES:
            env = u.environment(self.templates[service])
            env['PANDBOX_LOG_LEVEL'] = level
            graph['services'][service] = dict(environment=env, networks=['application'], labels={})
        graph['services']['pandbox']['ports'] = [dict(published='12345', host_ip='127.0.0.1', target=8080)]
        graph['services']['tool-worker']['volumes'] = [
            dict(target=target, source=saved['Source'], type=saved['Type'], read_only=not saved['RW'])
            for target, saved in settings['baseline']['worker_mounts'].items()]
        return graph

    def translate_worker_binds(self, mounts):
        worker = self.containers['tool-worker']
        worker['HostConfig']['Binds'] = []
        for mount in worker['Mounts']:
            target = mount['Destination']
            if target not in mounts:
                continue
            source = (desktop_binds.DESKTOP_SOCKET_ALIAS if target == u.DOCKER_SOCKET else
                      desktop_binds.DESKTOP_DIRECTORY_PREFIX + mounts[target]['Source'])
            mount['Source'] = source
            worker['HostConfig']['Binds'].append(f'{source}:{target}' + ('' if mount['RW'] else ':ro'))

    def enable_desktop_binds(self):
        socket = next(item for item in self.containers['tool-worker']['Mounts']
                      if item['Destination'] == u.DOCKER_SOCKET)
        socket['Source'] = u.DOCKER_SOCKET
        self.settings = u.capture(self.state, self.engine, overwrite=True)
        self.translate_worker_binds(self.settings['baseline']['worker_mounts'])

    @contextlib.contextmanager
    def observe_desktop_binds(self):
        compose = u.compose

        def with_render(engine, settings, bundle, args):
            if args == ['config', '--format', 'json']:
                return json.dumps(self.compose_graph(settings))
            return compose(engine, settings, bundle, args)

        def verify_socket(engine, worker):
            self.assertTrue(worker['State']['Running'], 'a stopped worker must not be execed')
            self.assertFalse(worker['State'].get('Restarting'), 'a restarting worker must not be execed')
            return self.installation['engine_id']

        with (patch.object(u, 'compose', side_effect=with_render),
              patch.object(u, 'local_desktop', return_value=True),
              patch.object(desktop_binds, 'inspect_worker_socket', side_effect=verify_socket) as socket):
            yield socket

    def test_desktop_binds_pass_update_preflight_and_exact_submitted_recovery(self):
        self.enable_desktop_binds()
        with self.observe_desktop_binds() as socket:
            with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                self.apply()
            submitted = self.receipt()['update']
            self.assertEqual(submitted['phase'], 'submitted')
            self.assertGreaterEqual(socket.call_count, 1)
            socket.reset_mock()
            self.engine.calls.clear()
            with patch.object(u, 'worker_heartbeat_ready', return_value=True):
                self.assertEqual(self.apply(), 'updated')
            self.assertEqual(socket.call_count, 1, 'readiness must probe the live socket before confirming')
        self.assertFalse(any(args[0] == 'compose' and ('up' in args or 'stop' in args) for args in self.engine.calls))
        self.assertEqual(self.receipt()['update']['candidate_containers'], submitted['candidate_containers'])
        self.assertIsNone(u.deploy_hold(self.state))

    def desktop_proxy(self):
        proxy = self.containers['docker-proxy']
        alias = desktop_binds.DESKTOP_SOCKET_ALIAS
        proxy['Mounts'] = [dict(Destination=u.DOCKER_SOCKET, Source=alias, Type='bind', RW=False)]
        proxy['HostConfig']['Binds'] = [f'{alias}:{u.DOCKER_SOCKET}:ro']
        return proxy

    def test_desktop_worker_backoff_can_recover_before_commit(self):
        self.enable_desktop_binds()
        original = self.engine.call
        worker = self.containers['tool-worker']

        def enter_backoff(args, **kwargs):
            result = original(args, **kwargs)
            if args[0] == 'compose' and 'up' in args:
                worker['State']['Restarting'] = True
            return result

        def recover(_):
            self.assertTrue(worker['State']['Restarting'])
            worker['State']['Restarting'] = False

        with (self.observe_desktop_binds() as socket, patch.object(self.engine, 'call', side_effect=enter_backoff),
              patch.object(u.time, 'sleep', side_effect=recover) as wait,
              patch.object(u, 'worker_heartbeat_ready', return_value=True)):
            self.assertEqual(self.apply(), 'updated')
        wait.assert_called_once()
        self.assertEqual(socket.call_count, 2)
        self.assertEqual(self.receipt()['update']['phase'], 'committed')

    @patch.object(u, 'mac_physical_cpus', lambda: '8')
    def test_desktop_rollback_checks_final_stopped_worker_without_start_or_exec(self):
        self.enable_desktop_binds()
        self.containers['tool-worker']['State'].update(Running=False, Status='exited')
        proxy = self.desktop_proxy()
        original = self.engine.call
        proxy_reads = []

        def call(args, **kwargs):
            if args[:2] == ['exec', proxy['Id']] and args[-1] == 'http://127.0.0.1:2375/info':
                proxy_reads.append(args)
                return json.dumps({'ID': self.installation['engine_id']})
            result = original(args, **kwargs)
            if args[0] == 'compose' and 'up' in args and args not in self.engine.untagged_launches:
                manager = self.containers['pandbox']
                manager['State']['Restarting'] = True
                manager['RestartCount'] = 3
                self.containers['tool-worker']['State']['Restarting'] = True
            return result

        with (self.observe_desktop_binds() as socket, patch.object(self.engine, 'call', side_effect=call),
              patch.object(u, 'worker_heartbeat_ready') as heartbeat):
            with self.assertRaisesRegex(u.Refusal, 'rolled_back: the candidate Manager is repeatedly restarting'):
                self.apply()
        heartbeat.assert_not_called()
        socket.assert_not_called()
        self.assertEqual(len(proxy_reads), 1)
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')
        self.assertEqual(self.containers['tool-worker']['State']['Status'], 'created')
        self.assertFalse(any('tool-worker' in args and '--no-start' not in args
                             for args in self.engine.untagged_launches))

    def test_desktop_submitted_crash_loop_can_roll_back_with_restarting_worker(self):
        self.enable_desktop_binds()
        proxy = self.desktop_proxy()
        original = self.engine.call
        reads = []

        def call(args, **kwargs):
            if args[:2] == ['exec', proxy['Id']] and args[-1] == 'http://127.0.0.1:2375/info':
                reads.append(args)
                return json.dumps({'ID': self.installation['engine_id']})
            return original(args, **kwargs)

        with self.observe_desktop_binds() as socket:
            with patch.object(u, 'verify_running', side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
                self.apply()
            self.containers['pandbox']['State']['Restarting'] = True
            self.containers['pandbox']['RestartCount'] = 3
            self.containers['tool-worker']['State']['Restarting'] = True
            socket.reset_mock()
            with (patch.object(self.engine, 'call', side_effect=call),
                  patch.object(u, 'worker_heartbeat_ready', return_value=True),
                  self.assertRaisesRegex(u.Refusal, 'rolled_back: the candidate Manager is repeatedly restarting')):
                self.apply()
            self.assertEqual(socket.call_count, 1, 'only the restored running worker needs live socket proof')
        self.assertEqual(len(reads), 1)
        self.assertEqual(self.receipt()['update']['outcome'], 'rollback_verified')

    def test_record_settings_uses_trusted_host_paths_for_desktop_binds(self):
        custom = self.state / 'operator-docker-config'
        custom.mkdir()
        alias = self.state / 'operator-config-link'
        alias.symlink_to(custom, target_is_directory=True)
        config = self.state / 'config.json'
        source = dict(state_dir=str(self.state), project_name=self.installation['project_name'],
                      public_url=self.installation['url'], docker_config_dir=str(alias))
        release.atomic_json(config, source)
        release.atomic_json(self.state / 'applied-release.json', dict(engine_id=self.installation['engine_id'],
                            docker_context=self.engine.context, config_digest=release.digest(config)))
        expected = u.install_worker_binds(self.state, source, initial_install=True)
        for target, bind in expected.items():
            if target != u.DOCKER_SOCKET:
                Path(bind['Source']).mkdir(parents=True, exist_ok=True)
        self.translate_worker_binds(expected)
        with self.observe_desktop_binds():
            recorded = u.capture(self.state, self.engine, config, overwrite=True, initial_install=True)
            self.assertEqual(recorded['baseline']['worker_mounts'], expected)
            self.assertEqual(recorded['compose']['PANDBOX_WORKER_DOCKER_CONFIG_DIR'], str(custom))
            saved = (self.state / 'settings.json').read_text()
            self.assertNotIn('/host_mnt', saved)
            next(m for m in self.containers['tool-worker']['Mounts'] if m['Destination'] == '/var/cache/pandbox')[
                'Source'] += '/unexpected'
            with self.assertRaises(u.Refusal):
                u.capture(self.state, self.engine, config, overwrite=True, initial_install=True)
        self.assertEqual((self.state / 'settings.json').read_text(), saved)

    def test_linux_installer_records_its_native_engine_transport_socket(self):
        worker = self.containers['tool-worker']
        expected = u.install_worker_binds(self.state, {})
        for item in worker['Mounts']:
            target = item['Destination']
            if target in expected and target != u.DOCKER_SOCKET:
                item['Source'] = expected[target]['Source']
                Path(item['Source']).mkdir(exist_ok=True)
        socket = next(item for item in worker['Mounts'] if item['Destination'] == u.DOCKER_SOCKET)
        socket['Source'] = '/run/ci-host-admission/heavy-shell/docker.sock'
        with patch.object(u.sys, 'platform', 'linux'):
            recorded = u.capture(self.state, self.engine, overwrite=True, initial_install=True)
        self.assertEqual(recorded['baseline']['worker_mounts'][u.DOCKER_SOCKET], socket)

    def test_preflight_preserves_cutover_budget_without_inspecting_buildkit(self):
        clock = [1012.0]
        self.engine.deadline = 1180.0

        def smoke(*args):
            self.assertEqual(len(args), 5)
            clock[0] += 4

        inspect = self.engine.inspect
        call = self.engine.call

        def inspect_without_buildkit(kind, reference):
            self.assertNotEqual(reference, release.BUILDKIT_IMAGE)
            return inspect(kind, reference)

        def call_without_buildkit(args, **kwargs):
            self.assertNotIn(release.BUILDKIT_IMAGE, args)
            return call(args, **kwargs)

        with patch.object(u.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(self.engine, 'inspect', side_effect=inspect_without_buildkit), \
             patch.object(self.engine, 'call', side_effect=call_without_buildkit), \
             patch.object(u, 'probe_preflight', side_effect=smoke) as preflight:
            with self.assertRaises(u.Refusal) as caught:
                self.apply()
        preflight.assert_called_once()
        self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
        self.assertFalse((self.state / 'deployment.json').exists())
        self.assertIsNone(u.deploy_hold(self.state))
        self.assertFalse(any(call[0] == 'compose' and 'stop' in call for call in self.engine.calls))

    def test_legacy_drain_and_rollback_fixture_use_the_same_buildkit_pin(self):
        worker = Path(__file__).resolve().parents[1] / 'internal/tools/local_managed_builder.go'
        pins = re.findall(r'^\s*managedBuildkitImage\s*=\s*"([^"]+)"', worker.read_text(), re.MULTILINE)
        self.assertEqual(pins, [release.BUILDKIT_IMAGE])

    def test_prepared_update_accepts_historical_absent_log_level(self):
        self.preview.stop()
        original = u.compose
        def compose(engine, settings, bundle, args):
            if args == ['config', '--format', 'json']:
                return json.dumps(self.compose_graph(settings))
            return original(engine, settings, bundle, args)
        with patch.object(u, 'compose', side_effect=compose), patch.object(u, 'verify_running'):
            self.assertEqual(self.apply(), 'updated')
        self.assertEqual(self.receipt()['update']['phase'], 'committed')
        for service in u.SERVICES:
            self.assertNotIn('PANDBOX_LOG_LEVEL', u.environment(self.templates[service]))
            self.containers[service]['Config']['Env'].append('PANDBOX_LOG_LEVEL=info')
        u.load_settings(self.state, self.engine, self.installation)

    def test_debug_log_level_survives_update_rollback_and_missing_application_recovery(self):
        for service in u.SERVICES:
            self.containers[service]['Config']['Env'].append('PANDBOX_LOG_LEVEL=debug')
        self.settings = u.capture(self.state, self.engine, overwrite=True)
        self.assertEqual(self.settings['compose']['PANDBOX_LOG_LEVEL'], 'debug')
        with patch.dict(os.environ, PANDBOX_LOG_LEVEL='error'), patch.object(
                u, 'verify_running', side_effect=[u.CandidateFailure('candidate failed'), None]):
            with self.assertRaisesRegex(u.Refusal, 'rolled_back'):
                self.apply()
        self.assertEqual(len(self.environments), 2)
        for env in self.environments:
            self.assertEqual(env['PANDBOX_LOG_LEVEL'], 'debug')
        self.assertEqual(u.load_settings(self.state, self.engine, self.installation), self.settings)
        for service in u.SERVICES:
            del self.containers[service]
        u.load_settings(self.state, self.engine, self.installation, recovery=True)
        self.preview.stop()
        graph = json.dumps(self.compose_graph(self.settings))
        with patch.object(u, 'compose', return_value=graph):
            u.verify_compose(self.engine, self.installation, self.settings, {}, recovery=True, previous={'root': 'saved'})

    def probe_socket_graph(self, value=PROBE_SOCKET_PATH):
        graph = self.compose_graph(self.settings)
        for service in u.SERVICES:
            spec = graph['services'][service]
            spec['environment'][PROBE_SOCKET_KEY] = value
            spec.setdefault('volumes', []).append(dict(type='volume', source=u.PROBE_VOLUME, target=u.PROBE_MOUNT))
        labels = u.installation_labels(self.installation)
        labels.update({'io.pandbox.resource.' + key: value for key, value in
                       zip(u.RESOURCE_LABELS, ('true', 'fixture', 'slot', 'run'))})
        graph['volumes'] = {u.PROBE_VOLUME: dict(name='test-v1_' + u.PROBE_VOLUME, labels=labels)}
        return graph

    def test_host_cpu_only_changes_the_launch_overlay(self):
        self.preview.stop()
        key = 'PANDBOX_MAC_PHYSICAL_CPUS'
        candidate = dict(images={k:image(i) for i,k in enumerate(release.COMPONENTS)}, root='/candidate')
        def call(args, **kwargs):
            files = [Path(value) for flag, value in zip(args, args[1:]) if flag == '--file']
            self.assertEqual(files[0], Path('/candidate/deploy/compose.yaml'))
            if len(files) == 1:
                return None
            self.assertEqual(len(files), 2)
            return json.loads(files[1].read_text())['services']
        with patch.object(self.engine, 'call', side_effect=call), patch.dict(os.environ, {key: '99'}):
            for cores in ('8', ''):
                with patch.object(u, 'mac_physical_cpus', return_value=cores):
                    for args in (['config', '--format', 'json'], ['stop', *u.SERVICES]):
                        self.assertIsNone(u.compose(self.engine, self.settings, candidate, args))
                    for generation in ('', 'new'):
                        actual = u.compose(self.engine, self.settings, dict(candidate, cutover_generation=generation),
                                           ['up', '-d', *u.SERVICES])
                        expected = {}
                        if cores:
                            expected['environment'] = {key: cores}
                        if generation:
                            expected['labels'] = {u.CUTOVER_LABEL: generation}
                        self.assertEqual(actual, {name: expected for name in u.SERVICES} if expected else None)

    def test_host_cpu_observation_supersedes_old_and_ambient_values(self):
        self.preview.stop()
        key = 'PANDBOX_MAC_PHYSICAL_CPUS'
        graph = self.probe_socket_graph()
        self.containers['tool-worker']['Config']['Env'].append(key + '=4')
        with patch.object(u, 'mac_physical_cpus', return_value='8'), patch.dict(os.environ, {key: '99'}):
            env = u.compose_environment(self.settings, dict(images={k:image(i) for i,k in enumerate(release.COMPONENTS)}))
            self.assertEqual(env[key], '8')
            for service in u.SERVICES:
                graph['services'][service]['environment'][key] = '8'
            with patch.object(u, 'compose', return_value=json.dumps(graph)):
                u.verify_compose(self.engine, self.installation, self.settings, {})
            graph['services']['tool-worker']['environment'][key] = '99'
            with patch.object(u, 'compose', return_value=json.dumps(graph)), self.assertRaisesRegex(u.Refusal, 'Mac CPU count'):
                u.verify_compose(self.engine, self.installation, self.settings, {})

    def test_prepared_update_adds_probe_socket_to_historical_containers(self):
        self.preview.stop()
        original = u.compose
        def compose(engine, settings, bundle, args):
            if args == ['config', '--format', 'json']:
                return json.dumps(self.probe_socket_graph())
            return original(engine, settings, bundle, args)
        with patch.object(u, 'compose', side_effect=compose), patch.object(u, 'verify_running'):
            self.assertEqual(self.apply(), 'updated')
        self.assertEqual(self.receipt()['update']['phase'], 'committed')
        self.assertIn(['start', '--attach', 'c'*64], self.engine.calls)
        self.assertIn(['rm', '--force', 'c'*64], self.engine.calls)
        smoke = next(args for args in self.engine.calls if args[0] == 'create')
        self.assertIn(u.POOL_CHECK_ENV, smoke)
        self.assertIn('PANDBOX_UPDATE_SLICE_CHECK=1', smoke)
        volume = self.probe_socket_graph()['volumes'][u.PROBE_VOLUME]
        self.assertEqual(self.volumes[volume['name']]['Labels'], dict(volume['labels'], **{
            'com.docker.compose.project': 'test-v1', 'com.docker.compose.volume': u.PROBE_VOLUME}))

    def test_probe_preflight_refuses_a_volume_from_another_resource_owner(self):
        self.preview.stop()
        graph = self.probe_socket_graph()
        volume = graph['volumes'][u.PROBE_VOLUME]
        self.volumes[volume['name']] = dict(Name=volume['name'], Driver='local', Labels=dict(volume['labels'], **{
            'com.docker.compose.project': 'test-v1', 'com.docker.compose.volume': u.PROBE_VOLUME,
            'io.pandbox.resource.owner': 'another-slot'}))
        with patch.object(u, 'compose', return_value=json.dumps(graph)), self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'probe_socket_smoke_failed')
        self.assertFalse((self.state/'deployment.json').exists())
        self.assertNotIn(['start', '--attach', 'c'*64], self.engine.calls)

    def test_hostile_ipc_refuses_before_intent_or_cutover(self):
        self.preview.stop()
        self.hostile_ipc = True
        before = copy.deepcopy(self.containers)
        graph = json.dumps(self.probe_socket_graph())
        with patch.object(u, 'compose', return_value=graph) as compose, self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'probe_socket_smoke_failed')
        self.assertEqual(self.containers, before)
        self.assertFalse((self.state/'deployment.json').exists())
        self.assertNotIn('stop', [command.args[-1][0] for command in compose.call_args_list])
        self.assertIn(['rm', '--force', 'c'*64], self.engine.calls)
        self.assertIsNone(u.deploy_hold(self.state))

    def test_deploy_hold_survives_an_interrupted_verification_until_recovery_commit(self):
        class Interrupted(BaseException):
            pass

        def interrupt(*args, **kwargs):
            self.assertEqual(self.receipt()['update']['phase'], 'submitted')
            self.assertEqual(kwargs['hold_id'], u.deploy_hold(self.state))
            raise Interrupted()

        with patch.object(u, 'verify_running', side_effect=interrupt), self.assertRaises(Interrupted):
            self.apply()
        intent = self.receipt()['update']
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
        with patch.object(u, 'verify_running') as verify:
            self.assertEqual(self.apply(), 'updated')
        self.assertEqual(verify.call_args.kwargs['hold_id'], u.operation_id(intent))
        self.assertEqual(self.receipt()['update']['phase'], 'committed')
        self.assertIsNone(u.deploy_hold(self.state))

    def test_already_current_clears_only_the_terminal_intents_hold(self):
        class Interrupted(BaseException):
            pass

        with patch.object(u, 'clear_deploy_hold', side_effect=Interrupted), \
             patch.object(u, 'verify_running'), self.assertRaises(Interrupted):
            self.apply()
        intent = self.receipt()['update']
        self.assertEqual(intent['phase'], 'committed')
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
        marker = self.state/'worker'/u.DEPLOY_HOLD
        release.atomic_json(marker, 'f'*24)
        with self.assertRaisesRegex(u.Refusal, 'belongs to another operation'):
            self.apply()
        self.assertEqual(u.deploy_hold(self.state), 'f'*24)
        release.atomic_json(marker, u.operation_id(intent))
        with patch.object(u, 'verify_running'):
            self.assertEqual(self.apply(), 'already_current')
        self.assertIsNone(u.deploy_hold(self.state))

    def test_probe_volume_is_checked_for_each_rendered_and_running_service(self):
        self.preview.stop()
        for service in u.SERVICES:
            graph = self.probe_socket_graph()
            graph['services'][service]['volumes'][-1]['type'] = 'bind'
            with self.subTest(service=service), patch.object(u, 'compose', return_value=json.dumps(graph)):
                with self.assertRaises(u.Refusal):
                    u.verify_compose(self.engine, self.installation, self.settings, {})
        volume = 'test-v1_' + u.PROBE_VOLUME
        for service in u.SERVICES:
            item = self.containers[service]
            item['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
            item['Mounts'].append(dict(Type='volume', Name=volume, Destination=u.PROBE_MOUNT, RW=True))
        u.verify_live_probe(self.containers, volume)
        for service in u.SERVICES:
            mount = self.containers[service]['Mounts'][-1]
            with self.subTest(service=service), patch.dict(mount, Name='another-volume'):
                with self.assertRaisesRegex(u.CandidateFailure, service):
                    u.verify_live_probe(self.containers, volume)

    def test_candidate_with_probe_support_cannot_omit_the_ipc_graph(self):
        self.preview.stop()
        worker = self.images[self.value['tool_worker']]
        worker['Config']['Labels'][u.PROBE_IMAGE_LABEL] = 'true'
        candidate = dict(images={'tool_worker': worker['Id']})
        without_ipc = json.dumps(self.compose_graph(self.settings))
        with patch.object(u, 'compose', return_value=without_ipc), self.assertRaises(u.Refusal) as caught:
            u.verify_compose(self.engine, self.installation, self.settings, candidate)
        self.assertEqual(caught.exception.code, 'unsupported_probe_ipc')

    def test_confirmation_gate_observes_exact_worker_and_refuses_broken_rpc(self):
        volume = 'test-v1_' + u.PROBE_VOLUME
        for service in u.SERVICES:
            item = self.containers[service]
            item['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
            item['Mounts'].append(dict(Type='volume', Name=volume, Destination=u.PROBE_MOUNT, RW=True))
        current = dict(images={component: self.containers[service]['Image']
                               for service, component in u.SERVICES_TO_COMPONENTS.items()}, source_sha='b'*40)
        self.engine.diagnostics = u.Diagnostics()
        original = self.engine.call
        command = ['exec', '--user', '65532:65532', 'tool-worker',
                   '/usr/local/bin/pandbox-tool-worker', 'environment-probe', 'check']
        def call(args, **kwargs):
            if args == command:
                self.engine.calls.append(args)
                self.assertLessEqual(kwargs['timeout'], 5)
                raise u.CommandFailure('socket connection refused')
            return original(args, **kwargs)
        with patch.object(self.engine, 'call', side_effect=call), patch.object(u, 'worker_heartbeat_ready', return_value=True):
            with self.assertRaises(u.CandidateFailure) as caught:
                u.verify_running(self.engine, self.installation, self.settings, current, probe_volume=volume)
        self.assertEqual(caught.exception.code, 'probe_rpc_unavailable')
        self.assertIn(command, self.engine.calls)
        self.assertEqual(self.engine.diagnostics.value['failures']['candidate']['check'], 'environment_confirmation_rpc')

    def test_seventh_readiness_snapshot_refuses_port_drift_with_binding_evidence(self):
        self.engine.diagnostics = u.Diagnostics()
        current = dict(images={component: self.containers[service]['Image']
                               for service, component in u.SERVICES_TO_COMPONENTS.items()})
        bind_address = '192.0.2.11'
        expected = [dict(HostIp=bind_address, HostPort='23148')]
        drifted = [dict(HostIp='127.0.0.1', HostPort='')]
        manager = self.containers['pandbox']
        manager['HostConfig']['PortBindings']['8080/tcp'] = expected
        manager['NetworkSettings']['Ports'] = {'8080/tcp': expected}
        self.settings['compose'].update(PANDBOX_BIND_ADDRESS=bind_address, PANDBOX_PORT='23148')
        snapshots = [copy.deepcopy(self.containers) for _ in range(7)]
        final = snapshots[-1]['pandbox']
        final['HostConfig']['PortBindings']['8080/tcp'] = drifted
        final['State']['Restarting'] = True
        final['RestartCount'] = 3
        self.docker_events = 'restart\tpandbox\t1800000000\n'
        with patch.object(u, 'observe', side_effect=snapshots), patch.object(u.time, 'sleep'), \
             patch.object(u, 'worker_heartbeat_ready', return_value=False):
            with self.assertRaisesRegex(u.Refusal, 'protected mount'):
                u.verify_running(self.engine, self.installation, self.settings, current)
        events = self.engine.diagnostics.value['events']
        self.assertEqual([event['attempt'] for event in events], list(range(1, 8)))
        self.assertEqual([event['outcome'] for event in events], ['waiting'] * 6 + ['indeterminate'])
        for event in events:
            self.assertEqual(event['compose_version'], '2.40.1-desktop.1')
            self.assertEqual(event['engine_version'], '29.0.1')
            self.assertEqual(event['container_events'], [dict(container_id='pandbox', action='restart', time_nano=1800000000)])
            self.assertEqual(event['observed']['pandbox']['network_port_bindings'], expected)
        self.assertEqual([event['observed']['pandbox']['host_port_bindings'] for event in events], [expected] * 6 + [drifted])
        self.assertTrue(events[-1]['observed']['pandbox']['restarting'])
        self.assertEqual(events[-1]['observed']['pandbox']['restart_count'], 3)

    def test_probe_socket_rejects_empty_or_different_existing_value(self):
        self.preview.stop()
        graph = json.dumps(self.probe_socket_graph())
        for service in u.SERVICES:
            self.containers[service]['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
        for service in u.SERVICES:
            env = self.containers[service]['Config']['Env']
            for value in ('', '/private/custom-probe.sock'):
                with self.subTest(service=service, value=value), patch.object(u, 'compose', return_value=graph):
                    env[-1] = f'{PROBE_SOCKET_KEY}={value}'
                    try:
                        with self.assertRaisesRegex(u.Refusal, f'unsupported release-owned configuration: {service}/{PROBE_SOCKET_KEY}'):
                            u.verify_compose(self.engine, self.installation, self.settings, {})
                    finally:
                        env[-1] = f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}'

    def test_probe_socket_rejects_wrong_desired_value_even_when_live_matches(self):
        self.preview.stop()
        wrong = '/private/custom-probe.sock'
        for service in u.SERVICES:
            self.containers[service]['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={wrong}')
        graph = json.dumps(self.probe_socket_graph(wrong))
        with patch.object(u, 'compose', return_value=graph):
            with self.assertRaisesRegex(u.Refusal, 'unsupported release-owned configuration'):
                u.verify_compose(self.engine, self.installation, self.settings, {})

    def test_probe_socket_rolls_back_to_graph_without_key(self):
        self.preview.stop()
        for service in u.SERVICES:
            self.containers[service]['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
        old = json.dumps(self.compose_graph(self.settings))
        with patch.object(u, 'compose', return_value=old):
            u.verify_compose(self.engine, self.installation, self.settings, {}, recovery=True, previous={'root': 'saved'})

    def test_probe_socket_recovery_accepts_one_missing_service_with_old_reference(self):
        self.preview.stop()
        old = json.dumps(self.compose_graph(self.settings))
        desired = json.dumps(self.probe_socket_graph())
        self.containers['pandbox']['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
        del self.containers['tool-worker']
        with patch.object(u, 'compose', side_effect=[desired, old]):
            u.verify_compose(self.engine, self.installation, self.settings, {}, recovery=True, previous={'root': 'saved'})

    def test_compose_refusal_codes_reach_cli_artifact_without_values(self):
        wrong = '/private/ARTIFACT_VALUE_CANARY.sock'
        cases = (
            (PROBE_SOCKET_KEY, 'unsupported_release_constant'),
            ('PANDBOX_MONGO_URI', 'unsupported_configuration_drift'),
        )
        original = self.engine.call
        for key, code in cases:
            with self.subTest(key=key):
                graph = self.compose_graph(self.settings)
                graph['services']['tool-worker']['environment'][key] = wrong
                def call(args, **kwargs):
                    if args[0] == 'compose' and args[-3:] == ['config', '--format', 'json']:
                        return json.dumps(graph)
                    return original(args, **kwargs)
                artifact = self.state / (code + '.json')
                argv = [u.__file__, '--update', '--state-dir', str(self.state), '--component-manifest',
                        str(self.root / 'installer.env'), '--diagnostics', str(artifact)]
                stderr = io.StringIO()
                with patch.object(sys, 'argv', argv), contextlib.redirect_stderr(stderr), \
                     patch.object(update_engine, 'Engine', return_value=self.engine), \
                     patch.object(coordination, 'deployment_lease', return_value=contextlib.nullcontext((None, None))), \
                     patch.object(self.engine, 'call', side_effect=call):
                    with self.assertRaises(SystemExit) as exit_status:
                        runpy.run_path(u.__file__, run_name='__main__')
                self.assertEqual(exit_status.exception.code, 1)
                evidence = artifact.read_text()
                self.assertEqual(json.loads(evidence)['failures']['complete']['reason'], code)
                self.assertEqual(json.loads(stderr.getvalue())['reason'], code)
                self.assertNotIn(wrong, evidence + stderr.getvalue())
                self.assertFalse((self.state / 'deployment.json').exists())
                self.assertEqual(self.environments, [])

    def test_log_level_conflicts_are_refused_before_update(self):
        self.containers['pandbox']['Config']['Env'].append('PANDBOX_LOG_LEVEL=debug')
        with self.assertRaisesRegex(u.Refusal, 'setting conflict: PANDBOX_LOG_LEVEL'):
            u.capture(self.state, self.engine, overwrite=True)
        self.assertEqual(self.environments, [])

    def test_original_config_missing_capture_is_explicit_and_durable(self):
        self.assertEqual(self.settings['provenance'],dict(kind='observed_completed_installation',previous_input_digest='original-input-hash'))
        self.assertEqual(u.capture(self.state,self.engine),self.settings)
        self.assertEqual(self.settings['compose']['PANDBOX_PUBLIC_ORIGIN'],self.installation['url'])
        self.assertNotIn('PRIVATE_SYNTHETIC_KEY',(self.state/'settings.json').read_text())

    def test_record_settings_preserves_the_exact_restored_mongo_binding(self):
        mongo = self.containers['mongo']
        binding = self.installation['project_name'] + '-restore-fixture-0'
        mongo['Mounts'] = [dict(Type='volume', Name=binding, Destination='/data/db', RW=True)]
        self.settings['baseline']['mongo_volume'] = binding
        u.atomic_json(self.state / 'settings.json', self.settings)
        recreated = u.capture(self.state, self.engine, overwrite=True)
        self.assertEqual(recreated['baseline']['mongo_volume'], binding)
        mongo['Mounts'][0]['Name'] = 'pre-restore-mongo'
        retained = (self.state / 'settings.json').read_bytes()
        with self.assertRaisesRegex(u.Refusal, 'Mongo volume binding changed'):
            u.capture(self.state, self.engine, overwrite=True)
        self.assertEqual((self.state / 'settings.json').read_bytes(), retained)

    def test_failed_candidate_rolls_back_but_remains_failed(self):
        with patch.object(u,'verify_running',side_effect=[u.CandidateFailure('candidate failed'),None]):
            with self.assertRaisesRegex(u.Refusal,'rolled_back'):
                self.apply()
        self.assertEqual(self.receipt()['update']['phase'],'rolled_back')
        self.assertEqual(self.containers['pandbox']['Image'],image(101))
        self.assertEqual(self.receipt()['current']['source_sha'],'b'*40)

    def test_unverified_rollback_retains_the_safe_failure_and_recovery_intent(self):
        reason='candidate readiness verification failed at worker_heartbeat_after_start'
        with patch.object(u,'verify_running',side_effect=[u.CandidateFailure('candidate failed'),u.CandidateFailure(reason)]):
            with self.assertRaisesRegex(u.Refusal,reason):self.apply()
        self.assertEqual(self.receipt()['update']['phase'],'rolling_back')
        self.assertEqual(self.receipt()['update']['rollback_failure'],reason)

    def test_unknown_mutation_does_not_trigger_blind_rollback(self):
        with patch.object(u,'replace_services',side_effect=u.Refusal('Docker operation unavailable')):
            with self.assertRaises(u.Refusal): self.apply()
        intent = self.receipt()['update']
        self.assertEqual((intent['phase'], intent['outcome'], intent['reason']),
                         ('submitted', 'indeterminate', 'cutover_mutation_unconfirmed'))
        self.assertEqual(self.environments,[])

    def test_completed_compose_start_failure_observes_then_rolls_back(self):
        original = self.engine.call
        failed = []
        def call(args, **kwargs):
            if args[0] == 'compose' and 'up' in args and not failed:
                failed.append(True)
                self.assertFalse(self.containers['pandbox']['State']['Running'])
                del self.containers['tool-worker']
                raise u.CommandFailure('Docker operation_failed: docker compose up (exit 1)')
            return original(args, **kwargs)
        with patch.object(self.engine, 'call', side_effect=call), patch.object(u, 'verify_running'):
            with self.assertRaisesRegex(u.Refusal, 'rolled_back.*compose up'): self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'rolled_back')
        self.assertEqual(self.containers['pandbox']['Image'], image(101))
        self.assertEqual(self.containers['tool-worker']['Image'], image(102))
        self.assertTrue(all(self.containers[name]['State']['Running'] for name in u.SERVICES))

    def test_completed_failure_fences_partial_generation_and_surviving_previous_id(self):
        for fault in (None, 'generation', 'previous_id'):
            with self.subTest(fault=fault):
                self.setUp()
                real_replace = u.replace_services

                def replace(engine, installation, settings, record):
                    generation = record.get('cutover_generation')
                    if not generation:
                        return real_replace(engine, installation, settings, record)
                    manager = self.containers['pandbox']
                    manager.update(Id='partly-created-manager', Image=record['images']['manager'])
                    manager['Config']['Labels'][u.CUTOVER_LABEL] = 'foreign' if fault == 'generation' else generation
                    if fault == 'previous_id':
                        self.containers['tool-worker']['Id'] = 'replacement-old-worker'
                    raise u.CommandFailure('compose start failed')

                with patch.object(u, 'replace_services', side_effect=replace), patch.object(u, 'verify_running'):
                    with self.assertRaisesRegex(u.Refusal, 'unconfirmed' if fault else 'rolled_back'):
                        self.apply()
                intent = self.receipt()['update']
                self.assertEqual(intent['outcome'], 'indeterminate' if fault else 'rollback_verified')
                self.assertEqual(len(self.environments), 0 if fault else 1)
                if not fault:
                    self.assertEqual(intent.get('candidate_containers'), {'pandbox': 'partly-created-manager'})

    def interrupt_partial_cutover(self):
        call = self.engine.call
        previous_worker_id = self.containers['tool-worker']['Id']

        def partial_up(args, **kwargs):
            if args[0] == 'compose' and 'up' in args:
                call([arg for arg in args if arg != 'tool-worker'], **kwargs)
                self.containers['pandbox']['Id'] = 'partial-manager'
                raise KeyboardInterrupt()
            return call(args, **kwargs)

        with patch.object(self.engine, 'call', side_effect=partial_up), self.assertRaises(KeyboardInterrupt):
            self.apply()
        self.assertEqual(self.containers['tool-worker']['Id'], previous_worker_id)

    def exercise_interrupted_partial_cutover_retry(self, *, after_stop):
        self.interrupt_partial_cutover()
        compose = u.compose
        first = self.receipt()['update']
        generation = first['candidate_generation']
        operation_id = u.operation_id(first)
        self.assertEqual(first['phase'], 'submitted')
        self.assertNotIn('candidate_containers', first)
        self.assertEqual(self.containers['pandbox']['Config']['Labels'][u.CUTOVER_LABEL], generation)
        self.assertTrue(self.containers['pandbox']['State']['Running'])

        def interrupt_before_compose(*_):
            self.assertEqual(self.receipt()['update']['phase'], 'submitted')
            raise KeyboardInterrupt()

        def interrupt_after_stop(engine, settings, record, args):
            result = compose(engine, settings, record, args)
            if args[0] == 'stop':
                self.assertEqual(self.receipt()['update']['phase'], 'submitted')
                raise KeyboardInterrupt()
            return result

        self.engine.calls.clear()
        interruption = (patch.object(u, 'compose', side_effect=interrupt_after_stop) if after_stop else
                        patch.object(u, 'replace_services', side_effect=interrupt_before_compose))
        with interruption, self.assertRaises(KeyboardInterrupt):
            self.apply()
        self.assertEqual([action for args in self.engine.calls if args[0] == 'compose'
                          for action in ('stop', 'up') if action in args], ['stop'] if after_stop else [])
        self.assertEqual(self.containers['pandbox']['Id'], 'partial-manager')
        self.assertEqual(self.containers['pandbox']['Config']['Labels'][u.CUTOVER_LABEL], generation)
        self.assertEqual(self.containers['pandbox']['State']['Running'], not after_stop)
        retried = self.receipt()['update']
        self.assertEqual(retried['previous_worker'], first['previous_worker'])
        self.assertEqual(u.operation_id(retried), operation_id)
        self.assertEqual(u.deploy_hold(self.state), operation_id)

        with patch.object(u, 'worker_heartbeat_ready', return_value=True):
            try:
                result = self.apply()
            except u.Refusal as error:
                self.assertEqual(self.receipt()['update'].get('outcome'), 'rollback_verified',
                                 f'{error.code}: {error}')
                self.assertEqual(self.receipt()['current']['source_sha'], 'b'*40)
            else:
                self.assertEqual(result, 'updated')
                self.assertEqual(self.receipt()['update']['phase'], 'committed')
                self.assertEqual(self.receipt()['current']['source_sha'], 'a'*40)
        final = self.receipt()['update']
        self.assertEqual(retried['candidate_generation'], generation)
        self.assertEqual(final['candidate_generation'], generation)
        self.assertEqual(final['previous_worker'], first['previous_worker'])
        self.assertEqual(u.operation_id(final), operation_id)
        self.assertIsNone(u.deploy_hold(self.state))

    def test_partial_cutover_survives_interruption_after_retry_submission(self):
        self.exercise_interrupted_partial_cutover_retry(after_stop=False)

    def test_partial_cutover_survives_interruption_after_retry_stop(self):
        self.exercise_interrupted_partial_cutover_retry(after_stop=True)

    def test_partial_cutover_retry_refuses_to_rebind_a_pinned_candidate_id(self):
        self.interrupt_partial_cutover()
        manager = self.containers['pandbox']
        manager['HostConfig']['PortBindings']['8080/tcp'] = []
        # The recovery can identify this exact Manager but has insufficient
        # time to roll it back. Its observation pins the ID in the receipt.
        deadline = self.engine.deadline
        self.engine.deadline = time.monotonic() + u.ROLLBACK_SECONDS - 1
        with self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'cutover_budget_exhausted')
        pinned = self.receipt()['update']
        self.assertEqual(pinned['candidate_containers'], {'pandbox': manager['Id']})

        self.engine.deadline = deadline
        manager['HostConfig']['PortBindings']['8080/tcp'] = u.expected_bindings(self.settings)
        replace = u.replace_services

        def replace_with_changed_id(*args):
            replace(*args)
            manager['Id'] = 'substituted-manager'

        with patch.object(u, 'replace_services', side_effect=replace_with_changed_id), \
             patch.object(u, 'worker_heartbeat_ready', return_value=True), self.assertRaises(u.Refusal) as caught:
            self.apply()
        self.assertEqual(caught.exception.code, 'candidate_identity_unproven')
        intent = self.receipt()['update']
        self.assertEqual((intent['phase'], intent['outcome']), ('submitted', 'indeterminate'))
        self.assertEqual(intent['candidate_generation'], pinned['candidate_generation'])
        self.assertEqual(intent['candidate_containers'], pinned['candidate_containers'])
        self.assertEqual(u.deploy_hold(self.state), u.operation_id(pinned))

    def exercise_partial_binding_drift(self, interrupted, missing_worker=False, fault=None):
        self.preview.stop()
        self.containers['tool-worker']['State'].update(Running=False, Status='exited')
        previous_worker_id = self.containers['tool-worker']['Id']
        real_replace = u.replace_services
        real_compose = u.compose
        candidate_attempts = []
        volume = 'test-v1_' + u.PROBE_VOLUME

        def compose(engine, settings, record, args):
            if args == ['config', '--format', 'json']:
                graph = self.probe_socket_graph() if record['images']['manager'] == image(1) else self.compose_graph(settings)
                return json.dumps(graph)
            return real_compose(engine, settings, record, args)

        def replace(engine, installation, settings, record):
            generation = record.get('cutover_generation')
            manager = self.containers['pandbox']
            if not generation:
                real_replace(engine, installation, settings, record)
                manager['HostConfig']['PortBindings']['8080/tcp'] = u.expected_bindings(settings)
                return
            candidate_attempts.append(generation)
            self.assertEqual(self.containers['tool-worker']['Id'], previous_worker_id)
            if fault != 'previous_manager':
                manager.update(Id='partly-created-manager', Image=record['images']['manager'])
                manager['Config']['Labels'][u.CUTOVER_LABEL] = 'foreign' if fault == 'generation' else generation
                manager['Config']['Env'].append(f'{PROBE_SOCKET_KEY}={PROBE_SOCKET_PATH}')
                manager['Mounts'].append(dict(Type='volume', Destination=u.PROBE_MOUNT, RW=True,
                                              Name='foreign-probe' if fault == 'ipc_mount' else volume))
            manager['HostConfig']['PortBindings']['8080/tcp'] = []
            if fault == 'key_mount':
                key = next(item for item in manager['Mounts'] if item['Destination'] == '/run/secrets/pandbox_encryption_key')
                key['RW'] = True
            if missing_worker:
                del self.containers['tool-worker']
            if interrupted:
                raise KeyboardInterrupt()
            raise u.CommandFailure('compose start failed')

        with patch.object(u, 'replace_services', side_effect=replace), \
             patch.object(u, 'compose', side_effect=compose), patch.object(u, 'worker_heartbeat_ready') as heartbeat:
            if interrupted:
                with self.assertRaises(KeyboardInterrupt):
                    self.apply()
                intent = self.receipt()['update']
                self.assertEqual(intent['phase'], 'submitted')
                self.assertNotIn('candidate_containers', intent)
                self.assertNotIn('failure_reason', intent)
            expected = 'rolled_back: candidate Manager port bindings changed' if not fault else 'unconfirmed|drifted|cannot prove'
            with self.assertRaisesRegex(u.Refusal, expected):
                self.apply()
        heartbeat.assert_not_called()
        self.assertEqual(len(candidate_attempts), 1)
        receipt = self.receipt()
        intent = receipt['update']
        if fault:
            self.assertEqual((intent['phase'], intent['outcome']), ('submitted', 'indeterminate'))
            self.assertEqual(intent['reason'], 'candidate_identity_unproven' if fault == 'generation' else 'cutover_runtime_unproven')
            self.assertEqual(u.deploy_hold(self.state), u.operation_id(intent))
            self.assertEqual(self.environments, [])
        else:
            self.assertEqual((intent['outcome'], intent['failure_reason']), ('rollback_verified', 'candidate_binding_drift'))
            self.assertEqual(intent['candidate_containers'], {'pandbox': 'partly-created-manager'})
            self.assertEqual(self.containers['pandbox']['Image'], image(101))
            self.assertEqual(self.containers['tool-worker']['State']['Status'], 'created')
            self.assertIsNone(u.deploy_hold(self.state))
        self.assertEqual(receipt['current']['source_sha'], 'b' * 40)

    def test_completed_partial_up_binding_drift_rolls_back(self):
        self.preview.stop()
        for missing_worker in (False, True):
            with self.subTest(missing_worker=missing_worker):
                self.setUp()
                self.exercise_partial_binding_drift(interrupted=False, missing_worker=missing_worker)

    def test_interrupted_partial_up_binding_drift_rolls_back(self):
        self.preview.stop()
        for missing_worker in (False, True):
            with self.subTest(missing_worker=missing_worker):
                self.setUp()
                self.exercise_partial_binding_drift(interrupted=True, missing_worker=missing_worker)

    def test_partial_binding_exception_still_refuses_other_drift(self):
        self.preview.stop()
        for fault in ('previous_manager', 'generation', 'key_mount', 'ipc_mount'):
            with self.subTest(fault=fault):
                self.setUp()
                self.exercise_partial_binding_drift(interrupted=True, fault=fault)

    def test_failed_start_with_unobservable_engine_or_foreign_resources_never_rolls_back(self):
        for failure in ('unknown_engine', 'foreign_service', 'missing_infrastructure', 'unexpected_image'):
            with self.subTest(failure=failure):
                self.setUp()
                def replace(*_):
                    if failure == 'unknown_engine':
                        self.engine.identity = Mock(side_effect=u.Refusal('Engine unavailable'))
                    elif failure == 'foreign_service':
                        self.containers['pandbox']['Config']['Labels']['io.pandbox.install.attempt'] = 'foreign'
                    elif failure == 'missing_infrastructure':
                        del self.containers['mongo']
                    else:
                        self.containers['pandbox']['Image'] = image(999)
                    raise u.CommandFailure('compose start failed')
                with patch.object(u, 'replace_services', side_effect=replace) as mutation:
                    with self.assertRaises(u.Refusal): self.apply()
                    self.assertEqual(mutation.call_count, 1)
                self.assertEqual(self.receipt()['update']['phase'], 'submitted')

    def test_missing_applications_recover_only_the_original_pending_release(self):
        for missing in (('pandbox',), ('tool-worker',), u.SERVICES):
            with self.subTest(missing=missing):
                self.setUp()
                with patch.object(u, 'replace_services', side_effect=KeyboardInterrupt):
                    with self.assertRaises(KeyboardInterrupt): self.apply()
                original_started = self.receipt()['update']['started_at']
                for service in missing: del self.containers[service]
                with patch.dict(os.environ, CI_JOB_ID='new-retry-job'), patch.object(u, 'verify_running'):
                    self.assertEqual(self.apply(), 'updated')
                self.assertEqual(self.receipt()['update']['started_at'], original_started)
                self.assertEqual(self.receipt()['update']['phase'], 'committed')
                self.assertEqual(self.containers['pandbox']['Image'], image(1))
                self.assertEqual(self.containers['tool-worker']['Image'], image(2))

    def test_missing_application_without_pending_operation_is_not_adopted(self):
        del self.containers['pandbox']
        with self.assertRaisesRegex(u.Refusal, 'resources are missing'): self.apply()
        self.assertFalse((self.state/'deployment.json').exists())
        self.assertEqual(self.environments, [])

    def test_recovery_compose_checks_saved_graph_and_infrastructure_when_both_apps_are_absent(self):
        graph = dict(services={}, networks={'application':{'name':'test-v1_application'}},
                     secrets={'pandbox_encryption_key':{'file':str(self.state/'key')}})
        for service in u.SERVICES:
            graph['services'][service] = dict(environment=u.environment(self.containers[service]), networks=['application'], labels={})
        graph['services']['pandbox']['ports'] = [dict(published='12345',host_ip='127.0.0.1',target=8080)]
        graph['services']['tool-worker']['volumes'] = [dict(target=target, source=saved['Source'],type=saved['Type'],read_only=not saved['RW']) for target,saved in self.settings['baseline']['worker_mounts'].items()]
        for service in u.SERVICES: del self.containers[service]
        self.preview.stop()
        with patch.object(u,'compose',return_value=json.dumps(graph)):
            u.verify_compose(self.engine,self.installation,self.settings,{},recovery=True,previous={'root':'saved'})
        changed = copy.deepcopy(graph)
        changed['services']['pandbox']['environment']['PANDBOX_MONGO_URI'] = 'mongodb://foreign'
        with patch.object(u,'compose',side_effect=[json.dumps(changed),json.dumps(graph)]):
            with self.assertRaisesRegex(u.Refusal,'configuration drift'):
                u.verify_compose(self.engine,self.installation,self.settings,{},recovery=True,previous={'root':'saved'})

    def test_missing_application_recovery_still_rejects_key_settings_and_infrastructure_drift(self):
        for drift in ('key', 'settings', 'infrastructure', 'different_release'):
            with self.subTest(drift=drift):
                self.setUp()
                with patch.object(u, 'replace_services', side_effect=KeyboardInterrupt):
                    with self.assertRaises(KeyboardInterrupt): self.apply()
                del self.containers['pandbox']
                if drift == 'key': (self.state/'key').chmod(0o400)
                elif drift == 'settings':
                    settings = copy.deepcopy(self.settings); settings['engine'] = 'foreign'
                    release.atomic_json(self.state/'settings.json', settings)
                elif drift == 'infrastructure': self.containers['mongo']['Id'] = 'replaced-mongo'
                else:
                    self.value['source_sha'] = 'c'*40; self.write_bundle()
                before = self.receipt()
                with self.assertRaises((u.Refusal, ValueError)): self.apply()
                if drift in ('key', 'infrastructure'):
                    before['update'].update(outcome='indeterminate', reason='cutover_runtime_unproven')
                self.assertEqual(self.receipt(), before)
                self.assertEqual(self.environments, [])

    def test_compose_timeout_after_stop_retains_intent_without_blind_rollback(self):
        original = self.engine.call
        def call(args, **kwargs):
            if args[0] == 'compose' and 'up' in args:
                raise u.Refusal('Docker operation unavailable: docker compose up')
            return original(args, **kwargs)
        with patch.object(self.engine, 'call', side_effect=call):
            with self.assertRaisesRegex(u.Refusal, 'operation unavailable'): self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'submitted')
        self.assertEqual(self.environments, [])

    def test_interrupted_rollback_resumes_rollback_without_reapplying_candidate(self):
        original=u.replace_services
        calls=[]
        def replace(engine,installation,settings,desired):
            calls.append(desired['source_sha'])
            if len(calls)==2:raise KeyboardInterrupt()
            original(engine,installation,settings,desired)
        with patch.object(u,'replace_services',side_effect=replace),patch.object(u,'verify_running',side_effect=u.CandidateFailure('failed')):
            with self.assertRaises(KeyboardInterrupt):self.apply()
        self.assertEqual(self.receipt()['update']['phase'],'rolling_back')
        with patch.object(u,'replace_services',wraps=original) as replace,patch.object(u,'verify_running'):
            with self.assertRaisesRegex(u.Refusal,'interrupted rollback recovered'):self.apply()
            self.assertEqual(replace.call_count,1)
            self.assertEqual(replace.call_args.args[3]['source_sha'],'b'*40)
        self.assertEqual(self.receipt()['update']['phase'],'rolled_back')
        self.assertEqual(self.containers['pandbox']['Image'],image(101))

    def test_interrupted_rollback_uses_verified_local_images_without_candidate_pulls(self):
        original = u.replace_services
        calls = []
        def replace(engine, installation, settings, desired):
            calls.append(desired['source_sha'])
            if len(calls) == 2: raise KeyboardInterrupt()
            original(engine, installation, settings, desired)
        with patch.object(u, 'replace_services', side_effect=replace), patch.object(u, 'verify_running', side_effect=u.CandidateFailure('failed')):
            with self.assertRaises(KeyboardInterrupt): self.apply()
        del self.containers['pandbox']
        self.engine.calls.clear()
        with patch.object(u, 'release_images', side_effect=AssertionError('registry must not be used')), patch.object(u, 'verify_running'):
            with self.assertRaisesRegex(u.Refusal, 'interrupted rollback recovered'): self.apply()
        self.assertFalse(any(call[0] == 'pull' for call in self.engine.calls))
        self.assertEqual(self.receipt()['update']['phase'], 'rolled_back')
        self.assertEqual(self.containers['pandbox']['Image'], image(101))

    def test_interrupted_update_rejoins_on_another_job(self):
        with patch.object(u,'replace_services',side_effect=KeyboardInterrupt):
            with self.assertRaises(KeyboardInterrupt): self.apply()
        with patch.dict(os.environ,{'CI_JOB_ID':'another-job'}),patch.object(u,'verify_running') as verify:
            self.assertEqual(self.apply(),'updated')
        verify.assert_called_once()
        self.assertEqual(self.receipt()['update']['phase'],'committed')
        self.assertEqual(self.receipt()['rollback']['source_sha'],'b'*40)
        self.assertEqual(self.containers['pandbox']['Image'],image(1))

    def run_update_cli(self, *extra):
        report = self.state/'v1-deployment.json'
        output, errors = io.StringIO(), io.StringIO()
        args = ['prepared-update.py', '--update', '--state-dir', str(self.state),
                '--component-manifest', str(self.root/'installer.env'), '--expected-project', '1',
                '--expected-pipeline', '2', '--expected-sha', 'a'*40, '--diagnostics', str(report), *extra]
        status = 0
        with patch.object(sys, 'argv', args), patch.object(u, 'REPORT', None), \
             patch.object(u, 'stored_engine', return_value=self.engine), \
             patch.object(u, 'operation_locks', return_value=contextlib.nullcontext()), \
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            try:
                u.cli()
            except SystemExit as error:
                status = error.code
        message = json.loads(output.getvalue() or errors.getvalue())
        return status, message, json.loads(report.read_text())['events'][-1]

    def test_newer_confirmed_pipeline_blocks_old_button(self):
        self.write_bundle(pipeline=3)
        with patch.object(u, 'verify_running'):
            self.assertEqual(u.update(self.state, self.engine, self.root, '1', '3', 'a'*40), 'updated')
        before = (self.state/'deployment.json').read_bytes()
        self.assertEqual(self.receipt()['current']['pipeline_id'], 3)
        self.write_bundle()
        status, message, event = self.run_update_cli('--skip-outdated')
        self.assertEqual((status, message), (11, {'status': 'skipped', 'reason': 'outdated_pipeline'}))
        self.assertEqual((event['outcome'], event['reason']), ('skipped', 'outdated_pipeline'))
        status, message, _ = self.run_update_cli()
        self.assertEqual((status, message['reason']), (1, 'outdated_pipeline'))
        self.assertEqual((self.state/'deployment.json').read_bytes(), before)

    def test_automatic_deploy_still_fails_for_genuine_refusals(self):
        with patch.object(u, 'verify', side_effect=u.Refusal('manifest verification failed')):
            status, message, event = self.run_update_cli('--skip-outdated')
        self.assertEqual((status, message['status'], event['outcome']), (1, 'failed', 'failed'))

    def test_completed_intent_does_not_block_next_candidate(self):
        with patch.object(u,'verify_running'): self.apply()
        receipt=self.receipt();receipt['update']['desired']['manifest_sha256']='different'
        release.atomic_json(self.state/'deployment.json',receipt)
        with patch.object(u,'verify_running'): self.assertEqual(self.apply(),'already_current')

    def test_foreign_or_mutable_release_refused_before_mutation(self):
        for field,bad in [('manager','registry.invalid/manager:latest'),('source_sha','not-a-sha'),('platform','linux/amd64'),('assets_digest','0'*64)]:
            previous=self.value[field];self.value[field]=bad;self.write_bundle()
            with self.assertRaises(ValueError): self.apply()
            self.value[field]=previous
        self.assertFalse(any('stop' in call for call in self.engine.calls))

    def test_asset_corruption_and_foreign_pipeline(self):
        with self.assertRaisesRegex(ValueError,'foreign pipeline'): u.update(self.state,self.engine,self.root,'1','9','a'*40)
        (self.root/'deploy/compose.yaml').write_text('corrupted')
        with self.assertRaises(ValueError): self.apply()

    def test_packaged_archive_is_the_complete_canonical_runtime_closure(self):
        output=Path(self.temporary.name)/'release.tar.gz'
        release.package(self.root, self.root/'installer.env', output, release.ReleaseProducer(project=1, pipeline=2, job=3))
        extracted=Path(self.temporary.name)/'extracted';extracted.mkdir()
        with tarfile.open(output) as archive:
            self.assertTrue(all(not item.issym() and not item.islnk() and not Path(item.name).is_absolute() and '..' not in Path(item.name).parts for item in archive.getmembers()))
            archive.extractall(extracted)
        values,envelope=release.verify(extracted/'release', expected=release.ReleaseExpectation(project=1, pipeline=2, sha='a'*40, platform='linux/arm64'))
        self.assertEqual(values,self.value)
        self.assertEqual(envelope['job_id'],3)
        self.assertEqual(release.assets(extracted/'release')[1],release.assets(self.root)[1])
        self.assertFalse((extracted/'release/.git').exists())
        self.assertFalse((extracted/'release/internal').exists())

    def test_configuration_or_key_drift_refused(self):
        (self.state/'key').chmod(0o400)
        with self.assertRaisesRegex(u.Refusal,'drifted'): self.apply()
        self.assertFalse(any('stop' in call for call in self.engine.calls))

    def test_missing_worker_mount_is_refused_before_any_service_stop(self):
        Path(self.settings['compose']['PANDBOX_WORKER_DOCKER_CONFIG_DIR']).rmdir()
        with self.assertRaisesRegex(u.Refusal,'worker mount source is unavailable'):self.apply()
        self.assertFalse(any('stop' in call for call in self.engine.calls))

    def test_foreign_resource_refused(self):
        self.containers['mongo']['Config']['Labels']['io.pandbox.install.attempt']='foreign'
        with self.assertRaisesRegex(u.Refusal,'foreign resource'): self.apply()

    def test_manifest_duplicate_or_unknown_field(self):
        for line in ('manager=duplicate\n','unknown=field\n'):
            with (self.root/'installer.env').open('a') as stream:stream.write(line)
            with self.assertRaises(ValueError):release.verify(self.root)
            self.write_bundle()

    def test_worker_health_requires_heartbeat_after_this_container_started(self):
        worker=dict(Id='worker',State=dict(StartedAt='1970-01-01T00:01:40.500000Z'))
        engine=Mock()
        for raw,ready in [('100\n105\n',False),('101\n105\n',True),('101\n132\n',False),('200\n105\n',False),('malformed',False)]:
            with self.subTest(raw=raw):
                engine.call.return_value=raw
                self.assertEqual(u.worker_heartbeat_ready(engine,worker),ready)

    def test_fresh_initializing_heartbeat_is_pending_instead_of_missing(self):
        worker = dict(Id='worker', State=dict(StartedAt='1970-01-01T00:01:40.500000Z'))
        engine = Mock()
        engine.call.return_value = 'initializing 101\n105\n'
        self.assertIsNone(u.worker_heartbeat_ready(engine, worker))
        for raw in ('initializing 100\n105\n', 'initializing 101\n132\n', 'initializing invalid\n105\n'):
            with self.subTest(raw=raw):
                engine.call.return_value = raw
                self.assertIs(u.worker_heartbeat_ready(engine, worker), False)

    def test_docker_nanoseconds_work_with_the_native_older_python_parser(self):
        original=u.datetime.datetime
        class OlderDatetime(original):
            @classmethod
            def fromisoformat(cls,value):
                if re.search(r'\.\d{7}',value):raise ValueError('legacy parser rejects nanosecond precision')
                return original.fromisoformat(value)
        worker=dict(Id='worker',State=dict(StartedAt='1970-01-01T00:01:40.500000123Z'))
        engine=Mock()
        with patch.object(u.datetime,'datetime',OlderDatetime):
            engine.call.return_value='101\n105\n'
            self.assertTrue(u.worker_heartbeat_ready(engine,worker))
            engine.call.return_value='100\n105\n'
            self.assertFalse(u.worker_heartbeat_ready(engine,worker))

    def test_update_selects_the_retained_context_instead_of_an_ambient_alias(self):
        with patch.dict(os.environ,DOCKER_CONTEXT='another-context'),patch.object(u,'Engine') as factory:
            u.stored_engine(self.state)
            factory.assert_called_once_with(context='default')



class IncompatibleRollback(unittest.TestCase):
    """A candidate carried the stored data over to a format the previous
    release refuses: rollback cannot restore service, the operator confirms
    it, and only another candidate is installed."""
    setUp = UpdateTests.setUp
    write_bundle = UpdateTests.write_bundle
    receipt = UpdateTests.receipt

    # The line the previous release (6555f780) writes when its schema
    # preflight refuses the marker: produced by that tree's own logger with
    # the wrapping of its run.go (Initialize, then the deferred Join).
    REFUSAL = (Path(__file__).parent/'testdata'/'previous-manager-incompatible-storage.jsonl').read_text()

    def test_storage_refusal_accepts_current_packed_cause_and_previous_logs(self):
        manager = {'Id': 'previous-manager'}
        entry = {'reason_code': 'manager_run_failed'}
        self.manager_logs = self.REFUSAL
        self.assertTrue(u.refused_storage(self.engine, manager))
        for value in ('{"causes":[{"error_type":"*mongodb.IncompatibleStorageError"}]}',
                      '{"causes":[null,{"error_type":"*mongo.CommandError"}]}', 'broken'):
            with self.subTest(value=value):
                self.manager_logs = json.dumps(dict(entry, cause_chain=value))
                self.assertEqual(u.refused_storage(self.engine, manager), 'IncompatibleStorageError' in value)

    def apply(self, pipeline='2', sha='a'*40):
        return u.update(self.state, self.engine, self.root, '1', pipeline, sha)

    def mark(self, age=0):
        at = datetime.datetime.fromtimestamp(time.time() - age, datetime.timezone.utc)
        self.marker = {'_id': 'storage_marker', 'kind': 'storage_marker', 'created_at': {'$date': at.strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3] + 'Z'}}

    def another_candidate(self, sha='c'*40, first=11):
        # A corrected release: its own images, source and pipeline.
        for index, component in enumerate(release.COMPONENTS):
            ref = 'registry.invalid/v1-release/' + component.replace('_', '-') + '@' + image(first+index)
            self.value[component] = ref
            item = dict(Id=image(first+index), Os='linux', Architecture='arm64', RepoDigests=[ref],
                        Config=dict(User='65532:65532' if component == 'manager' else '', Labels={'org.opencontainers.image.revision': sha}))
            self.images[ref] = self.images[item['Id']] = item
        self.images[self.value['sandbox_base']]['Config']['Labels']['io.pandbox.dependencies.base'] = self.value['sandbox_prerequisites']
        self.value['source_sha'] = sha
        self.write_bundle()
        provenance = json.loads((self.root/'release.json').read_text())
        provenance['pipeline_id'] = int(self.value['source_sha'] != 'a'*40) + 2
        (self.root/'release.json').write_text(json.dumps(provenance))
        return str(provenance['pipeline_id'])

    def refusing_previous(self, engine, installation, settings, release_record, phase='candidate', intent=None, **_):
        # The candidate fails after the transfer; the previous release, run
        # again, refuses the marker at its preflight and restarts in a loop.
        if release_record['source_sha'] == 'b'*40:
            self.containers['pandbox']['State'].update(Restarting=True, Health=dict(Status='unhealthy'))
            self.manager_logs = self.REFUSAL
            raise u.CandidateFailure('rollback readiness verification failed at service_health_and_image_identity')
        self.mark()
        raise u.CandidateFailure('candidate readiness verification failed at manager_healthcheck')

    def failed_transfer(self):
        with patch.object(u, 'verify_running', side_effect=self.refusing_previous):
            with self.assertRaisesRegex(u.Refusal, 'recovery required.*--abandon-rollback'):
                self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'rolling_back')

    def test_full_path_to_another_release(self):
        self.failed_transfer()
        # The automatic repeat does not start the refusing release again.
        with patch.object(u, 'replace_services', side_effect=AssertionError('the previous release must not be restarted')):
            with self.assertRaisesRegex(u.Refusal, '--abandon-rollback'):
                self.apply()
        self.assertEqual(self.receipt()['update']['phase'], 'rolling_back')
        self.assertEqual(u.abandon_rollback(self.state, self.engine), u.ABANDONED)
        abandoned = self.receipt()
        self.assertEqual(abandoned['update']['phase'], u.ABANDONED)
        self.assertEqual(abandoned['update']['incompatible_previous']['previous_manager'], 'pandbox')
        # A repeat after a lost answer changes nothing.
        before = (self.state/'deployment.json').read_bytes()
        self.assertEqual(u.abandon_rollback(self.state, self.engine), u.ABANDONED)
        self.assertEqual((self.state/'deployment.json').read_bytes(), before)
        # The rejected candidate stays rejected.
        with self.assertRaisesRegex(u.Refusal, 'remains rejected'):
            self.apply()
        # Another one is installed with no running Manager to ask.
        pipeline = self.another_candidate()
        self.engine.calls.clear()
        with patch.object(u, 'verify_running'):
            self.assertEqual(self.apply(pipeline, 'c'*40), 'updated')
        self.assertFalse(any('bootstrap-status' in call for call in self.engine.calls))
        receipt = self.receipt()
        self.assertEqual(receipt['update']['phase'], 'committed')
        self.assertEqual(receipt['current']['source_sha'], 'c'*40)
        self.assertIsNone(receipt['rollback'])
        self.assertEqual(receipt['history'][-1]['phase'], u.ABANDONED)
        self.assertEqual(self.containers['pandbox']['Image'], image(11))
        # Back to the ordinary path.
        pipeline = self.another_candidate('d'*40, 21)
        with patch.object(u, 'verify_running'):
            self.assertEqual(self.apply('3', 'd'*40), 'updated')
        self.assertEqual(self.receipt()['rollback']['source_sha'], 'c'*40)

    def test_previous_release_is_never_reinstalled(self):
        self.failed_transfer()
        u.abandon_rollback(self.state, self.engine)
        pipeline = self.another_candidate('b'*40, 31)
        with self.assertRaisesRegex(u.Refusal, 'previous release refuses the stored data'):
            self.apply(pipeline, 'b'*40)
        self.assertEqual(self.receipt()['update']['phase'], u.ABANDONED)

    def test_rollback_is_not_abandoned_without_the_refusal(self):
        cases = dict(
            no_marker=lambda: setattr(self, 'marker', None),
            marker_before_the_attempt=lambda: self.mark(age=3600),
            other_failure=lambda: setattr(self, 'manager_logs', self.REFUSAL.replace('*mongodb.IncompatibleStorageError', '*mongo.CommandError')),
            other_stage=lambda: setattr(self, 'manager_logs', self.REFUSAL.replace('manager_run_failed', 'healthcheck_failed')),
            previous_healthy=lambda: self.containers['pandbox']['State'].update(Restarting=False, Health=dict(Status='healthy')),
            previous_absent=lambda: self.containers.pop('pandbox'),
            candidate_manager_refused=lambda: self.containers['pandbox'].update(Image=image(1)),
            foreign_image=lambda: self.containers['tool-worker'].update(Image=image(99)))
        for name, change in cases.items():
            with self.subTest(name):
                self.setUp()
                with patch.object(u, 'verify_running', side_effect=self.refusing_previous):
                    with self.assertRaisesRegex(u.Refusal, 'recovery required') as raised:
                        self.apply()
                change()
                before = (self.state/'deployment.json').read_bytes()
                expected = 'unexpected service identity' if name == 'foreign_image' else 'did not refuse the stored data of this update'
                with self.assertRaisesRegex(u.Refusal, expected):
                    u.abandon_rollback(self.state, self.engine)
                self.assertEqual((self.state/'deployment.json').read_bytes(), before)

    def test_abandon_rollback_from_the_command_line(self):
        self.failed_transfer()
        # install.sh hands the action to the updater, which refuses a relative state directory.
        script = Path(__file__).with_name('install.sh')
        refused = subprocess.run(['bash', str(script), '--abandon-rollback', '--state-dir', 'relative', '--output', 'json'],
                                 capture_output=True, text=True, env={'PATH': os.environ['PATH']})
        self.assertEqual(refused.returncode, 1)
        self.assertEqual(json.loads(refused.stderr)['reason'], 'prepared_update_refused')  # parsed, then refused
        self.assertEqual(self.receipt()['update']['phase'], 'rolling_back')
        out = io.StringIO()
        with patch.object(sys, 'argv', ['prepared-update.py', '--abandon-rollback', '--state-dir', str(self.state), '--output', 'json']), \
                patch.object(u, 'stored_engine', return_value=self.engine), \
                patch.object(u, 'deployment_lease', return_value=contextlib.nullcontext((None, None))), \
                contextlib.redirect_stdout(out):
            u.main()
        self.assertEqual(json.loads(out.getvalue()), dict(status=u.ABANDONED, state_dir=str(self.state.resolve())))
        self.assertEqual(self.receipt()['update']['phase'], u.ABANDONED)

    def test_only_an_unverified_rollback_is_abandoned(self):
        with self.assertRaisesRegex(u.Refusal, 'no prepared update'):
            u.abandon_rollback(self.state, self.engine)
        with patch.object(u, 'verify_running'):
            self.apply()
        with self.assertRaisesRegex(u.Refusal, 'only an unverified rollback'):
            u.abandon_rollback(self.state, self.engine)

    def test_interrupted_replacement_with_a_mix_is_finished_by_its_repeat(self):
        self.failed_transfer()
        u.abandon_rollback(self.state, self.engine)
        # The rollback's replacement had left the rejected candidate's worker.
        self.containers['tool-worker'].update(Image=image(2))
        pipeline = self.another_candidate()
        original = u.replace_services
        def interrupted(engine, installation, settings, record):
            # Only the new Manager came up.
            self.containers['pandbox'].update(Id='corrected-manager', Image=record['images']['manager'])
            self.containers['pandbox']['Config']['Labels'][u.CUTOVER_LABEL] = record['cutover_generation']
            raise KeyboardInterrupt()
        with patch.object(u, 'replace_services', side_effect=interrupted):
            with self.assertRaises(KeyboardInterrupt):
                self.apply(pipeline, 'c'*40)
        intent = self.receipt()['update']
        self.assertEqual(intent['phase'], 'submitted')
        self.assertTrue(intent['incompatible_previous'])
        self.assertEqual([record['source_sha'] for record in intent['rejected']], ['a'*40])
        # The intent is kept for its own release only.
        self.another_candidate('d'*40, 21)
        with self.assertRaisesRegex(u.Refusal, 'reconciled with its original release'):
            self.apply('3', 'd'*40)
        self.another_candidate()
        with patch.object(u, 'replace_services', wraps=original), patch.object(u, 'verify_running') as verify:
            self.assertEqual(self.apply(pipeline, 'c'*40), 'updated')
        verify.assert_called_once()
        self.assertEqual(self.receipt()['update']['phase'], 'committed')
        self.assertEqual(self.containers['tool-worker']['Image'], image(12))

    def test_failed_corrected_candidate_is_rejected_without_restarting_the_previous(self):
        self.failed_transfer()
        u.abandon_rollback(self.state, self.engine)
        pipeline = self.another_candidate()
        original = u.replace_services
        replaced = []
        def replace(engine, installation, settings, record):
            replaced.append(record['source_sha'])
            original(engine, installation, settings, record)
        with patch.object(u, 'replace_services', side_effect=replace), patch.object(u, 'verify_running', side_effect=u.CandidateFailure('corrected candidate failed')):
            with self.assertRaisesRegex(u.Refusal, 'rejected: corrected candidate failed.*not restarted'):
                self.apply(pipeline, 'c'*40)
        self.assertEqual(replaced, ['c'*40])
        intent = self.receipt()['update']
        self.assertEqual(intent['phase'], u.ABANDONED)
        self.assertEqual([record['source_sha'] for record in intent['rejected']], [])
        with self.assertRaisesRegex(u.Refusal, 'remains rejected'):
            self.apply(pipeline, 'c'*40)
        # The first candidate, no longer run by any container, stays rejected.
        self.another_candidate('a'*40, 1)
        with self.assertRaisesRegex(u.Refusal, 'remains rejected'):
            self.apply()
        self.assertEqual(self.receipt()['update']['phase'], u.ABANDONED)
        pipeline = self.another_candidate('d'*40, 21)
        with patch.object(u, 'verify_running'):
            self.assertEqual(self.apply('3', 'd'*40), 'updated')
        self.assertEqual(self.receipt()['history'][-1]['desired']['source_sha'], 'c'*40)

    def test_abandoned_state_refuses_foreign_containers(self):
        self.failed_transfer()
        u.abandon_rollback(self.state, self.engine)
        pipeline = self.another_candidate()
        self.containers['pandbox']['Image'] = image(99)
        with self.assertRaisesRegex(u.Refusal, 'unexpected service identity'):
            self.apply(pipeline, 'c'*40)
        self.assertEqual(self.receipt()['update']['phase'], u.ABANDONED)

if __name__=='__main__':unittest.main()
