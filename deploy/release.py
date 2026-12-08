#!/usr/bin/env python3
"""Canonical prepared-release validation and packaging; no Docker mutation."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import tarfile
import tempfile
from typing import NamedTuple, Optional

FIELDS = {'schema', 'kind', 'source_sha', 'platform', 'manager', 'tool_worker',
          'sandbox_base', 'sandbox_prerequisites', 'assets_digest'}
COMPONENTS = ('manager', 'tool_worker', 'sandbox_base', 'sandbox_prerequisites')
DIGEST = re.compile(r'^[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}$')
# Keep in sync with the worker's compiled preparation policy.
BUILDKIT_IMAGE = 'moby/buildkit@sha256:de10faf919fc71ba4eb1dd7bd6449566d012b0c9436b1c61bfee21d621b009aa'
SHA = re.compile(r'^[a-f0-9]{40}$')


class ReleaseExpectation(NamedTuple):
    project: object = None
    pipeline: object = None
    sha: Optional[str] = None
    platform: Optional[str] = None


class ReleaseProducer(NamedTuple):
    project: object
    pipeline: object
    job: object

    def envelope(self, value, checksum):
        identity = dict(project_id=int(self.project), pipeline_id=int(self.pipeline), job_id=int(self.job))
        if any(value <= 0 for value in identity.values()):
            raise ValueError('invalid release producer identity')
        return dict(schema=1, **identity, source_sha=value['source_sha'],
                    platform=value['platform'], manifest_sha256=checksum)


class ReleaseBundle(NamedTuple):
    components: dict
    provenance: dict


def digest(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def assets(root):
    root = Path(root)
    names = (root / 'deploy/assets.list').read_text().splitlines()
    if len(names) != len(set(names)) or not names:
        raise ValueError('invalid deployment asset inventory')
    result = hashlib.sha256()
    for name in names:
        if not re.fullmatch(r'(?:deploy|ci|ci/jobs)/[a-zA-Z0-9_.-]+', name):
            raise ValueError('unsupported deployment asset path')
        path = root / name
        if path.is_symlink() or not path.is_file():
            raise ValueError('missing or unsafe deployment asset: ' + name)
        result.update((digest(path) + '  ' + name + '\n').encode())
    return result.hexdigest(), names


def manifest(path, root=None, platform=None):
    path = Path(path)
    lines = path.read_text().splitlines()
    if len(lines) != 9 or any(not re.fullmatch(r'[a-z_]+=[A-Za-z0-9_./:@-]+', line) for line in lines):
        raise ValueError('component manifest must contain nine canonical fields')
    value = dict(line.split('=', 1) for line in lines)
    if set(value) != FIELDS or value['schema'] != '2' or value['kind'] != 'current':
        raise ValueError('unknown, duplicate or missing component manifest field')
    if not SHA.fullmatch(value['source_sha']) or value['platform'] not in ('linux/amd64', 'linux/arm64'):
        raise ValueError('invalid release source/platform')
    if any(not DIGEST.fullmatch(value[key]) for key in COMPONENTS):
        raise ValueError('mutable or invalid component reference')
    if root is not None and value['assets_digest'] != assets(root)[0]:
        raise ValueError('deployment assets do not match the component manifest')
    if platform is not None and platform != value['platform']:
        raise ValueError('release platform does not match selected Engine')
    return value


def verify(root, *, expected=ReleaseExpectation()):
    root = Path(root)
    value = manifest(root / 'installer.env', root, expected.platform)
    envelope = json.loads((root / 'release.json').read_text())
    if set(envelope) != {'schema', 'project_id', 'pipeline_id', 'job_id', 'source_sha',
                         'platform', 'manifest_sha256'} or envelope['schema'] != 1:
        raise ValueError('invalid release provenance envelope')
    for key in ('project_id', 'pipeline_id', 'job_id'):
        if type(envelope[key]) is not int or envelope[key] <= 0:
            raise ValueError('invalid release producer identity')
    if envelope['manifest_sha256'] != digest(root / 'installer.env'):
        raise ValueError('release manifest checksum mismatch')
    if envelope['source_sha'] != value['source_sha'] or envelope['platform'] != value['platform']:
        raise ValueError('mixed release source/platform')
    for wanted, key in ((expected.project, 'project_id'), (expected.pipeline, 'pipeline_id'), (expected.sha, 'source_sha')):
        if wanted is not None and str(wanted) != str(envelope[key]):
            raise ValueError('foreign pipeline release: ' + key)
    return ReleaseBundle(value, envelope)


def release_member(member):
    # The producing runner's local account is not part of the release.
    member.uid = member.gid = 0
    member.uname = member.gname = ''
    return member


def package(root, component_manifest, output, producer):
    root, output = Path(root), Path(output)
    value = manifest(component_manifest, root)
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as temporary:
        bundle = Path(temporary) / 'release'
        (bundle / 'deploy').mkdir(parents=True)
        for name in assets(root)[1]:
            (bundle / name).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(root / name, bundle / name)
        shutil.copy2(component_manifest, bundle / 'installer.env')
        envelope = producer.envelope(value, digest(bundle / 'installer.env'))
        (bundle / 'release.json').write_text(json.dumps(envelope, sort_keys=True) + '\n')
        verify(bundle, expected=ReleaseExpectation(project=producer.project, pipeline=producer.pipeline, sha=value['source_sha']))
        with tarfile.open(output, 'w:gz') as archive:
            archive.add(bundle, arcname='release', filter=release_member)
    Path(str(output) + '.sha256').write_text(digest(output) + '  ' + output.name + '\n')


def sync_directory(path):
    directory = os.open(path, os.O_RDONLY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def atomic_bytes(path, data, mode=0o600):
    path = Path(path)
    fd, temporary = tempfile.mkstemp(prefix=path.name + '.', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            os.fchmod(stream.fileno(), mode)
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        sync_directory(path.parent)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def atomic_json(path, value, mode=0o600):
    atomic_bytes(path, (json.dumps(value, sort_keys=True) + '\n').encode(), mode)


def public_bootstrap(output, public_key_files):
    from public_release import ed25519_key_id

    keys = [Path(path).read_bytes() for path in public_key_files]
    if not 1 <= len(keys) <= 2 or len({ed25519_key_id(key) for key in keys}) != len(keys):
        raise ValueError('provide one or two distinct Ed25519 public keys')
    source = Path(__file__).with_name('public_release.py').read_bytes()
    anchors = tuple(key.hex() for key in keys)
    entrypoint = f"\n\nif __name__ == '__main__':\n    raise SystemExit(main(tuple(bytes.fromhex(key) for key in {anchors!r})))\n"
    with Path(output).open('xb') as stream:
        stream.write(b'#!/usr/bin/env python3\n' + source + entrypoint.encode('ascii'))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    sub.add_parser('buildkit-image')
    check = sub.add_parser('verify')
    check.add_argument('root', type=Path)
    check.add_argument('--project')
    check.add_argument('--pipeline')
    check.add_argument('--sha')
    component = sub.add_parser('component')
    component.add_argument('manifest', type=Path)
    component.add_argument('--root', type=Path, required=True)
    component.add_argument('--platform', required=True)
    build = sub.add_parser('package')
    for name in ('root', 'manifest', 'output', 'project', 'pipeline', 'job'):
        build.add_argument(name)
    bootstrap = sub.add_parser('public-bootstrap')
    bootstrap.add_argument('output', type=Path)
    bootstrap.add_argument('--public-key', action='append', type=Path, required=True, help='Pinned Ed25519 DER SPKI')
    public = sub.add_parser('public-package')
    public.add_argument('root', type=Path)
    public.add_argument('output', type=Path)
    for name in ('version', 'source-sha', 'platform'):
        public.add_argument('--' + name, required=True)
    public.add_argument('--images', type=Path, required=True, help='JSON object of four exact GHCR digest references')
    public.add_argument('--notices', type=Path, required=True, help='Qualified third-party notices for this platform')
    args = parser.parse_args()
    if args.command == 'buildkit-image':
        print(BUILDKIT_IMAGE)
    elif args.command == 'verify':
        verify(args.root, expected=ReleaseExpectation(project=args.project, pipeline=args.pipeline, sha=args.sha))
    elif args.command == 'component':
        manifest(args.manifest, args.root, args.platform)
    elif args.command == 'public-bootstrap':
        public_bootstrap(args.output, args.public_key)
    elif args.command == 'public-package':
        from public_bundle import public_package
        entry = public_package(args.root, args.output, args.version, args.source_sha, args.platform,
                               json.loads(args.images.read_bytes()), notices=args.notices.read_bytes())
        print(json.dumps(entry, sort_keys=True))
    else:
        package(args.root, args.manifest, args.output, ReleaseProducer(project=args.project, pipeline=args.pipeline, job=args.job))


if __name__ == '__main__':
    main()
