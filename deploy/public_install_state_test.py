import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import public_release as release
from public_bundle import public_package
from public_install_state import finish_public_state, prepare_public_state, validate_public_state
from public_release_test import SignedFixture, encoded
from release import public_bootstrap


class PublicInstallStateTest(unittest.TestCase):
    def setUp(self):
        owned = tempfile.TemporaryDirectory()
        self.addCleanup(owned.cleanup)
        root = Path(owned.name)
        self.state = root / 'state'
        self.state.mkdir(mode=0o700)
        self.lock = (self.state / 'install.lock').open('x+b')
        self.addCleanup(self.lock.close)
        os.fchmod(self.lock.fileno(), 0o600)
        fixture_root = root / 'signed-fixture'
        fixture_root.mkdir(mode=0o700)
        self.fixture = SignedFixture(fixture_root)
        self.engine = dict(engine_id='engine-1', context='local-context', platform='linux/amd64')
        self.config = dict(project_name='pandbox-v1', state_dir=str(self.state), public_url='http://127.0.0.1:8080',
                           bind_address='127.0.0.1', port=8080, bootstrap_owner='owner')

    def stage(self, scratch, fixture=None):
        fixture = fixture or self.fixture
        manifest = encoded(fixture.manifest)
        signatures = self.fixture.signatures(manifest, 'old')
        archive = fixture.manifest['platforms'][self.engine['platform']]['archive']['name']
        blobs = {release.MANIFEST_NAME: manifest, release.SIGNATURES_NAME: signatures,
                 archive: (fixture.directory / archive).read_bytes()}
        with patch.object(release, 'download_release_file', side_effect=lambda version, path, limit: release.protected_bytes(path, blobs[path.name])):
            selected = release.stage_release(fixture.version, self.engine['platform'], self.fixture.public_keys('old'), scratch)
        release.protected_bytes(scratch / 'config.json', encoded(self.config))
        public_key = self.fixture.directory / 'trusted.der'
        public_key.write_bytes(self.fixture.public_keys('old')[0])
        bootstrap = scratch / 'bootstrap.py'
        public_bootstrap(bootstrap, [public_key])
        bootstrap.chmod(0o700)
        selection = dict(version=selected.version, archive=selected.archive_name, manifest_sha256=selected.manifest_sha256, **self.engine)
        release.protected_bytes(scratch / 'selection.json', encoded(selection))
        return selected

    def desktop_retry(self, reason='state_operation_failed'):
        old, new, inputs = (self.state.parent / name for name in ('old', 'new', 'inputs'))
        for path in (old, new, inputs):
            path.mkdir(mode=0o700)
        original = self.stage(old)
        prepare_public_state(self.state, old, original, self.lock.fileno())
        selected = self.stage(new, SignedFixture(inputs, version='v1.2.4', source_sha='b' * 40))
        for name in ('diagnostics', 'secrets', 'worker', 'worker/buildx', 'worker/cache', 'worker/tmp', 'worker/docker-config'):
            (self.state / name).mkdir(mode=0o700)
        failure = dict(status='failed', stage='state', reason_code=reason, engine_id=self.engine['engine_id'])
        release.protected_bytes(self.state / 'install-status.json', encoded(failure))
        self.original = old, original
        self.target = self.state / 'public/releases' / selected.manifest_sha256
        return new, selected

    def test_desktop_retry_keeps_both_signed_bundles(self):
        scratch, selected = self.desktop_retry()
        fd = self.lock.fileno()
        with patch('public_install_state.sys.platform', 'darwin'):
            validate_public_state(self.state, scratch, selected)
            self.assertFalse(self.target.exists())
            prepare_public_state(self.state, scratch, selected, fd)
            prepare_public_state(self.state, scratch, selected, fd)
            validate_public_state(self.state, *self.original)
            (self.target / selected.archive_name).write_bytes(b'changed')
            with self.assertRaisesRegex(ValueError, 'bytes differ'):
                prepare_public_state(self.state, scratch, selected, fd)

    def test_desktop_retry_requires_recognized_failure(self):
        scratch, selected = self.desktop_retry('diagnostics_access_denied')
        status = self.state / 'install-status.json'
        failure = json.loads(status.read_bytes())
        with patch('public_install_state.sys.platform', 'linux'), self.assertRaisesRegex(ValueError, 'original public release'):
            validate_public_state(self.state, scratch, selected)
        with patch('public_install_state.sys.platform', 'darwin'):
            validate_public_state(self.state, scratch, selected)
            for change in (dict(status='running'), dict(stage='apply'), dict(reason_code='state_failed'), dict(engine_id='other')):
                status.write_bytes(encoded(dict(failure, **change)))
                with self.assertRaisesRegex(ValueError, 'original public release'):
                    validate_public_state(self.state, scratch, selected)

    def test_desktop_retry_rechecks_preflight_under_lock(self):
        scratch, selected = self.desktop_retry()
        fd = self.lock.fileno()
        with patch('public_install_state.sys.platform', 'darwin'):
            validate_public_state(self.state, scratch, selected)
            for name in ('installation.json', 'installation.env', 'secrets/key', 'worker/cache/data', 'public/manager/identity.json'):
                path = self.state / name
                path.touch()
                with self.assertRaisesRegex(ValueError, 'original public release'):
                    prepare_public_state(self.state, scratch, selected, fd)
                path.unlink()
            (self.state / 'public/install.py').write_bytes(b'changed')
            with self.assertRaisesRegex(ValueError, 'differs from the verified release'):
                prepare_public_state(self.state, scratch, selected, fd)
            self.assertFalse(self.target.exists())

    def test_same_release_refuses_an_unfinished_public_operation_under_the_lock(self):
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            fd = self.lock.fileno()
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            prepare_public_state(self.state, scratch, selected, fd)
            receipt = self.state / 'deployment.json'
            identity = dict(kind='public', version=selected.version, manifest_sha256=selected.manifest_sha256)
            validation = dict(schema=1,current=identity,update=None)
            self.assertTrue(validate_public_state(self.state, scratch, selected)[2])
            # The update begins after an earlier unlocked check has succeeded.
            for phase in ('prepared','returning','submitted','restoring','unknown'):
                with self.subTest(phase=phase):
                    validation['update'] = dict(kind='public',phase=phase)
                    receipt.write_bytes(encoded(validation))
                    receipt.chmod(0o600)
                    with self.assertRaisesRegex(ValueError, 'finish the recorded'):
                        validate_public_state(self.state, scratch, selected)
                    with self.assertRaisesRegex(ValueError, 'finish the recorded'):
                        prepare_public_state(self.state, scratch, selected, fd)
                    self.assertEqual(json.loads(receipt.read_bytes()), validation)
            settings = self.state / 'settings.json'
            release.protected_bytes(settings, encoded(dict(baseline={})))
            for phase in ('restored', 'committed', 'rolled_back'):
                with self.subTest(phase=phase):
                    validation['update']['phase'] = phase
                    receipt.write_bytes(encoded(validation))
                    settings.write_bytes(encoded(dict(baseline={'mongo_volume': 'restored-external'})))
                    for check in (lambda: validate_public_state(self.state, scratch, selected),
                                  lambda: prepare_public_state(self.state, scratch, selected, fd)):
                        with self.assertRaisesRegex(ValueError, 'switching to a restored Mongo volume'):
                            check()
                    self.assertEqual(json.loads(receipt.read_bytes()), validation)
            settings.write_bytes(encoded(dict(baseline={})))
            prepare_public_state(self.state, scratch, selected, fd)

    def test_isolated_state_commands_keep_the_verified_bundle_exact(self):
        source = Path(__file__).resolve().parents[1]
        fixture = self.fixture
        for platform in release.PLATFORMS:
            archive = fixture.directory / f'product-{platform.replace("/", "-")}.tar.gz'
            refs = fixture.manifest['platforms'][platform]['images']
            fixture.manifest['platforms'][platform] = public_package(
                source, archive, fixture.version, fixture.manifest['source_sha'], platform, refs,
                notices=b'Fixture notices\n')

        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            fd = self.lock.fileno()
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            bootstrap = [sys.executable, '-I', str(scratch / 'bootstrap.py'), '_state']
            state_args = ['--release-dir', str(scratch), '--state-dir', str(self.state), '--lock-fd', str(fd)]
            deploy = scratch / 'release/deploy'
            stage_files = set(deploy.iterdir())

            unsafe = scratch / 'unprotected'
            unsafe.mkdir()
            unsafe.chmod(0o777)
            wrong_state = ['--release-dir', str(scratch), '--state-dir', str(unsafe / 'state'), '--lock-fd', str(fd)]
            refused = subprocess.run([*bootstrap, 'prepare', *wrong_state], pass_fds=(fd,), capture_output=True, text=True)
            self.assertNotEqual(refused.returncode, 0)
            self.assertIn('protected against replacement', refused.stderr)
            self.assertFalse((unsafe / 'state').exists())

            prepared = subprocess.run([*bootstrap, 'prepare', *state_args], pass_fds=(fd,), capture_output=True, text=True)
            self.assertEqual(prepared.returncode, 0, prepared.stderr)
            self.assertFalse((self.state / 'installation.json').exists())
            check = subprocess.run([*bootstrap, 'check', *state_args], check=True, capture_output=True)
            self.assertEqual(json.loads(check.stdout)['context'], self.engine['context'])

            selection_file = scratch / 'selection.json'
            proof = selection_file.read_bytes()
            selection_file.write_bytes(encoded(dict(json.loads(proof), engine_id='other-engine')))
            mismatched = subprocess.run([*bootstrap, 'check', *state_args], capture_output=True, text=True)
            self.assertNotEqual(mismatched.returncode, 0)
            self.assertIn('another configuration or Docker Engine/context/platform', mismatched.stderr)
            selection_file.write_bytes(proof)

            release.protected_bytes(self.state / 'installation.json', encoded(dict(
                installation_id='a' * 32, install_stage='complete', engine_id=self.engine['engine_id'],
                docker_context=self.engine['context'], platform=selected.platform, state_dir=str(self.state))))

            images = ['--image=' + role + '=sha256:' + 'd' * 64 for role in selected.images]
            finished = subprocess.run([*bootstrap, 'finish', *state_args, *images], pass_fds=(fd,), capture_output=True, text=True)
            self.assertEqual(finished.returncode, 0, finished.stderr)

            self.assertEqual(set(deploy.iterdir()), stage_files)
            self.assertEqual(release.verify_staged_release(scratch, fixture.public_keys('old'))[0], selected)
            receipt = json.loads((self.state / 'deployment.json').read_bytes())
            identity = json.loads((self.state / 'public/manager/identity.json').read_bytes())
            self.assertEqual(receipt['current']['manifest_sha256'], selected.manifest_sha256)
            self.assertEqual(identity['manifest_sha256'], selected.manifest_sha256)
            self.assertEqual(identity['version'], selected.version)

    def test_first_release_baseline_survives_the_disposable_apply_directory(self):
        fd = self.lock.fileno()
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            prepare_public_state(self.state, scratch, selected, fd)
            identity = self.state / 'public/manager/identity.json'
            self.assertFalse(identity.exists())
            installation = dict(installation_id='i' * 32, install_stage='complete', engine_id=self.engine['engine_id'],
                                docker_context=self.engine['context'], platform=self.engine['platform'], state_dir=str(self.state),
                                handoff_state='handed_off', bootstrap_generation=2)
            release.protected_bytes(self.state / 'installation.json', encoded(installation))
            image_ids = {role: 'sha256:' + 'd' * 64 for role in release.IMAGE_REPOSITORIES}
            with patch('public_install_state.atomic_json', side_effect=OSError('receipt failure')):
                with self.assertRaisesRegex(OSError, 'receipt failure'):
                    finish_public_state(self.state, scratch, selected, self.engine, image_ids, fd)
            self.assertFalse(identity.exists())
            finish_public_state(self.state, scratch, selected, self.engine, image_ids, fd)
            self.assertTrue(identity.is_file())
            identity.unlink()
            release.protected_bytes(self.state / 'settings.json', encoded(dict(baseline={})))
            prepare_public_state(self.state, scratch, selected, fd)
            finish_public_state(self.state, scratch, selected, self.engine, image_ids, fd)
            exact = {name: (scratch / name).read_bytes() for name in (release.MANIFEST_NAME, release.SIGNATURES_NAME, selected.archive_name)}
        self.assertFalse(scratch.exists())
        saved_bootstrap = self.state / 'public/install.py'
        cli = subprocess.run([sys.executable, '-I', str(saved_bootstrap), '--help'], check=True, capture_output=True,
                             env=dict(os.environ, DOCKER_CONTEXT=self.engine['context']))
        self.assertIn(b'--state-dir', cli.stdout)
        for operation in ('update','rollback','restore'):
            help_output = subprocess.run([sys.executable, '-I', str(saved_bootstrap), operation, '--help'],
                                         check=True, capture_output=True)
            self.assertIn(b'--state-dir', help_output.stdout)
            if operation == 'restore':
                self.assertIn(b'--confirm-loss-after', help_output.stdout)
        deployment = json.loads((self.state / 'deployment.json').read_bytes())
        current = deployment['current']
        self.assertEqual(deployment['installation_id'], installation['installation_id'])
        self.assertEqual(deployment['engine'], self.engine['engine_id'])
        self.assertEqual(current['context'], self.engine['context'])
        self.assertEqual(current['kind'], 'public')
        self.assertEqual(current['version'], selected.version)
        self.assertEqual(current['refs'], selected.images)
        self.assertEqual(current['manifest_sha256'], selected.manifest_sha256)
        retained = Path(current['root'])
        self.assertEqual({item.name: item.read_bytes() for item in retained.iterdir()}, exact)
        self.assertEqual((self.state / 'public/config.json').stat().st_mode & 0o777, 0o600)
        self.assertEqual((self.state / 'public/install.py').stat().st_mode & 0o777, 0o700)
        self.assertEqual(set(identity.parent.iterdir()), {identity})
        self.assertEqual(identity.parent.stat().st_mode & 0o777, 0o755)
        self.assertEqual(identity.stat().st_mode & 0o777, 0o644)
        self.assertEqual(json.loads(identity.read_bytes()), dict(
            schema=1, installation_id=installation['installation_id'], kind='public', version=selected.version,
            manifest_sha256=selected.manifest_sha256, platform=selected.platform, state_dir=str(self.state)))
        self.assertNotIn('temporary_password', deployment)
        with tempfile.TemporaryDirectory() as inputs, tempfile.TemporaryDirectory() as directory:
            fixture = SignedFixture(inputs, version='v1.2.4', source_sha='b' * 40)
            scratch_b = Path(directory)
            next_release = self.stage(scratch_b, fixture)
            with self.assertRaisesRegex(ValueError, 'use the public updater'):
                prepare_public_state(self.state, scratch_b, next_release, fd)
        self.assertEqual(json.loads((self.state / 'deployment.json').read_bytes())['current'], current)

    def test_refuses_a_foreign_lock_and_a_config_with_handoff_data(self):
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            with (scratch / 'foreign.lock').open('x+b') as foreign:
                with self.assertRaisesRegex(ValueError, 'foreign installation lock'):
                    prepare_public_state(self.state, scratch, selected, foreign.fileno())
            (scratch / 'config.json').write_bytes(encoded(dict(self.config, temporary_password='test-only')))
            with self.assertRaisesRegex(ValueError, 'invalid public installation configuration'):
                prepare_public_state(self.state, scratch, selected, self.lock.fileno())
            self.assertFalse((self.state / 'deployment.json').exists())
            self.assertFalse((self.state / 'public').exists())

    def test_refuses_scratch_with_unrecognized_contents_or_a_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            abandoned = self.state / '.public-install-accepted'
            abandoned.mkdir(mode=0o700)
            unrelated = abandoned / 'unknown-service'
            unrelated.touch()
            with self.assertRaisesRegex(ValueError, 'no prepared installation'):
                prepare_public_state(self.state, scratch, selected, self.lock.fileno())
            self.assertTrue(unrelated.exists())
            unrelated.unlink()
            (abandoned / 'public').mkdir(mode=0o700)
            with self.assertRaisesRegex(ValueError, 'no prepared installation'):
                prepare_public_state(self.state, scratch, selected, self.lock.fileno())
            (abandoned / 'public').rmdir()
            (abandoned / 'public').symlink_to(scratch)
            with self.assertRaisesRegex(ValueError, 'private and owned'):
                prepare_public_state(self.state, scratch, selected, self.lock.fileno())
            self.assertTrue((scratch / 'bootstrap.py').exists())

    def test_verified_stage_rejects_replaced_installer_bytes(self):
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            selected = self.stage(scratch)
            trusted_keys = self.fixture.public_keys('old')
            self.assertEqual(release.verify_staged_release(scratch, trusted_keys)[0], selected)
            (scratch / 'release/deploy/install.sh').write_bytes(b'changed install bytes\n')
            with self.assertRaisesRegex(ValueError, 'staged bytes differ'):
                release.verify_staged_release(scratch, trusted_keys)


if __name__ == '__main__':
    unittest.main()
