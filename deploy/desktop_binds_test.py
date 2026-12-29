import copy
import json
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import Mock, patch

import desktop_binds
import desktop_cpu
from desktop_binds import (CONTEXT_HOST_FORMAT, DESKTOP_SOCKET_ALIAS, DOCKER_SOCKET, Refusal,
                           SocketAliasProof, local_desktop, normalize_worker_binds, worker_socket_command)


class MacCPUObservation(unittest.TestCase):
    def setUp(self):
        desktop_cpu.mac_physical_cpus.cache_clear()
        self.addCleanup(desktop_cpu.mac_physical_cpus.cache_clear)

    @patch('desktop_cpu.subprocess.check_output')
    def test_read_once_on_the_host(self, read):
        with patch('desktop_cpu.sys.platform', 'darwin'):
            read.return_value = '8\n'
            self.assertEqual(desktop_cpu.mac_physical_cpus(), '8')
            self.assertEqual(desktop_cpu.mac_physical_cpus(), '8')
            read.assert_called_once_with(['/usr/sbin/sysctl', '-n', 'hw.physicalcpu'], timeout=3, text=True)

    @patch('desktop_cpu.subprocess.check_output')
    def test_invalid_or_missing_reading(self, read):
        with patch('desktop_cpu.sys.platform', 'darwin'):
            for value in ('0', '-1', '8\n9', '', 'not known'):
                read.return_value = value
                with self.assertRaises(Refusal):
                    desktop_cpu.mac_physical_cpus()
            read.side_effect = OSError()
            with self.assertRaises(Refusal):
                desktop_cpu.mac_physical_cpus()
        with patch('desktop_cpu.sys.platform', 'linux'):
            self.assertEqual(desktop_cpu.mac_physical_cpus(), '')


class DesktopBindsTest(unittest.TestCase):
    def setUp(self):
        self.installation = dict(docker_context='desktop-linux', engine_id='confirmed-engine', platform='linux/arm64')
        self.engine = Mock(context='desktop-linux')
        self.engine.call.return_value = '"confirmed-engine"'
        self.saved = {
            '/worker': dict(Source='/canonical/worker', Destination='/worker', Type='bind', RW=False),
            DOCKER_SOCKET: dict(Source=DOCKER_SOCKET, Destination=DOCKER_SOCKET, Type='bind', RW=True),
        }
        mounts = [dict(self.saved['/worker'], Source='/host_mnt/canonical/worker'),
                  dict(self.saved[DOCKER_SOCKET], Source=DESKTOP_SOCKET_ALIAS)]
        self.worker = dict(Id='worker', Mounts=mounts, HostConfig={'Binds': [
            '/host_mnt/canonical/worker:/worker:ro', DESKTOP_SOCKET_ALIAS + ':' + DOCKER_SOCKET + ':rw',
        ]})
        graph = dict(services={'tool-worker': {'volumes': [dict(
            source=mount['Source'], target=target, type='bind', read_only=not mount['RW'])
            for target, mount in self.saved.items()]}})
        self.rendered = (graph, copy.deepcopy(graph))

    def normalize(self):
        return normalize_worker_binds(self.worker, self.saved, lambda: self.rendered,
                                      lambda: desktop_binds.local_desktop(self.engine, self.installation))

    def test_exact_literal_sources_do_not_require_Desktop_or_Docker_observations(self):
        self.worker['Mounts'] = list(self.saved.values())
        self.assertIs(self.normalize(), self.worker)
        self.engine.call.assert_not_called()

    def test_translations_require_both_forms_and_keep_real_observation_intact(self):
        before = copy.deepcopy(self.worker)
        with patch('desktop_binds.local_desktop', return_value=True):
            self.assertEqual(self.normalize()['Mounts'], list(self.saved.values()))
        self.assertEqual(self.worker, before)
        self.engine.call.assert_not_called()

    def test_requires_local_desktop_and_socket_engine(self):
        with patch('desktop_binds.local_desktop', return_value=False), self.assertRaises(Refusal):
            self.normalize()
        self.engine.call.assert_not_called()
        self.engine.call.return_value = '"foreign-engine"'
        self.worker['State'] = {'Running': True}
        with self.assertRaises(Refusal):
            SocketAliasProof().verify(self.engine, self.installation, self.worker, {}, None, fresh=True)

    def test_rejects_malformed_paths_ambiguous_requests_and_render_drift(self):
        def suffix():
            self.worker['Mounts'][1]['Source'] = DESKTOP_SOCKET_ALIAS + '.other'
            self.worker['HostConfig']['Binds'][1] = DESKTOP_SOCKET_ALIAS + '.other:' + DOCKER_SOCKET

        def dot_segments():
            self.saved['/worker']['Source'] = '/canonical/../worker'

        def duplicate():
            self.worker['HostConfig']['Mounts'] = [
                dict(Type='bind', Source='/host_mnt/canonical/worker', Target='/worker', ReadOnly=True)]

        def wrong_rw():
            self.worker['HostConfig']['Binds'][0] = '/host_mnt/canonical/worker:/worker:rw'

        def wrong_live_type():
            self.worker['Mounts'][0]['Type'] = 'volume'

        def duplicate_render():
            self.rendered[1]['services']['tool-worker']['volumes'].append(
                copy.deepcopy(self.rendered[1]['services']['tool-worker']['volumes'][0]))

        for modify in (suffix, dot_segments, duplicate, wrong_rw, wrong_live_type, duplicate_render):
            with self.subTest(modify=modify.__name__):
                self.setUp()
                modify()
                with patch('desktop_binds.local_desktop', return_value=True), self.assertRaises(Refusal):
                    self.normalize()
                self.engine.call.assert_not_called()

    def test_desktop_proof_checks_local_socket_context_and_engine(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            path = home / '.docker/run/docker.sock'
            path.parent.mkdir(parents=True)
            with socket.socket(socket.AF_UNIX) as host_socket:
                host_socket.bind(str(path))
                endpoint = json.dumps('unix://' + str(path))
                info = json.dumps(dict(OperatingSystem='Docker Desktop', OSType='linux', ID='confirmed-engine'))
                self.engine.identity.return_value = ('confirmed-engine', 'linux/arm64')
                self.engine.call.side_effect = [endpoint, info, '"ssh://foreign.example"']
                with patch('desktop_binds.sys.platform', 'darwin'), patch('desktop_binds.Path.home', return_value=home):
                    self.assertTrue(local_desktop(self.engine, self.installation))
                    self.assertFalse(local_desktop(self.engine, self.installation))
                self.engine.call.assert_any_call(
                    ['context', 'inspect', '--format', CONTEXT_HOST_FORMAT, 'desktop-linux'], timeout=5)
                self.engine.context = 'default'
                installation = dict(self.installation, docker_context='default')
                self.engine.call.side_effect = [json.dumps('unix://' + DOCKER_SOCKET), info]
                with (patch('desktop_binds.sys.platform', 'darwin'), patch('desktop_binds.Path.home', return_value=home),
                      patch.object(Path, 'samefile', return_value=True) as samefile):
                    self.assertTrue(local_desktop(self.engine, installation))
                samefile.assert_called_once_with(DOCKER_SOCKET)
        self.engine.call.reset_mock()
        with patch('desktop_binds.sys.platform', 'linux'):
            self.assertFalse(local_desktop(self.engine, self.installation))
        self.engine.call.assert_not_called()

    def test_stopped_worker_requires_matching_alias_proof_on_the_same_engine(self):
        proof = SocketAliasProof()
        self.worker['State'] = {'Running': True}
        proof.verify(self.engine, self.installation, self.worker, {}, None)
        self.engine.call.assert_called_once_with(worker_socket_command('worker'), timeout=5)
        self.engine.call.reset_mock()
        self.worker['State'] = {'Running': False, 'Status': 'created'}
        proof.verify(self.engine, self.installation, self.worker, {}, None)
        self.engine.call.assert_not_called()
        with self.assertRaises(Refusal):
            proof.verify(self.engine, dict(self.installation, engine_id='different-engine'), self.worker, {}, None)
        self.engine.call.assert_not_called()

    def test_exec_race_defers_readiness_without_discarding_prior_alias_proof(self):
        proof = SocketAliasProof()
        self.worker['State'] = {'Running': True}
        proof.verify(self.engine, self.installation, self.worker, {}, None)
        self.engine.call.side_effect = desktop_binds.CommandFailure('worker exited before exec')
        self.assertFalse(proof.verify(self.engine, self.installation, self.worker, {}, None, fresh=True))
        self.worker['State']['Restarting'] = True
        self.assertTrue(proof.verify(self.engine, self.installation, self.worker, {}, None))
        self.assertEqual(self.engine.call.call_count, 2)

    def test_stopped_worker_can_prove_alias_through_the_pinned_proxy_only(self):
        self.worker['State'] = {'Running': False, 'Status': 'exited'}
        proxy = dict(Id='proxy', State={'Running': True},
                     Mounts=[dict(self.saved[DOCKER_SOCKET], Source=DESKTOP_SOCKET_ALIAS, RW=False)],
                     HostConfig={'Binds': [DESKTOP_SOCKET_ALIAS + ':' + DOCKER_SOCKET + ':ro']})
        proof = SocketAliasProof()
        with self.assertRaises(Refusal):
            proof.verify(self.engine, self.installation, self.worker, proxy, 'foreign-proxy')
        self.engine.call.assert_not_called()
        self.engine.call.return_value = '{"ID":"different-engine"}'
        with self.assertRaises(Refusal):
            proof.verify(self.engine, self.installation, self.worker, proxy, 'proxy')
        self.engine.call.return_value = '{"ID":"confirmed-engine"}'
        proof.verify(self.engine, self.installation, self.worker, proxy, 'proxy')
        self.assertTrue(all(call.args[0][:2] == ['exec', 'proxy'] for call in self.engine.call.call_args_list))


if __name__ == '__main__':
    unittest.main()
