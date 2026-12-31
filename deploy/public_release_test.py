import argparse
import base64
from copy import deepcopy
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tarfile
import tempfile
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import public_release as release
from public_bundle import archive_bytes, public_compose, public_package
from release import public_bootstrap


def encoded(value):
    return (json.dumps(value, indent=2) + '\n').encode()


def hash_bytes(value):
    return hashlib.sha256(value).hexdigest()


def openssl(*arguments):
    return subprocess.run(['openssl', *map(str, arguments)], check=True, capture_output=True).stdout


def tar_stream(files, extra=(), *, format=tarfile.USTAR_FORMAT):
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode='w', format=format) as archive:
        for name in ('release', 'release/deploy'):
            entry = tarfile.TarInfo(name)
            entry.type = tarfile.DIRTYPE
            archive.addfile(entry)
        for name, data in files.items():
            entry = tarfile.TarInfo('release/' + name)
            entry.size = len(data)
            entry.mode = 0o755 if name.endswith('.sh') else 0o644
            archive.addfile(entry, io.BytesIO(data))
        for entry, data in extra:
            archive.addfile(entry, io.BytesIO(data))
    return output.getvalue()


class SignedFixture:
    def __init__(self, directory, version='v1.2.3', source_sha='a' * 40):
        self.directory = Path(directory)
        self.version = version
        self.keys = {}
        for name in ('old', 'new', 'untrusted'):
            private = self.directory / (name + '.pem')
            openssl('genpkey', '-algorithm', 'ED25519', '-out', private)
            self.keys[name] = (private, openssl('pkey', '-in', private, '-pubout', '-outform', 'DER'))
        self.manifest = dict(schema=1, version=version, source_sha=source_sha, platforms={})
        self.assets = {platform: self.make_bundle(platform) for platform in release.PLATFORMS}

    def make_bundle(self, platform):
        platform_suffix = platform.replace('/', '-')
        files = {'deploy/install.sh': b'#!/bin/sh\n', 'deploy/compose.yaml': b'services: {}\n'}
        names = ['deploy/assets.list', *files]
        files['deploy/assets.list'] = ('\n'.join(names) + '\n').encode()
        rows = ''.join(f'{hash_bytes(files[name])}  {name}\n' for name in names)
        assets_digest = hash_bytes(rows.encode())
        images = {}
        for index, role in enumerate(('manager', 'tool_worker', 'sandbox_base', 'sandbox_prerequisites'), 1):
            digest = f'{index:x}' * 64
            images[role] = f'ghcr.io/koltsovdev/pandbox/{role.replace("_", "-")}@sha256:{digest}'
        values = dict(schema=3, kind='public', version=self.version, source_sha=self.manifest['source_sha'],
                      platform=platform, assets_digest=assets_digest, **images)
        files['installer.env'] = ''.join(f'{key}={value}\n' for key, value in values.items()).encode()
        self.manifest['platforms'][platform] = dict(archive={'name': f'pandbox-{platform_suffix}.tar.gz'},
                                                   assets_digest=assets_digest, images=images)
        self.write_archive(platform, files)
        return files

    def write_archive(self, platform, files, raw_archive=None):
        data = raw_archive if raw_archive is not None else archive_bytes({
            name: release.BundleFile(contents, name.endswith('.sh')) for name, contents in files.items()
        })
        entry = self.manifest['platforms'][platform]
        entry['installer_env_sha256'] = hash_bytes(files['installer.env'])
        entry['archive'].update(size=len(data), sha256=hash_bytes(data))
        (self.directory / entry['archive']['name']).write_bytes(data)

    def public_keys(self, *names):
        return tuple(self.keys[name][1] for name in names)

    def signatures(self, manifest, *names):
        message = self.directory / 'signed-bytes'
        message.write_bytes(manifest)
        signatures = []
        for name in names:
            private, key = self.keys[name]
            signature = openssl('pkeyutl', '-sign', '-rawin', '-inkey', private, '-in', message)
            signatures.append(dict(key_id=hash_bytes(key), signature=base64.b64encode(signature).decode()))
        return encoded(dict(schema=1, signatures=signatures))

    def verified(self, platform='linux/amd64'):
        data = encoded(self.manifest)
        return release.verify_manifest(data, self.signatures(data, 'old'), self.public_keys('old'), self.version, platform)


class PublicReleaseTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.fixture = SignedFixture(directory.name)
        self.manifest = encoded(self.fixture.manifest)

    def verify(self, signatures, keys, data=None, version=None, platform='linux/amd64'):
        return release.verify_manifest(self.manifest if data is None else data, signatures, self.fixture.public_keys(*keys),
                                       self.fixture.version if version is None else version, platform)

    def test_old_dual_new_and_revoked_key_policy(self):
        fixture = self.fixture
        for signatures, keys in ((('old',), ('old',)), (('old', 'new'), ('old',)),
                                 (('old', 'new'), ('new',)), (('new',), ('new',))):
            with self.subTest(signatures=signatures, keys=keys):
                selected = self.verify(fixture.signatures(self.manifest, *signatures), keys)
                self.assertEqual(selected.manifest_sha256, hash_bytes(self.manifest))
        for signer in ('old', 'untrusted'):
            with self.subTest(rejected_signer=signer), self.assertRaisesRegex(ValueError, 'no valid signature'):
                self.verify(fixture.signatures(self.manifest, signer), ('new',))

    def test_verify_exact_bytes_before_decoding_manifest(self):
        signatures = self.fixture.signatures(self.manifest, 'old')
        for data in (self.manifest + b' ', b'invalid JSON'):
            with self.subTest(data=data[:18]), self.assertRaisesRegex(ValueError, 'no valid signature'):
                self.verify(signatures, ('old',), data=data)

    def test_strict_manifest_json_and_version(self):
        duplicate = self.manifest.replace(b'"archive": {', b'"archive": {}, "archive": {', 1)
        for data in (duplicate, self.manifest + b'{}', self.manifest.replace(b'v1.2.3', b'v01.2.3')):
            with self.subTest(data=data[:40]), self.assertRaises(ValueError):
                self.verify(self.fixture.signatures(data, 'old'), ('old',), data=data)
        with self.assertRaisesRegex(ValueError, 'requested tag'):
            self.verify(self.fixture.signatures(self.manifest, 'old'), ('old',), version='v1.2.4')
        with self.assertRaisesRegex(ValueError, 'unsupported release platform'):
            self.verify(self.fixture.signatures(self.manifest, 'old'), ('old',), platform='linux/386')

    def test_strict_signature_envelope(self):
        fixture = self.fixture
        signatures = fixture.signatures(self.manifest, 'old')
        duplicate = signatures.replace(b'"key_id":', b'"key_id": "invalid", "key_id":', 1)
        extra_field = signatures.replace(b'"schema":', b'"public_key": "untrusted", "schema":', 1)
        for data in (b'', duplicate, extra_field, signatures + b'{}', fixture.signatures(self.manifest, 'old', 'old')):
            with self.subTest(data=data[:30]), self.assertRaises(ValueError):
                self.verify(data, ('old',))

    def test_strict_platform_inventory_and_oci_roles(self):
        for field in ('unknown', 'size', 'basename', 'duplicate_name', 'role', 'missing_platform'):
            value = deepcopy(self.fixture.manifest)
            amd64 = value['platforms']['linux/amd64']
            if field == 'unknown':
                amd64['unexpected'] = True
            elif field == 'size':
                amd64['archive']['size'] = True
            elif field == 'basename':
                amd64['archive']['name'] = '../bundle.tar.gz'
            elif field == 'duplicate_name':
                value['platforms']['linux/arm64']['archive']['name'] = amd64['archive']['name']
            elif field == 'role':
                amd64['images']['manager'] = amd64['images']['tool_worker']
            else:
                del value['platforms']['linux/arm64']
            data = encoded(value)
            with self.subTest(field=field), self.assertRaises(ValueError):
                self.verify(self.fixture.signatures(data, 'old'), ('old',), data=data)

    def archive(self, platform='linux/amd64'):
        selected = self.fixture.verified(platform)
        return selected, self.fixture.directory / selected.archive_name

    def test_verify_bundles_for_both_platforms_and_two_versions(self):
        for platform in release.PLATFORMS:
            selected, path = self.archive(platform)
            files = release.verify_archive(selected, path)
            self.assertEqual({name: file.data for name, file in files.items()}, self.fixture.assets[platform])
            self.assertTrue(files['deploy/install.sh'].executable)
            self.assertFalse(files['deploy/compose.yaml'].executable)
        with tempfile.TemporaryDirectory() as directory:
            next_fixture = SignedFixture(directory, version='v1.2.4', source_sha='b' * 40)
            # Production uses the same trust across distinct releases.
            next_manifest = encoded(next_fixture.manifest)
            signature = self.fixture.signatures(next_manifest, 'old')
            selected = self.verify(signature, ('old',), data=next_manifest, version='v1.2.4')
            checked = release.verify_archive(selected, Path(directory) / selected.archive_name)
            self.assertIn(b'version=v1.2.4', checked['installer.env'].data)

    def test_archive_hash_and_size_are_checked_before_decompression(self):
        selected, path = self.archive()
        data = path.read_bytes()
        path.write_bytes(b'x' + data[1:])
        with self.assertRaisesRegex(ValueError, 'archive checksum mismatch'):
            release.verify_archive(selected, path)
        path.write_bytes(data + b'X')
        with self.assertRaisesRegex(ValueError, 'archive size mismatch'):
            release.verify_archive(selected, path)

    def test_downloads_payload_only_after_trust_and_materializes_only_verified_bytes(self):
        fixture = self.fixture
        selected, archive = self.archive()
        blobs = {release.MANIFEST_NAME: self.manifest, release.SIGNATURES_NAME: fixture.signatures(self.manifest, 'old'),
                 selected.archive_name: archive.read_bytes()}
        requested = []

        def download(version, path, limit):
            self.assertEqual(version, fixture.version)
            self.assertLessEqual(len(blobs[path.name]), limit)
            requested.append(path.name)
            path.write_bytes(blobs[path.name])

        with patch.object(release, 'download_release_file', side_effect=download):
            with tempfile.TemporaryDirectory() as directory:
                staging = Path(directory)
                with self.assertRaisesRegex(ValueError, 'no valid signature'):
                    release.stage_release(fixture.version, selected.platform, fixture.public_keys('new'), staging)
                self.assertEqual(requested, [release.MANIFEST_NAME, release.SIGNATURES_NAME])
                self.assertFalse((staging / 'release').exists())
            with tempfile.TemporaryDirectory() as directory:
                staging = Path(directory)
                self.assertEqual(release.stage_release(fixture.version, selected.platform, fixture.public_keys('old'), staging), selected)
                self.assertEqual(requested[-3:], [release.MANIFEST_NAME, release.SIGNATURES_NAME, selected.archive_name])
                entrypoint = staging / 'release/deploy/install.sh'
                self.assertEqual(entrypoint.read_bytes(), fixture.assets[selected.platform]['deploy/install.sh'])
                self.assertEqual(entrypoint.stat().st_mode & 0o7777, 0o700)

    def test_docker_admission_checks_local_native_rootful_engine(self):
        info = dict(OSType='linux', CgroupVersion='2', ServerVersion='28.5.0',
                    SecurityOptions=[], Architecture='aarch64', ID='engine-1')
        endpoint = 'unix:///fixture/docker.sock'
        with patch.object(release.host_platform, 'machine', return_value='aarch64'):
            with patch.object(release, 'docker_text', side_effect=['named', endpoint, json.dumps(info)]) as docker:
                self.assertEqual(release.public_engine(), {'context': 'named', 'engine_id': 'engine-1',
                                                           'platform': 'linux/arm64'})
                self.assertEqual(docker.call_args.args[:3], ('--context', 'named', 'info'))
            for changed in ({'ServerVersion': '27.0.0'}, {'CgroupVersion': '1'}, {'OSType': 'windows'},
                            {'SecurityOptions': ['name=rootless']}, {'Architecture': 'amd64'}, {'ID': ''}):
                with self.subTest(changed=changed), patch.object(release, 'docker_text',
                        side_effect=['named', endpoint, json.dumps(dict(info, **changed))]):
                    with self.assertRaisesRegex(ValueError, 'rootful Linux|native AMD64 or ARM64'):
                        release.public_engine()
            for name, location in (('bad context', endpoint), ('named', 'tcp://other.invalid:2375')):
                with self.subTest(name=name, location=location), patch.object(release, 'docker_text',
                        side_effect=[name, location]):
                    with self.assertRaisesRegex(ValueError, 'invalid Docker context|local Docker socket'):
                        release.public_engine()

    def test_real_download_reader_enforces_the_signed_size_limit(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.tar.gz'
            response = io.BytesIO(b'release')
            opener = SimpleNamespace(open=lambda url, timeout: response)
            with patch.object(release, 'build_opener', return_value=opener):
                release.download_release_file('v1.2.3', path, 7)
            self.assertEqual(path.read_bytes(), b'release')
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
            path.unlink()
            response = io.BytesIO(b'release-plus-tail')
            with patch.object(release, 'build_opener', return_value=opener):
                with self.assertRaisesRegex(ValueError, 'exceeded its size limit'):
                    release.download_release_file('v1.2.3', path, 7)

    def test_disallows_non_https_and_credentialed_redirects(self):
        redirect = release.HTTPSRedirect()
        for url in ('http://github.com/payload', 'file:///payload', 'https://user@github.com/payload'):
            with self.subTest(url=url), self.assertRaisesRegex(ValueError, 'require HTTPS'):
                redirect.redirect_request(None, None, 302, 'redirect', {}, url)

    def test_bootstrap_is_a_single_file_with_pinned_public_keys(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            key = root / 'trusted.der'
            key.write_bytes(self.fixture.public_keys('new')[0])
            bootstrap = root / 'install.py'
            public_bootstrap(bootstrap, [key])
            self.assertIn(key.read_bytes().hex().encode(), bootstrap.read_bytes())
            self.assertNotIn(self.fixture.keys['new'][0].read_bytes(), bootstrap.read_bytes())
            key.unlink()
            process = subprocess.run([sys.executable, '-I', bootstrap, '--help'], check=True, capture_output=True)
            self.assertIn(b'--version', process.stdout)

    def test_canonical_source_produces_a_complete_prepared_archive_without_gateway(self):
        source = Path(__file__).resolve().parents[1]
        compose = (source / 'deploy/compose.yaml').read_bytes()
        fixture = self.fixture
        packed = deepcopy(fixture.manifest)
        with self.assertRaisesRegex(ValueError, 'needs third-party notices'):
            public_package(source, fixture.directory / 'missing-notice.tar.gz', fixture.version, 'a' * 40,
                           release.PLATFORMS[0], packed['platforms'][release.PLATFORMS[0]]['images'])
        for platform in release.PLATFORMS:
            images = packed['platforms'][platform]['images']
            path = fixture.directory / f'product-{platform.replace("/", "-")}.tar.gz'
            packed['platforms'][platform] = public_package(
                source, path, fixture.version, 'a' * 40, platform, images, notices=b'Fixture notices\n')
        manifest = encoded(packed)
        selected = self.verify(fixture.signatures(manifest, 'old'), ('old',), data=manifest)
        files = release.verify_archive(selected, fixture.directory / selected.archive_name)
        self.assertEqual(set(files), set((source / 'deploy/prepared-assets.list').read_text().splitlines()) | {'installer.env'})
        self.assertEqual(files['deploy/LICENSE'], release.BundleFile((source / 'LICENSE').read_bytes(), False))
        self.assertEqual(files['deploy/third-party-notices.txt'], release.BundleFile(b'Fixture notices\n', False))
        graph = files['deploy/compose.yaml'].data
        self.assertEqual(graph, public_compose(compose))
        public_services, public_volumes = graph.split(b'\nvolumes:\n', 1)
        source_services, source_volumes = compose.split(b'\nvolumes:\n', 1)
        entries = re.compile(rb'^  ([a-z][a-z-]+):', re.MULTILINE)
        services = [b'pandbox', b'tool-worker', b'docker-proxy', b'mongo']
        self.assertEqual(entries.findall(public_services), services)
        self.assertEqual(entries.findall(source_services), services)
        self.assertEqual(entries.findall(public_volumes.split(b'\nnetworks:', 1)[0]),
                         [b'pandbox-mongo-data', b'pandbox-probe-ipc'])
        self.assertEqual(public_volumes, source_volumes)
        self.assertNotIn(b'public-gateway', compose)
        self.assertIn('deploy/desktop_binds.py', files)
        self.assertIn('deploy/desktop_cpu.py', files)
        self.assertEqual(graph.count(b'    ports:'), 1)
        self.assertIn(b'"${PANDBOX_BIND_ADDRESS:-127.0.0.1}:${PANDBOX_PORT:-8080}:8080"', public_services)
        self.assertNotIn(b'managed-public', graph)
        self.assertEqual(graph.count(b'/public/manager'), 1)
        manager_graph = public_services.split(b'  tool-worker:', 1)[0]
        self.assertIn(b'/public/manager"\n        target: /var/lib/pandbox/public-release\n        read_only: true\n'
                      b'        bind:\n          create_host_path: false', manager_graph)
        self.assertNotIn(b'/public/manager', compose)
        self.assertEqual((source / 'deploy/compose.yaml').read_bytes(), compose)

    def test_bootstrap_hands_verified_bundle_and_closed_config_to_canonical_apply(self):
        fixture = self.fixture
        selected, archive = self.archive()
        blobs = {release.MANIFEST_NAME: self.manifest, release.SIGNATURES_NAME: fixture.signatures(self.manifest, 'old'),
                 selected.archive_name: archive.read_bytes()}
        args = argparse.Namespace(version=fixture.version, owner='owner', bind_address='127.0.0.1',
                                  port=8123, state_dir='/var/lib/pandbox-v1', project_name='pandbox-v1', public_url=None)
        bootstrap = fixture.directory / 'bootstrap.py'
        bootstrap.write_bytes(b'authenticated bootstrap bytes\n')
        real_run = subprocess.run

        def launch(command, **options):
            if command[0] != 'bash':
                return real_run(command, **options)
            root = Path(command[command.index('--public-release-dir') + 1])
            cfg = Path(command[command.index('--config-file') + 1])
            self.assertEqual(cfg.stat().st_mode & 0o777, 0o600)
            self.assertEqual(json.loads(cfg.read_bytes())['public_url'], 'http://127.0.0.1:8123')
            self.assertEqual(json.loads((root / 'selection.json').read_bytes())['engine_id'], 'local-engine')
            self.assertEqual((root / 'bootstrap.py').read_bytes(), bootstrap.read_bytes())
            self.assertEqual(Path(command[1]).read_bytes(), fixture.assets[selected.platform]['deploy/install.sh'])
            self.assertEqual(options['env']['DOCKER_CONTEXT'], 'chosen-context')
            return subprocess.CompletedProcess(command, 0)

        engine = dict(context='chosen-context', platform=selected.platform, engine_id='local-engine')
        with patch.object(release, 'public_engine', return_value=engine), \
                patch.object(release, 'download_release_file', side_effect=lambda version, path, limit: path.write_bytes(blobs[path.name])), \
                patch.object(release.subprocess, 'run', side_effect=launch):
            self.assertEqual(release.run_public_install(args, fixture.public_keys('old'), bootstrap), 0)

    def test_public_bootstrap_rejects_names_that_cannot_prefix_image_repositories(self):
        args = argparse.Namespace(owner='owner', bind_address='127.0.0.1', port=8123,
                                  state_dir='/var/lib/pandbox-v1', public_url=None)
        with patch.object(release, 'public_engine') as engine:
            for name in ('_pandbox', 'pandbox_', 'pandbox-_test', 'pandbox___test', 'Pandbox'):
                args.project_name = name
                with self.subTest(project=name), self.assertRaisesRegex(ValueError, 'Compose project name must use'):
                    release.run_public_install(args, (), Path('bootstrap.py'))
            engine.assert_not_called()
        for name in ('pandbox', 'pandbox_1', 'pandbox__test', 'pandbox--test-1'):
            args.project_name = name
            with self.subTest(project=name):
                self.assertEqual(release.public_config(args)['project_name'], name)

    def test_public_bootstrap_requires_a_canonical_path_with_protected_ancestors(self):
        for invalid in ('/', 'relative/path', '//var/lib/state', '/var/./state', '/var/../state', '/var/lib/state/', '/var/lib/state name'):
            with self.subTest(path=invalid), self.assertRaisesRegex(ValueError, 'absolute, normalized path'):
                release.public_state_path(invalid)

        path = release.public_state_path('/local/state/pandbox-v1')
        safe = SimpleNamespace(st_mode=stat.S_IFDIR | 0o755, st_uid=0)
        for mode, owner in ((stat.S_IFDIR | 0o775, 0), (stat.S_IFDIR | 0o755, os.geteuid() + 1),
                            (stat.S_IFLNK | 0o777, 0)):
            def inspect(directory):
                return SimpleNamespace(st_mode=mode, st_uid=owner) if directory == path.parent else safe

            with self.subTest(mode=mode, owner=owner), patch.object(Path, 'lstat', inspect):
                with self.assertRaisesRegex(ValueError, 'protected against replacement'):
                    release.protect_state_path(path)
        with patch.object(Path, 'lstat', return_value=safe):
            release.protect_state_path(path)

    def test_signed_archive_rejects_unsafe_entries_and_both_types_of_trailing_data(self):
        platform = 'linux/amd64'
        files = self.fixture.assets[platform]
        symlink = tarfile.TarInfo('release/deploy/linked')
        symlink.type = tarfile.SYMTYPE
        symlink.linkname = 'install.sh'
        extended = tarfile.TarInfo('release/deploy/pax')
        extended.type = tarfile.XHDTYPE
        unexpected_entries = [symlink, extended, tarfile.TarInfo('release/deploy/install.sh'),
                              tarfile.TarInfo('release/deploy/../stray'), tarfile.TarInfo('release/deploy/extra')]
        base_tar = tar_stream(files)
        binary_uid = bytearray(base_tar)
        binary_uid[108:116] = b'\x80' + bytes(7)
        binary_uid[148:156] = b' ' * 8
        checksum = sum(binary_uid[:tarfile.BLOCKSIZE])
        binary_uid[148:156] = f'{checksum:06o}\0 '.encode('ascii')
        archives = [(entry.name, gzip.compress(tar_stream(files, [(entry, b'')]), mtime=0)) for entry in unexpected_entries]
        archives += [('GNU tar', gzip.compress(tar_stream(files, format=tarfile.GNU_FORMAT), mtime=0)),
                     ('USTAR with binary UID', gzip.compress(binary_uid, mtime=0)),
                     ('tar tail', gzip.compress(base_tar + b'X', mtime=0)),
                     ('gzip member', gzip.compress(base_tar, mtime=0) + gzip.compress(b'', mtime=0))]
        for name, data in archives:
            self.fixture.write_archive(platform, files, raw_archive=data)
            selected, path = self.archive()
            with self.subTest(entry=name), self.assertRaises(ValueError):
                release.verify_archive(selected, path)

    def test_signed_archive_requires_matching_component_fields_and_asset_bytes(self):
        platform = 'linux/amd64'
        files = self.fixture.assets[platform]
        manifest = files['installer.env']
        for field, old, new in (('kind', b'kind=public', b'kind=current'), ('schema', b'schema=3', b'schema=2'),
                                ('version', b'v1.2.3', b'v1.2.2'), ('source', b'a' * 40, b'b' * 40),
                                ('platform', b'linux/amd64', b'linux/arm64'), ('ref', b'1' * 64, b'0' * 64)):
            modified = dict(files, **{'installer.env': manifest.replace(old, new)})
            self.fixture.write_archive(platform, modified)
            selected, path = self.archive()
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, 'does not match the signed manifest'):
                release.verify_archive(selected, path)
        self.fixture.write_archive(platform, {**files, 'deploy/compose.yaml': b'services: {extra: {}}\n'})
        selected, path = self.archive()
        with self.assertRaisesRegex(ValueError, 'asset digest mismatch'):
            release.verify_archive(selected, path)


if __name__ == '__main__':
    unittest.main()
