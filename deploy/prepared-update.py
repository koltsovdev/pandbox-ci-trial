#!/usr/bin/env python3
"""Prepared service update for an already initialized canonical installation."""
import argparse
import contextlib
import datetime
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit
import time

from release import ReleaseExpectation, COMPONENTS, atomic_json, assets, digest, manifest, verify
from coordination import deployment_lease, exclusive_lease_held, state_root
from desktop_binds import (DESKTOP_SOCKET_ALIAS, DOCKER_SOCKET, SocketAliasProof, canonical_source, desktop_source,
                           local_desktop, normalize_worker_binds)
from desktop_cpu import mac_physical_cpus, service_overrides
from update_engine import Engine
import systemd_pool
from update_diagnostics import (Refusal, CandidateFailure, CandidateBindingDrift, CommandFailure, HealthcheckFailure, ObservationFailure, pull_error_details, healthcheck_error, operation_id, release_identity, safe_failure, safe_failure_details, operation_summary, Diagnostics, diagnose)
from update_diagnostics import CandidateDeadlineFailure, DockerDeadlineExceeded, DockerCallTimeout
from update_diagnostics import readiness_events, readiness_versions, service_snapshot

ROOT = Path(__file__).resolve().parent.parent
REPORT = None
OUTDATED_PIPELINE_EXIT = 11


class OutdatedPipeline(Refusal):
    def __init__(self):
        super().__init__('outdated pipeline cannot overwrite a newer confirmed release', code='outdated_pipeline')


SERVICES = ('pandbox', 'tool-worker')
PROBE_VOLUME = 'pandbox-probe-ipc'
PROBE_MOUNT = '/var/lib/pandbox/ipc'
PROBE_SOCKET_KEY = 'PANDBOX_ENVIRONMENT_PROBE_SOCKET'
HISTORICAL_PROBE_SOCKET = '/var/lib/pandbox/diagnostics/environment-probe.sock'
PROBE_IMAGE_LABEL = 'io.pandbox.environment-probe-ipc'
RESOURCE_LABELS = ('managed', 'scope', 'owner', 'fence')
DEPLOY_HOLD = 'deploy-hold'
CUTOVER_LABEL = 'io.pandbox.install.cutover'
ROLLBACK_SECONDS = 120
PROBE_PREFLIGHT_SECONDS = 45
MIN_CANDIDATE_SECONDS = 45
MIN_READINESS_ATTEMPT_SECONDS = 20
READINESS_CHECK_SECONDS = 5
DOCKER_HEALTHCHECK_INTERVAL_SECONDS = 5
WORKER_HEARTBEAT_MAX_AGE_SECONDS = 30
RESOURCE_PREFIX = 'PANDBOX_RESOURCE_'
# Keep the schema-1 projection for retained releases. A marked application
# image has these defaults compiled in and must omit the old inputs.
FIXED_DEFAULTS_LABEL = 'io.pandbox.install.defaults'
FIXED_DEFAULTS_VERSION = 'v1'
MANAGER_IMAGE_DEFAULTS = ('PANDBOX_LISTEN_ADDR', 'PANDBOX_WEB_DIR')
LEGACY_INITIAL_OUTPUT_LIMIT = str(1 << 30)
RETIRED_ENVIRONMENT = {
    'pandbox': {
        'PANDBOX_COOKIE_SECURE': None,
        'PANDBOX_EXECUTION_OUTPUT_STORAGE_LIMIT_BYTES': '',
        'PANDBOX_TOOL_CATALOG_STALE_AFTER': '2h',
        'PANDBOX_TOOL_ARTIFACT_QUEUE': '64',
        'PANDBOX_MAX_CONCURRENT_EXECUTIONS': '100',
        'PANDBOX_RUNTIME_MAX_TERMINALS': '8',
        'PANDBOX_LIFECYCLE_WORKERS': '4',
        'PANDBOX_LIFECYCLE_QUEUE_ITEMS': '256',
        'PANDBOX_RUNTIME_SCROLLBACK_LINES': '10000',
        'PANDBOX_RUNTIME_CLIENT_QUEUE_BYTES': '2097152',
        'PANDBOX_RUNTIME_WORK_QUEUE_BYTES': '2097152',
        'PANDBOX_RUNTIME_WORK_QUEUE_ITEMS': '64',
        'PANDBOX_RUNTIME_LIVE_BACKLOG_BYTES': '2097152',
        'PANDBOX_RUNTIME_PARSER_REPLAY_BYTES': '4194304',
    },
    'tool-worker': {
        'PANDBOX_TOOL_ARTIFACT_QUEUE': '64',
        'PANDBOX_TOOL_REFRESH_INTERVAL': '1h',
        'PANDBOX_TOOL_POLL_INTERVAL': '1s',
        'PANDBOX_TOOL_BUILD_TIMEOUT': '20m',
        'PANDBOX_WORKSPACE_BUILD_CACHE': '',
    },
}
RETIRED_KEYS = set().union(*(env.keys() for env in RETIRED_ENVIRONMENT.values()))
ENVIRONMENT = {
    'GRAYLOG_ADDR', 'GRAYLOG_ENV', 'PANDBOX_PUBLIC_ORIGIN', 'PANDBOX_GITLAB_URL',
    'PANDBOX_CODEX_CATALOG_URL', 'PANDBOX_GITLAB_CLI_CATALOG_URL',
} | RETIRED_KEYS
OPTIONAL_LOGGING = {'GRAYLOG_TRANSPORT': 'udp', 'GRAYLOG_ENDPOINT': '', 'GRAYLOG_OUTBOX_DIR': '', 'PANDBOX_LOG_LEVEL': 'info'}
RELEASE_CONSTANTS = {
    PROBE_SOCKET_KEY: PROBE_MOUNT + '/probe/confirmation.sock',
}
MOUNTS = {
    '/run/pandbox-docker-config': 'PANDBOX_WORKER_DOCKER_CONFIG_DIR',
    '/var/lib/pandbox/buildx': 'PANDBOX_BUILDX_STATE_DIR',
    '/var/cache/pandbox': 'PANDBOX_TOOL_CACHE_DIR',
    '/var/tmp/pandbox': 'PANDBOX_TOOL_TMP_DIR',
}
WORKER_BINDS = (*MOUNTS, '/run/pandbox-worker', DOCKER_SOCKET)


def protected(path, directory=False):
    path = Path(path)
    role = 'installation_state' if directory else ('installation_metadata' if path.name == 'installation.json' else 'installation_input')
    try:
        info = path.lstat()
    except OSError as error:
        raise Refusal('cannot stat installation input: ' + str(path), code='protected_input_stat_failed', input_role=role) from error
    if stat.S_ISLNK(info.st_mode) or info.st_uid != os.getuid():
        raise Refusal('installation input has foreign ownership or is a symlink: ' + str(path), code='protected_input_identity_invalid', input_role=role)
    if directory:
        if not stat.S_ISDIR(info.st_mode) or info.st_mode & 0o022:
            raise Refusal('installation state is not a protected owner directory: ' + str(path), code='protected_directory_permissions', input_role=role)
    elif not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600:
        raise Refusal('installation input must be an owner file with mode 0600: ' + str(path), code='protected_file_permissions', input_role=role)


def read_json(path):
    protected(path)
    return json.loads(Path(path).read_text())


def stored_engine(state):
    context=read_json(state/'installation.json').get('docker_context')
    if not isinstance(context,str) or not re.fullmatch(r'[A-Za-z0-9_.-]+',context):
        raise Refusal('existing installation Docker context is missing or invalid')
    if os.environ.get('CI_JOB_NAME') in ('deploy:v1', 'deploy:v1:manual'):
        try:
            started = datetime.datetime.fromisoformat(os.environ['CI_JOB_STARTED_AT'].replace('Z', '+00:00'))
            script_seconds = json.loads((ROOT/'ci/job-policy.json').read_text())['script_seconds']
            if type(script_seconds) is not int or script_seconds <= 0:
                raise ValueError('invalid CI script deadline')
        except (KeyError, OSError, TypeError, ValueError) as error:
            raise Refusal('cannot establish the deployment job deadline', code='cutover_budget_exhausted') from error
        # The runner's script timeout includes checkout, admission and auth.
        # Leave time for the final receipt within that timeout.
        remaining = started.timestamp() + script_seconds - 10 - time.time()
        if remaining <= 0:
            raise Refusal('the deployment job deadline has expired', code='cutover_budget_exhausted')
        return Engine(context=context, deadline=time.monotonic() + min(540, remaining))
    return Engine(context=context)


def environment(container):
    result = {}
    for entry in container['Config'].get('Env', []):
        key, value = entry.split('=', 1)
        if key in result:
            raise Refusal('duplicate effective container setting: ' + key)
        result[key] = value
    return result


def installation_labels(installation):
    return {'io.pandbox.install.managed': 'true', 'io.pandbox.install.project': installation['project_name'],
            'io.pandbox.install.state': installation['state_dir'],
            'io.pandbox.install.attempt': installation['install_attempt_id']}


def observe(engine, installation, recovery=False, *, missing_mongo=False):
    project = installation['project_name']
    expected = installation_labels(installation)
    inventory = {}
    ids = engine.call(['ps', '-aq', '--filter', 'label=com.docker.compose.project=' + project]).split()
    for container_id in ids:
        item = engine.inspect('container', container_id)
        labels = item['Config'].get('Labels') or {}
        if any(labels.get(key) != value for key, value in expected.items()):
            raise Refusal('foreign resource in installation Compose project')
        service = labels.get('com.docker.compose.service')
        if service not in ('pandbox', 'tool-worker', 'mongo', 'docker-proxy', 'public-gateway') or service in inventory:
            raise Refusal('ambiguous installation service identity')
        inventory[service] = item
    required = ('mongo', 'docker-proxy') if recovery else (*SERVICES, 'mongo', 'docker-proxy')
    if missing_mongo:
        required = tuple(service for service in required if service != 'mongo')
    if not all(service in inventory for service in required):
        raise Refusal('required initialized installation resources are missing')
    for kind in ('network', 'volume'):
        values = engine.call([kind, 'ls', '-q', '--filter', 'label=com.docker.compose.project=' + project]).split()
        for value in values:
            item = engine.inspect(kind, value)
            labels = item.get('Labels') or {}
            if any(labels.get(key) != expected_value for key, expected_value in expected.items()):
                raise Refusal('foreign infrastructure ownership: ' + kind)
    return inventory


def metadata(state, engine):
    protected(state, directory=True)
    installation = read_json(state / 'installation.json')
    engine_id, platform = engine.identity()
    if (installation.get('manifest_version') != 4 or installation.get('install_stage') != 'complete'
            or not installation.get('installation_id')):
        raise Refusal('prepared update requires a completed initialized installation')
    if any(installation.get(key) != value for key, value in (
            ('engine_id', engine_id), ('platform', platform), ('docker_context', engine.context), ('state_dir', str(state)))):
        raise Refusal('installation Engine/context/platform/state identity mismatch')
    return installation


def unique_mount(item, target):
    matches = [value for value in item.get('Mounts', []) if value['Destination'] == target]
    if len(matches) != 1:
        raise Refusal('missing or ambiguous mount: ' + target)
    return matches[0]


def mount(item, target):
    observed = unique_mount(item, target)
    return {key: observed.get(key) for key in ('Type', 'Source', 'Destination', 'RW')}


def writable_volume_name(item, target):
    observed = unique_mount(item, target)
    name = observed.get('Name')
    if (observed.get('Type') != 'volume' or observed.get('RW') is not True or not isinstance(name, str)
            or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]*', name)):
        raise Refusal('expected a writable named volume: ' + target)
    return name


def fixed_defaults_environment(engine, installation, service, env, labels, image, saved=None, *, rendered=False):
    if FIXED_DEFAULTS_LABEL not in labels:
        return env
    if labels[FIXED_DEFAULTS_LABEL] != FIXED_DEFAULTS_VERSION or not image or engine is None:
        raise Refusal('unproven fixed installation defaults', code='unsupported_release_constant')
    # Cache positive proofs of immutable images only, within this invocation.
    verified = vars(engine).setdefault('_verified_fixed_defaults_images', {})
    if image not in verified:
        observed = engine.inspect('image', image)
        if (observed.get('Id') != image or
                (observed['Config'].get('Labels') or {}).get(FIXED_DEFAULTS_LABEL) != FIXED_DEFAULTS_VERSION):
            raise Refusal('unproven fixed installation defaults', code='unsupported_release_constant')
        verified[image] = environment(observed)
    retired = RETIRED_ENVIRONMENT[service]
    if RETIRED_KEYS.intersection(env):
        raise Refusal('fixed-default application exposes a retired setting', code='unsupported_configuration_drift')
    values = dict(retired)
    if service == 'pandbox':
        baked = {key: verified[image].get(key) for key in MANAGER_IMAGE_DEFAULTS}
        if not all(baked.values()) or any(key in env if rendered else env.get(key) != value
                                         for key, value in baked.items()):
            raise Refusal('unsupported Manager image default drift', code='unsupported_configuration_drift')
        env = dict(env, **baked)
        try:
            origin = urlsplit(installation['url'])
            host = origin.hostname
        except ValueError:
            raise Refusal('invalid installed origin', code='unsupported_configuration_drift') from None
        if (origin.scheme not in ('http', 'https') or not host or origin.username is not None
                or origin.path or origin.query or origin.fragment or '?' in installation['url'] or '#' in installation['url']):
            raise Refusal('invalid installed origin', code='unsupported_configuration_drift')
        values['PANDBOX_COOKIE_SECURE'] = 'true' if origin.scheme == 'https' else 'false'
    if saved is not None:
        for key, canonical in values.items():
            previous = saved.get(key)
            if key == 'PANDBOX_EXECUTION_OUTPUT_STORAGE_LIMIT_BYTES' and previous == LEGACY_INITIAL_OUTPUT_LIMIT:
                values[key] = previous
            elif previous != canonical:
                raise Refusal('unsupported retired installation setting: ' + key,
                              code='unsupported_configuration_drift')
    return dict(env, **values)


def observed_environment(engine, installation, service, item, saved=None):
    return fixed_defaults_environment(engine, installation, service, environment(item),
                                      item['Config'].get('Labels') or {}, item.get('Image'), saved)


def effective_settings(installation, inventory, worker_mounts=None, *, engine=None, saved=None):
    manager, worker = (inventory[service] for service in SERVICES)
    if worker_mounts is None:
        worker_mounts = {target: mount(worker, target) for target in WORKER_BINDS}
    for key, default in OPTIONAL_LOGGING.items():
        if environment(manager).get(key,default) != environment(worker).get(key,default):
            raise Refusal('manager/worker setting conflict: ' + key)
    values = {}
    for service in SERVICES:
        for key, value in observed_environment(engine, installation, service, inventory[service], saved).items():
            if key in OPTIONAL_LOGGING and value == OPTIONAL_LOGGING[key]:
                continue
            if key in ENVIRONMENT or key in OPTIONAL_LOGGING:
                if key in values and values[key] != value:
                    raise Refusal('manager/worker setting conflict: ' + key)
                values[key] = value
    if ENVIRONMENT - set(values):
        raise Refusal('missing effective installation settings: ' + ','.join(sorted(ENVIRONMENT - set(values))))
    for target, name in MOUNTS.items():
        value = worker_mounts[target]
        if value['Type'] != 'bind' or value['RW'] != (target != '/run/pandbox-docker-config'):
            raise Refusal('unsupported existing worker mount: ' + target)
        if not Path(value['Source']).is_dir():
            raise Refusal('existing worker mount source is unavailable: ' + value['Source'])
        values[name] = value['Source']
    key = mount(manager, '/run/secrets/pandbox_encryption_key')
    if key['Type'] != 'bind' or key['RW'] is not False:
        raise Refusal('encryption key must retain its existing read-only bind mount')
    try:
        info = Path(key['Source']).lstat()
    except OSError as error:
        raise Refusal('cannot stat existing encryption-key mount source: ' + key['Source']) from error
    if not stat.S_ISREG(info.st_mode) or stat.S_ISLNK(info.st_mode):
        raise Refusal('encryption-key mount source is not a regular file')
    if manager['Config'].get('User') not in ('65532', '65532:65532', 'nonroot'):
        raise Refusal('existing manager is not running with its canonical nonroot user')
    bindings = manager['HostConfig'].get('PortBindings', {}).get('8080/tcp')
    if not bindings or len(bindings) != 1:
        raise Refusal('ambiguous existing application port binding')
    values.update(PANDBOX_ENCRYPTION_KEY_FILE=key['Source'], PANDBOX_STATE_DIR=installation['state_dir'],
                  PANDBOX_ENGINE_ID=installation['engine_id'], PANDBOX_TOOL_PLATFORM=installation['platform'],
                  PANDBOX_DEPLOYMENT_OWNER=installation['project_name'],
                  PANDBOX_INSTALL_ATTEMPT=installation['install_attempt_id'],
                  PANDBOX_BIND_ADDRESS=bindings[0]['HostIp'], PANDBOX_PORT=bindings[0]['HostPort'])
    if not values.get('PANDBOX_PUBLIC_ORIGIN') or values['PANDBOX_PUBLIC_ORIGIN'] != installation['url']:
        raise Refusal('public origin conflicts with durable installation metadata')
    gateway = inventory.get('public-gateway')
    if gateway and not gateway['State'].get('Running'):
        raise Refusal('stopped public gateway makes effective TLS ownership ambiguous')
    ingress = 'managed' if gateway else ('edge' if installation['url'].startswith('https://') else 'local')
    if ingress == 'managed' and not installation['url'].startswith('https://'):
        raise Refusal('managed gateway conflicts with the installed public origin')
    for service in SERVICES:
        env = environment(inventory[service])
        if env.get('PANDBOX_ENGINE_ID') != installation['engine_id'] or env.get('PANDBOX_TOOL_PLATFORM') != installation['platform']:
            raise Refusal('effective Engine/platform configuration mismatch')
        if env.get('PANDBOX_MONGO_URI') != 'mongodb://mongo:27017/pandbox':
            raise Refusal('unsupported Mongo configuration drift')
    baseline = dict(key_mount=key, key_metadata=dict(uid=info.st_uid, gid=info.st_gid, mode=stat.S_IMODE(info.st_mode)),
                    manager_user=manager['Config']['User'], ingress=ingress,
                    infrastructure={name: item['Id'] for name, item in inventory.items() if name not in SERVICES},
                    worker_mounts=worker_mounts)
    return values, baseline


def original_config_input(path, initial_install=False):
    if initial_install and os.getuid()==0:
        # The canonical Linux installer has already validated this caller-owned
        # config before entering root operations. Keep its ownership intact.
        info=path.lstat()
        if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode)!=0o600:
            raise Refusal('original installer configuration must be a regular file with mode 0600')
    else:
        protected(path)


def install_worker_binds(state, source, initial_install=False):
    worker = state / 'worker'
    docker_config = source.get('docker_config_dir')
    if docker_config and initial_install:
        docker_config = str(Path(docker_config).resolve(strict=True))
    paths = {
        '/run/pandbox-docker-config': docker_config or str(worker / 'docker-config'),
        '/var/lib/pandbox/buildx': str(worker / 'buildx'),
        '/var/cache/pandbox': str(worker / 'cache'),
        '/var/tmp/pandbox': str(worker / 'tmp'),
        '/run/pandbox-worker': str(worker),
        DOCKER_SOCKET: DOCKER_SOCKET,
    }
    if any(not canonical_source(path) or desktop_source(path) for path in paths.values()):
        raise Refusal('installer worker bind inputs require canonical host paths', code='worker_bind_drift')
    return {target: dict(Source=path, Destination=target, Type='bind', RW=target != '/run/pandbox-docker-config')
            for target, path in paths.items()}


def capture(state, engine, config=None, overwrite=False, initial_install=False):
    installation = metadata(state, engine)
    inventory = observe(engine, installation)
    previous = read_json(state / 'applied-release.json')
    if previous.get('engine_id') != installation['engine_id'] or previous.get('docker_context') != engine.context:
        raise Refusal('applied release identity mismatch')
    provenance = dict(kind='observed_completed_installation', previous_input_digest=previous.get('config_digest'))
    source = {}
    if config is not None:
        original_config_input(config,initial_install)
        if digest(config) != previous.get('config_digest'):
            raise Refusal('original configuration hash does not match the installed release')
        source = json.loads(config.read_text())
        if source.get('project_name') != installation['project_name'] or source.get('state_dir') != str(state) or source.get('public_url') != installation['url']:
            raise Refusal('original configuration conflicts with installed identity')
        provenance.update(kind='original_configuration', original_input_digest=digest(config))
    raw_binds = {target: mount(inventory['tool-worker'], target) for target in WORKER_BINDS}
    # An installer can use a different native Unix socket on Linux. Only
    # Desktop needs the original host paths reconstructed after installation.
    prove_binds = ((initial_install and sys.platform == 'darwin')
                   or any(desktop_source(bind['Source']) for bind in raw_binds.values()))
    expected = install_worker_binds(state, source, initial_install) if prove_binds else raw_binds
    values, baseline = effective_settings(installation, inventory, worker_mounts=expected, engine=engine)
    settings = dict(schema=1, installation_id=installation['installation_id'], project=installation['project_name'],
                    engine=installation['engine_id'], context=engine.context, platform=installation['platform'],
                    compose=values, baseline=baseline, provenance=provenance)
    if prove_binds:
        images = {component: inventory[service]['Image'] for service, component in SERVICES_TO_COMPONENTS.items()}
        images['sandbox_base'] = environment(inventory['tool-worker'])['PANDBOX_SANDBOX_BASE_IMAGE']
        RuntimeBindObservation(engine, installation).normalize(inventory, settings, dict(root=str(ROOT), images=images))
    destination = state / 'settings.json'
    if destination.exists():
        existing = read_settings(state, installation)
        saved_volume = existing['baseline'].get('mongo_volume')
        if saved_volume is not None:
            if writable_volume_name(inventory['mongo'], '/data/db') != saved_volume:
                raise Refusal('the saved Mongo volume binding changed')
            baseline['mongo_volume'] = saved_volume
        if existing != settings and not overwrite:
            raise Refusal('persisted installation settings already exist and differ')
    if not destination.exists() or overwrite:
        atomic_json(destination, settings)
    return settings


def read_settings(state, installation):
    settings = read_json(state / 'settings.json')
    if settings.get('schema') != 1 or any(settings.get(key) != installation[installed] for key, installed in (
            ('installation_id', 'installation_id'), ('engine', 'engine_id'), ('context', 'docker_context'),
            ('platform', 'platform'), ('project', 'project_name'))):
        raise Refusal('saved installation settings have foreign identity')
    if any(settings['compose'].get(name) != installation[key] for name, key in (
            ('PANDBOX_STATE_DIR', 'state_dir'), ('PANDBOX_ENGINE_ID', 'engine_id'),
            ('PANDBOX_TOOL_PLATFORM', 'platform'), ('PANDBOX_DEPLOYMENT_OWNER', 'project_name'),
            ('PANDBOX_INSTALL_ATTEMPT', 'install_attempt_id'), ('PANDBOX_PUBLIC_ORIGIN', 'url'))):
        raise Refusal('saved Compose inputs have foreign installation identity')
    return settings


def load_settings(state, engine, installation, recovery=False, intent=None, release=None):
    settings = read_settings(state, installation)
    if recovery and intent and intent.get('failure_reason') == 'candidate_binding_drift':
        inventory = cutover_inventory(engine, installation, recovery=True)
        inventory = rollback_binding_snapshot(inventory, settings, intent)
    else:
        inventory = observe(engine, installation, recovery)
    inventory = runtime_bind_snapshot(engine, installation, settings, inventory,
                                      release, *recovery_releases(intent if recovery else None))
    validate_runtime(engine, installation, settings, recovery, inventory=inventory)
    return settings


def validate_runtime(engine, installation, settings, recovery=False, inventory=None):
    if inventory is None:
        inventory = observe(engine, installation, recovery)
    if not recovery:
        observed, baseline = effective_settings(installation, inventory, engine=engine, saved=settings['compose'])
        if observed != settings['compose'] or baseline != settings['baseline']:
            raise Refusal('existing configuration, infrastructure or encryption-key mount drifted')
        return inventory
    # A protected pending receipt authorizes application recreation, never
    # infrastructure adoption or reconstruction of missing settings/secrets.
    values, baseline = settings['compose'], settings['baseline']
    key = Path(baseline['key_mount']['Source'])
    try:
        info = key.lstat()
    except OSError as error:
        raise Refusal('cannot stat existing encryption-key mount source: ' + str(key)) from error
    if (not stat.S_ISREG(info.st_mode) or stat.S_ISLNK(info.st_mode)
            or dict(uid=info.st_uid, gid=info.st_gid, mode=stat.S_IMODE(info.st_mode)) != baseline['key_metadata']
            or values['PANDBOX_ENCRYPTION_KEY_FILE'] != str(key)):
        raise Refusal('existing encryption-key mount drifted')
    for target, name in MOUNTS.items():
        if values[name] != baseline['worker_mounts'][target]['Source'] or not Path(values[name]).is_dir():
            raise Refusal('existing worker mount source is unavailable: ' + values[name])
    if not Path(baseline['worker_mounts']['/run/pandbox-worker']['Source']).is_dir():
        raise Refusal('existing worker state mount source is unavailable')
    if {name: item['Id'] for name, item in inventory.items() if name not in SERVICES} != baseline['infrastructure']:
        raise Refusal('existing infrastructure drifted during recovery')
    gateway = inventory.get('public-gateway')
    if gateway and not gateway['State'].get('Running'):
        raise Refusal('stopped public gateway makes effective TLS ownership ambiguous')
    for service in SERVICES:
        if service not in inventory:
            continue
        item = inventory[service]
        env = observed_environment(engine, installation, service, item, values)
        if (any(env[name] != values[name] for name in ENVIRONMENT if name in env)
                or any(env.get(name,default) != values.get(name,default) for name,default in OPTIONAL_LOGGING.items())
                or env.get('PANDBOX_ENGINE_ID') != installation['engine_id']
                or env.get('PANDBOX_TOOL_PLATFORM') != installation['platform']
                or env.get('PANDBOX_MONGO_URI') != 'mongodb://mongo:27017/pandbox'):
            raise Refusal('existing application configuration drifted during recovery')
        if service == 'pandbox':
            bindings = item['HostConfig'].get('PortBindings', {}).get('8080/tcp')
            if (mount(item, '/run/secrets/pandbox_encryption_key') != baseline['key_mount']
                    or item['Config'].get('User') != baseline['manager_user']
                    or bindings != [dict(HostIp=values['PANDBOX_BIND_ADDRESS'], HostPort=values['PANDBOX_PORT'])]):
                raise Refusal('existing manager user, binding or encryption-key mount drifted')
        elif any(mount(item, target) != saved for target, saved in baseline['worker_mounts'].items()):
            raise Refusal('existing worker mount drifted during recovery')
    return inventory


def compose_environment(settings, release):
    # Never leak CI ownership or a caller's Compose overrides into production.
    env = {key: value for key, value in os.environ.items()
           if not key.startswith(('PANDBOX_', 'COMPOSE_', 'GRAYLOG_')) and key != 'DOCKER_HOST'}
    env.update(settings['compose'])
    # Retained private releases may still interpolate this observation in
    # compose.yaml. A failed measurement must surface during preflight.
    env['PANDBOX_MAC_PHYSICAL_CPUS'] = mac_physical_cpus()
    env.update(PANDBOX_APP_IMAGE=release['images']['manager'], PANDBOX_WORKER_IMAGE=release['images']['tool_worker'],
               PANDBOX_SANDBOX_BASE_IMAGE=release['images']['sandbox_base'])
    return env


def compose(engine, settings, release, args):
    command = ['compose', '--env-file', '/dev/null', '--project-name', settings['project'],
               '--file', str(Path(release['root']) / 'deploy/compose.yaml'), '--profile', 'tools']
    if release.get('kind') == 'public':
        command += ['--profile', 'managed-mongo', '--profile', 'managed-proxy']
    env = compose_environment(settings, release)
    generation = release.get('cutover_generation')
    # Installed public updaters compare every key in the base Compose
    # graph with the previous containers. Only add host data at launch.
    services = service_overrides(env['PANDBOX_MAC_PHYSICAL_CPUS'])
    for service, config in release.get('slice_overlay', {}).items():
        services.setdefault(service, {}).update(config)
    if (generation or services) and args[0] == 'up':
        with tempfile.TemporaryDirectory(prefix='pandbox-cutover-') as directory:
            overlay = Path(directory) / 'generation.json'
            if generation:
                for service in SERVICES:
                    services.setdefault(service, {})['labels'] = {CUTOVER_LABEL: generation}
            overlay.write_text(json.dumps({'services': services}))
            return engine.call([*command, '--file', str(overlay), *args], timeout=90, env=env)
    return engine.call(command + args, timeout=90, env=env)


def recovery_releases(intent):
    return (intent['previous'], intent['desired'], *intent.get('rejected', ())) if intent else ()


class RuntimeBindObservation:
    def __init__(self, engine, installation):
        self.engine = engine
        self.installation = installation
        self.socket = SocketAliasProof()
        self.rendered = {}
        self.settings = None

    def render_graphs(self, settings, releases):
        if self.settings is not settings:
            self.settings = settings
            self.rendered.clear()
        graphs = []
        for release in releases:
            path = release['root']
            if path not in self.rendered:
                self.rendered[path] = json.loads(compose(self.engine, settings, release, ['config', '--format', 'json']))
            graphs.append(self.rendered[path])
        return graphs

    def normalize(self, inventory, settings, *releases, verify_socket=True):
        if 'tool-worker' not in inventory:
            return inventory
        baseline = settings['baseline']
        worker = normalize_worker_binds(inventory['tool-worker'], baseline['worker_mounts'],
                                       lambda: self.render_graphs(settings, [release for release in releases if release]),
                                       lambda: local_desktop(self.engine, self.installation))
        if verify_socket and worker is not inventory['tool-worker']:
            self.verify_socket(inventory, settings)
        return dict(inventory, **{'tool-worker': worker}) if worker is not inventory['tool-worker'] else inventory

    def verify_socket(self, inventory, settings, *, fresh=False):
        worker = inventory['tool-worker']
        baseline = settings['baseline']
        actual = mount(worker, DOCKER_SOCKET)['Source']
        if actual != DESKTOP_SOCKET_ALIAS or actual == baseline['worker_mounts'][DOCKER_SOCKET]['Source']:
            return True
        return self.socket.verify(self.engine, self.installation, worker, inventory.get('docker-proxy', {}),
                                  baseline['infrastructure'].get('docker-proxy'), fresh=fresh)


def bind_observation(engine, installation):
    observation = getattr(engine, 'runtime_bind_observation', None)
    return observation if observation is not None else RuntimeBindObservation(engine, installation)


def runtime_bind_snapshot(engine, installation, settings, inventory, *releases, verify_socket=True):
    return bind_observation(engine, installation).normalize(inventory, settings, *releases, verify_socket=verify_socket)


def rendered_probe_volume(rendered, installation, retained=False):
    services = rendered['services']
    sockets = [services[service].get('environment', {}).get(PROBE_SOCKET_KEY) for service in SERVICES]
    mounts = [[mount for mount in services[service].get('volumes', []) if mount['target'] == PROBE_MOUNT]
              for service in SERVICES]
    volume = rendered.get('volumes', {}).get(PROBE_VOLUME)
    if not any(mounts) and volume is None:
        if sockets == [None, None] or retained and sockets == [HISTORICAL_PROBE_SOCKET] * len(SERVICES):
            return None  # Retained releases lack the worker check command.
    name = installation['project_name'] + '_' + PROBE_VOLUME
    labels = (volume or {}).get('labels') or {}
    if (sockets != [RELEASE_CONSTANTS[PROBE_SOCKET_KEY]] * len(SERVICES) or not volume
            or volume.get('name') != name or volume.get('external')
            or volume.get('driver', 'local') != 'local' or volume.get('driver_opts')
            or any(labels.get(key) != value for key, value in installation_labels(installation).items())
            or labels.get('io.pandbox.resource.managed') not in ('true', 'false')
            or any(not labels.get('io.pandbox.resource.' + key) for key in RESOURCE_LABELS)
            or any(len(items) != 1 or items[0].get('source') != PROBE_VOLUME
                   or items[0].get('type') != 'volume' or items[0].get('read_only')
                   or any((items[0].get('volume') or {}).get(option) for option in ('nocopy', 'subpath')) for items in mounts)):
        raise Refusal('unsupported confirmation IPC volume or socket configuration', code='unsupported_probe_ipc')
    return name


def verify_compose(engine, installation, settings, release, recovery=False, previous=None, retained=False, inventory=None):
    rendered = json.loads(compose(engine, settings, release, ['config', '--format', 'json']))
    existing = observe(engine, installation, recovery) if inventory is None else inventory
    reference = json.loads(compose(engine, settings, previous, ['config', '--format', 'json'])) if previous else None
    for service in SERVICES:
        desired = rendered['services'][service]
        saved = settings['compose']
        desired_env = fixed_defaults_environment(engine, installation, service, desired.get('environment', {}),
                                                 desired.get('labels', {}), release.get('images', {}).get(SERVICES_TO_COMPONENTS[service]), saved, rendered=True)
        if service in existing:
            actual = observed_environment(engine, installation, service, existing[service], saved)
        else:
            old = reference['services'][service]
            actual = fixed_defaults_environment(engine, installation, service, old['environment'],
                                                 old.get('labels', {}), previous.get('images', {}).get(SERVICES_TO_COMPONENTS[service]), saved, rendered=True)
        for key, value in desired_env.items():
            if key == 'PANDBOX_MAC_PHYSICAL_CPUS':
                # A host observation may change or be absent from an older release.
                if value != mac_physical_cpus():
                    raise Refusal('unexpected Mac CPU count in release Compose graph', code='unsupported_configuration_drift')
                continue
            if key == 'PANDBOX_SANDBOX_BASE_IMAGE':
                continue
            if key == 'PANDBOX_RESOURCE_LABELS':
                if value:
                    raise Refusal('temporary CI resource ownership reached production configuration')
                continue
            wanted = str(value).lower() if isinstance(value, bool) else str(value)
            if key in RELEASE_CONSTANTS:
                expected = RELEASE_CONSTANTS[key]
                allowed = (expected, HISTORICAL_PROBE_SOCKET) if key == PROBE_SOCKET_KEY else (expected,)
                if wanted not in (allowed if retained else (expected,)) or (key in actual and actual[key] not in allowed):
                    raise Refusal('unsupported release-owned configuration: ' + service + '/' + key,
                                  code='unsupported_release_constant')
                continue
            if wanted != actual.get(key, OPTIONAL_LOGGING.get(key)):
                raise Refusal('unsupported effective configuration drift: ' + service + '/' + key,
                              code='unsupported_configuration_drift')
        attached = sorted(existing.get(service, existing['mongo'])['NetworkSettings']['Networks'])
        networks = sorted(rendered['networks'][name]['name'] for name in desired['networks'])
        if attached != networks:
            raise Refusal('unsupported application network drift')
        if service == 'tool-worker':
            mounts = {item['target']: item for item in desired.get('volumes', [])}
            for target, observed in settings['baseline']['worker_mounts'].items():
                proposed = mounts.get(target, {})
                if (proposed.get('source') != observed['Source'] or proposed.get('type') != observed['Type']
                        or bool(proposed.get('read_only', False)) != (not observed['RW'])):
                    raise Refusal('unsupported worker mount drift: ' + target)
        else:
            key_name = 'pandbox_encryption_key'
            if rendered['secrets'][key_name]['file'] != settings['baseline']['key_mount']['Source']:
                raise Refusal('encryption-key source changed in release Compose graph')
            bindings = desired.get('ports', [])
            if len(bindings) != 1 or str(bindings[0].get('published')) != settings['compose']['PANDBOX_PORT'] or bindings[0].get('host_ip') != settings['compose']['PANDBOX_BIND_ADDRESS'] or bindings[0].get('target') != 8080:
                raise Refusal('unsupported public port/binding drift')
        if any(desired.get('labels', {}).get('io.pandbox.resource.' + key, expected) != expected
               for key, expected in (('managed', 'false'), ('scope', 'standalone'), ('owner', 'standalone'), ('fence', 'standalone'))):
            raise Refusal('temporary CI ownership on production services')
    volume = rendered_probe_volume(rendered, installation, retained)
    if volume is None and not retained and release.get('images'):
        worker = engine.inspect('image', release['images']['tool_worker'])
        if (worker['Config'].get('Labels') or {}).get(PROBE_IMAGE_LABEL) == 'true':
            raise Refusal('confirmation IPC is required by the candidate worker', code='unsupported_probe_ipc')
    return volume if release.get('confirmation_rpc', True) else None


def probe_preflight(engine, installation, settings, release, volume):
    if volume is None:
        return
    diagnose(engine, installation, release, 'preparation', 'confirmation_ipc_smoke', outcome='started')
    try:
        rendered = json.loads(compose(engine, settings, release, ['config', '--format', 'json']))
        if rendered_probe_volume(rendered, installation) != volume:
            raise Refusal('confirmation IPC volume changed during preflight')
        labels = dict(rendered['volumes'][PROBE_VOLUME]['labels'], **{
            'com.docker.compose.project': installation['project_name'], 'com.docker.compose.volume': PROBE_VOLUME})
        label_args = [arg for key, value in labels.items() for arg in ('--label', key + '=' + value)]
        engine.call(['volume', 'create', *label_args, volume], timeout=10)
        owned = engine.inspect('volume', volume)
        if (owned.get('Name') != volume or owned.get('Driver') != 'local' or owned.get('Options')
                or any((owned.get('Labels') or {}).get(key) != value for key, value in labels.items())):
            raise Refusal('confirmation IPC volume is not owned by this installation')
        if engine.deadline - time.monotonic() < 23:
            raise ObservationFailure('verification_budget_exhausted')
        helper = engine.call(['create', '--pull=never', '--network=none', '--user', '65532:65532',
                              *[arg for key, value in installation_labels(installation).items()
                                for arg in ('--label', key + '=' + value)],
                              '--mount', 'type=volume,source=' + volume + ',target=' + PROBE_MOUNT,
                              '--env', POOL_CHECK_ENV, '--env', 'PANDBOX_UPDATE_SLICE_CHECK=1',
                              '--entrypoint', '/app/pandbox', release['images']['manager'],
                              'environment-probe', 'smoke'], timeout=10).strip()
        if not re.fullmatch('[a-f0-9]{64}', helper):
            raise Refusal('confirmation IPC smoke returned an invalid container identity')
        try:
            engine.call(['start', '--attach', helper], timeout=8)
        finally:
            engine.call(['rm', '--force', helper], timeout=5)
    except Refusal as error:
        diagnose(engine, installation, release, 'preparation', 'confirmation_ipc_smoke', outcome='failed',
                 reason='probe_socket_smoke_failed', details=safe_failure_details(error))
        raise Refusal('confirmation IPC smoke failed before cutover', code='probe_socket_smoke_failed') from error
    diagnose(engine, installation, release, 'preparation', 'confirmation_ipc_smoke', outcome='passed')


# A Manager image with this label runs sandboxes inside one shared resource
# pool. Sandboxes of an older release run outside it and cannot be moved, so
# the first update to such a release requires every room to be closed.
POOL_IMAGE_LABEL = 'io.pandbox.sandbox-pool'
POOL_CHECK_ENV = 'PANDBOX_UPDATE_ROOM_CHECK=1'
# Sessions of this owner are the Manager's own environment confirmation
# (session.EnvironmentProbeOwner), not rooms: a later Manager removes the
# abandoned ones.
PROBE_OWNER = 'internal-environment-probe'
OPEN_ROOMS = ('''const d=db.getSiblingDB("pandbox");
print(JSON.stringify(d.getCollection("sessions").find({status:{$ne:"deleted"},owner_id:{$ne:"''' + PROBE_OWNER + '''"}},
  {_id:1}).limit(1).maxTimeMS(2000).hasNext()));''')
# One-off tool installer sessions that clear the Codex auth projection.
AUTH_CLEANUP_PREFIX = 'auth-cleanup-'
ROOMS_OPEN_CODE, ROOMS_UNCONFIRMED_CODE = 'open_rooms', 'rooms_unconfirmed'
ROOMS_OPEN = ('Please close all rooms, wait for tool preparation to finish and retry the update: '
              'this release runs every sandbox in one shared resource pool.')
ROOMS_UNCONFIRMED = ('Open rooms could not be checked before the update to the shared sandbox pool; '
                     'make sure the installation is running and retry the update.')
ROOM_FORMAT = ('{"id":{{json .ID}},"state":{{json .State}},"role":{{json (.Label "io.pandbox.role")}},'
               '"confirmation":{{json (.Label "io.pandbox.environment-confirmation")}},'
               '"session":{{json (.Label "io.pandbox.session-id")}},"unit":{{json (.Label "io.pandbox.tool-unit-attempt")}}}')


def pool_transition(engine, previous_images, desired_images, installation):
    def labels(images):
        return engine.inspect('image', images['manager'])['Config'].get('Labels') or {}
    desired = labels(desired_images)
    if desired.get(POOL_IMAGE_LABEL) != 'true':
        return False
    previous = labels(previous_images)
    if previous.get(POOL_IMAGE_LABEL) != 'true':
        return True
    # The previous release may support a slice without having mounted one,
    # for example on a smaller Engine. Check what was actually in use.
    if (desired.get(systemd_pool.LABEL) != 'true' or not systemd_pool.local_systemd()
            or engine.call(['info', '--format', '{{.CgroupDriver}}']).strip() != 'systemd'):
        return False
    manager = observe(engine, installation, recovery=True).get('pandbox', {})
    return not systemd_pool.mounted(manager)


def open_rooms(engine, installation, mongo_id):
    """Whether a room is open, and the installation's sandbox containers; login, Codex and system helpers are not rooms."""
    sessions = json.loads(engine.call(['exec', mongo_id, 'mongosh', '--quiet', '--norc', '--eval', OPEN_ROOMS],
                                      timeout=10).strip().splitlines()[-1])
    if not isinstance(sessions, bool):
        raise ValueError('unrecognized room check')
    containers = []
    for line in engine.call(['ps', '-a', '--no-trunc', '--filter', 'label=io.pandbox.managed=true',
                             '--filter', 'label=io.pandbox.installation-id=' + installation['installation_id'],
                             '--format', ROOM_FORMAT], timeout=10).splitlines():
        item = json.loads(line)
        # Only releases from 26 November to 5 December 2026 set this label,
        # on environment confirmation workspaces: leftovers, not rooms.
        if item['confirmation'] == 'true':
            continue
        if item['role'] in ('workspace', 'service') or (item['state'] == 'running' and (
                item['unit'] or (item['role'] == 'tool-installer' and not item['session'].startswith(AUTH_CLEANUP_PREFIX)))):
            containers.append(item['id'])
    return sessions, containers


def require_closed_rooms(engine, installation, mongo_id, *, failure=Refusal):
    try:
        sessions, containers = open_rooms(engine, installation, mongo_id)
    except (Refusal, ValueError, KeyError, IndexError, TypeError, AttributeError) as error:
        raise failure(ROOMS_UNCONFIRMED, code=ROOMS_UNCONFIRMED_CODE) from error
    if sessions or containers:
        raise failure(ROOMS_OPEN, code=ROOMS_OPEN_CODE)


def verify_live_probe(inventory, volume, services=SERVICES):
    if volume is None:
        return
    for service in services:
        item = inventory[service]
        mounts = [value for value in item.get('Mounts', []) if value['Destination'] == PROBE_MOUNT]
        if (environment(item).get(PROBE_SOCKET_KEY) != RELEASE_CONSTANTS[PROBE_SOCKET_KEY]
                or len(mounts) != 1 or mounts[0].get('Type') != 'volume'
                or mounts[0].get('Name') != volume or mounts[0].get('RW') is not True):
            raise CandidateFailure('running confirmation IPC mount drifted for ' + service, code='probe_ipc_mount_drift')


def copy_release(root, state, name):
    destination = state / 'releases' / name
    if destination.exists():
        if destination.is_symlink() or assets(destination)[0] != assets(root)[0]:
            raise Refusal('protected deployment asset copy is corrupted')
        if (Path(root)/'installer.env').exists() and digest(destination/'installer.env') != digest(Path(root)/'installer.env'):
            raise Refusal('protected release manifest copy is corrupted')
    else:
        temporary = destination.with_name(name + '.pending')
        if temporary.exists():
            shutil.rmtree(temporary)
        temporary.mkdir(parents=True, mode=0o700)
        for relative in assets(root)[1]:
            target = temporary / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(Path(root) / relative, target)
        for relative in ('installer.env', 'release.json'):
            source = Path(root) / relative
            if source.exists():
                shutil.copy2(source, temporary / relative)
        os.replace(temporary, destination)
    return str(destination)


def release_images(engine, value, installation=None, producer=None, *, prefer_local=False):
    images = {}
    for component in COMPONENTS:
        ref = value[component]
        report = getattr(engine, 'diagnostics', None)
        event = dict(phase='preparation', check='image_pull', component=component, image_ref=ref,
                     source_sha=value['source_sha'], platform=value['platform'],
                     docker_context=getattr(engine, 'context', None), attempt=1,
                     deployment_job_id=int(os.environ['CI_JOB_ID']) if os.environ.get('CI_JOB_ID', '').isdecimal() else None,
                     installation_id=(installation or {}).get('installation_id'),
                     engine_id=(installation or {}).get('engine_id'),
                     producer={key: (producer or {}).get(key) for key in ('project_id', 'pipeline_id', 'job_id')})
        started = time.monotonic()
        if report is not None:
            report.record(**event, outcome='started')
        try:
            if prefer_local:
                try:
                    engine.inspect('image', ref)
                except CommandFailure:
                    engine.call(['pull', '--platform', value['platform'], ref], timeout=180)
            else:
                engine.call(['pull', '--platform', value['platform'], ref], timeout=180)
        except Refusal as failure:
            details = dict(getattr(failure, 'details', {}))
            details.setdefault('category', 'pull_observation_unavailable')
            details.setdefault('error_type', type(failure).__name__)
            event.update(outcome='failed' if isinstance(failure, CommandFailure) else 'indeterminate',
                         duration_seconds=round(time.monotonic()-started, 3), details=details)
            if report is not None:
                report.record(**event)
            # Keep useful evidence even if the optional artifact sink fails.
            try:
                print(json.dumps(dict(event='deployment_image_pull_failed', **event)), file=sys.stderr)
            except (OSError, ValueError):
                pass
            raise
        if report is not None:
            report.record(**event, outcome='passed', duration_seconds=round(time.monotonic()-started, 3))
        item = engine.inspect('image', ref)
        if item['Os'] + '/' + item['Architecture'] != value['platform'] or ref not in item.get('RepoDigests', []):
            raise Refusal('candidate component platform/digest mismatch: ' + component)
        labels = item['Config'].get('Labels') or {}
        revision_label = 'org.opencontainers.image.revision'
        # Legacy releases stamped the base. A stable base is bound by the
        # manifest digest and its exact prerequisite, regardless of release SHA.
        revision_required = component in ('manager', 'tool_worker') or (
            component == 'sandbox_base' and revision_label in labels)
        if revision_required and labels.get(revision_label) != value['source_sha']:
            raise Refusal('candidate component source mismatch: ' + component)
        images[component] = item['Id']
        if component == 'manager' and item['Config'].get('User') not in ('65532', '65532:65532', 'nonroot'):
            raise Refusal('candidate manager must retain its canonical nonroot user')
    runtime = engine.inspect('image', value['sandbox_base'])
    if runtime['Config']['Labels'].get('io.pandbox.dependencies.base') != value['sandbox_prerequisites']:
        raise Refusal('candidate runtime prerequisite mismatch')
    return images


def baseline_release(engine, installation, settings, root):
    inventory = observe(engine, installation)
    values = environment(inventory['pandbox'])
    base = engine.inspect('image', values['PANDBOX_SANDBOX_BASE_IMAGE'])
    worker_base=environment(inventory['tool-worker']).get('PANDBOX_SANDBOX_BASE_IMAGE')
    if not worker_base or engine.inspect('image',worker_base)['Id']!=base['Id']:
        raise Refusal('previous manager/worker runtime image identities differ')
    prerequisite = base['Config']['Labels'].get('io.pandbox.dependencies.base')
    if not prerequisite:
        raise Refusal('previous runtime prerequisite identity is missing')
    images = dict(manager=inventory['pandbox']['Image'], tool_worker=inventory['tool-worker']['Image'],
                  sandbox_base=base['Id'], sandbox_prerequisites=engine.inspect('image', prerequisite)['Id'])
    labels = {key: engine.inspect('image', images[key])['Config']['Labels'] for key in SERVICES_TO_COMPONENTS.values()}
    revisions = {key: value.get('org.opencontainers.image.revision') for key, value in labels.items()}
    if len(set(revisions.values())) != 1 or not re.fullmatch(r'[a-f0-9]{40}', revisions['manager'] or ''):
        raise Refusal('previous manager/worker binary source identity is ambiguous')
    for service,binary in (('pandbox','/app/pandbox'),('tool-worker','/usr/local/bin/pandbox-tool-worker')):
        if service == 'tool-worker' and service_ready(inventory[service], images['tool_worker'], running=False):
            continue  # The retained worker image supplies the stopped service's identity.
        version=json.loads(engine.call(['exec',inventory[service]['Id'],binary,'version','--output=json']))
        if version.get('revision')!=revisions['manager']:
            raise Refusal('previous binary revision does not match its effective image')
    return dict(images=images, source_sha=revisions['manager'], pipeline_id=0,
                # A source baseline uses the candidate graph, but its older
                # binaries may predate the confirmation readiness command.
                confirmation_rpc=labels['tool_worker'].get(PROBE_IMAGE_LABEL) == 'true',
                assets_digest=assets(root)[0],
                root=copy_release(root, Path(installation['state_dir']), 'source-baseline-' + revisions['manager'] + '-' + assets(root)[0][:16]))


SERVICES_TO_COMPONENTS = {'pandbox': 'manager', 'tool-worker': 'tool_worker'}


def assert_cutover_authority(engine, installation):
    for path, fd in getattr(engine, 'operation_locks', {}).items():
        if not exclusive_lease_held(fd, path):
            raise Refusal('the deployment or installation lock was lost', code='cutover_lock_lost')
    try:
        identity = engine.identity()
    except (Refusal, TypeError, ValueError) as error:
        raise Refusal('the cutover Docker Engine could not be observed', code='cutover_engine_unproven') from error
    if identity != (installation['engine_id'], installation['platform']):
        raise Refusal('the cutover selected another Docker Engine', code='cutover_engine_unproven')


def cutover_inventory(engine, installation, recovery=False):
    assert_cutover_authority(engine, installation)
    try:
        return observe(engine, installation, recovery)
    except (Refusal, KeyError, ValueError) as error:
        raise Refusal('the cutover container inventory could not be proven', code='candidate_identity_unproven') from error


def candidate_container_id(inventory, release, intent, service):
    generation = intent.get('candidate_generation')
    item = inventory.get(service)
    if (not generation or not item or not item.get('Id') or item['Image'] != release['images'][SERVICES_TO_COMPONENTS[service]]
            or (item['Config'].get('Labels') or {}).get(CUTOVER_LABEL) != generation):
        raise Refusal('the cutover cannot prove its candidate container: ' + service, code='candidate_identity_unproven')
    return item['Id']


def candidate_container_ids(inventory, release, intent):
    return {service: candidate_container_id(inventory, release, intent, service) for service in SERVICES}


def require_candidate(inventory, release, intent):
    if candidate_container_ids(inventory, release, intent) != intent.get('candidate_containers'):
        raise Refusal('a candidate container changed after cutover', code='candidate_identity_unproven')


def pending_candidates(inventory, intent, restoring=False):
    candidates = {}
    saved = intent.get('candidate_containers', {})
    previous = intent.get('previous_containers', {})
    generation = intent['candidate_generation']
    for service, component in SERVICES_TO_COMPONENTS.items():
        item = inventory.get(service)
        if item is None:
            if service not in saved or restoring:
                continue
        else:
            label = (item['Config'].get('Labels') or {}).get(CUTOVER_LABEL)
            previous_image = intent['previous']['images'][component]
            if restoring and label is None and item['Image'] == previous_image:
                continue  # The rolling-back phase already authorized recreating the old service.
            if label == generation or item['Id'] == saved.get(service):
                identity = candidate_container_id(inventory, intent['desired'], intent, service)
                if identity == saved.get(service, identity):
                    candidates[service] = identity
                    continue
            elif item['Id'] == previous.get(service) and (restoring or service not in saved):
                if item['Image'] == previous_image or any(item['Image'] == record['images'][component]
                                                          for record in intent.get('rejected', [])):
                    continue
        raise Refusal('the pending operation cannot prove its container: ' + service,
                      code='candidate_identity_unproven')
    return candidates


def expected_bindings(settings):
    values = settings['compose']
    return [dict(HostIp=values['PANDBOX_BIND_ADDRESS'], HostPort=values['PANDBOX_PORT'])]


def verified_binding_snapshot(inventory, settings):
    manager = inventory['pandbox']
    expected = expected_bindings(settings)
    bindings = manager['HostConfig'].get('PortBindings') or {}
    if bindings.get('8080/tcp') == expected:
        return inventory, False
    # Use the expected port solely to re-verify the other fields. The observed
    # container snapshot, including its actual bindings, stays intact.
    host = dict(manager['HostConfig'], PortBindings={**bindings, '8080/tcp': expected})
    return dict(inventory, pandbox=dict(manager, HostConfig=host)), True


def rollback_binding_snapshot(inventory, settings, intent):
    manager = inventory.get('pandbox')
    if (intent.get('failure_reason') == 'candidate_binding_drift' and manager
            and manager['Id'] == intent.get('candidate_containers', {}).get('pandbox')):
        candidate_container_id(inventory, intent['desired'], intent, 'pandbox')
        candidate_services = tuple(service for service in SERVICES if service in inventory and
                                   inventory[service]['Id'] == intent['candidate_containers'].get(service))
        for service in candidate_services:
            candidate_container_id(inventory, intent['desired'], intent, service)
        verify_live_probe(inventory, intent.get('candidate_probe_volume'), candidate_services)
        return verified_binding_snapshot(inventory, settings)[0]
    return inventory


def verify_runtime_snapshot(installation, settings, inventory, release, candidate=None, probe_volume=None, *, engine=None):
    checked, binding_drift = inventory, False
    if candidate:
        require_candidate(inventory, release, candidate)
        checked, binding_drift = verified_binding_snapshot(inventory, settings)
    try:
        actual_settings, baseline = effective_settings(installation, checked, engine=engine, saved=settings['compose'])
        if 'mongo_volume' in settings['baseline']:
            baseline['mongo_volume'] = writable_volume_name(checked['mongo'], '/data/db')
        if release.get('kind') == 'public':
            identity = mount(checked['pandbox'], '/var/lib/pandbox/public-release')
            source = str(Path(installation['state_dir'])/'public/manager')
            allowed = {source}
            if engine is not None and local_desktop(engine, installation):
                allowed.add('/host_mnt' + source)
            if identity.get('Source') not in allowed or identity.get('Type') != 'bind' or identity.get('RW') is not False:
                raise Refusal('the live public Manager identity mount changed')
        if baseline != settings['baseline'] or actual_settings != settings['compose']:
            raise Refusal('update changed infrastructure, manager user or a protected mount')
    except Refusal as failure:
        if candidate:
            raise CandidateFailure('the identified candidate runtime configuration changed',
                                   code='candidate_runtime_drift') from failure
        raise
    if binding_drift:
        verify_live_probe(inventory, probe_volume)
        raise CandidateBindingDrift()


def service_ready(item, image, running=True):
    state = item['State']
    if item['Image'] != image or state.get('Restarting'):
        return False
    if not running:
        return not state.get('Running') and state.get('Status') in ('created', 'exited')
    return state.get('Running') and state.get('Health', {}).get('Status') == 'healthy'


def verify_candidate_crash_loop(manager):
    if manager['State'].get('Restarting') and manager.get('RestartCount', 0) >= 3:
        raise CandidateFailure('the candidate Manager is repeatedly restarting', code='candidate_not_ready')


def recheck_candidate_readiness(engine, installation, settings, release, intent, failure, probe_volume,
                                snapshot):
    try:
        inventory = snapshot()
        verify_runtime_snapshot(installation, settings, inventory, release, intent, probe_volume, engine=engine)
    except Refusal as observation:
        return observation
    if any(not service_ready(inventory[service], release['images'][component])
           for service, component in SERVICES_TO_COMPONENTS.items()):
        return CandidateFailure('the identified candidate became unready during verification', code='candidate_not_ready')
    return failure


def observation_timeout_reason(error):
    while error is not None:
        category = getattr(error, 'details', {}).get('category')
        if (isinstance(error, DockerDeadlineExceeded)
                or isinstance(error, ObservationFailure) and category == 'verification_budget_exhausted'):
            return 'cutover_budget_exhausted'
        if isinstance(error, DockerCallTimeout) or isinstance(error, ObservationFailure) and category == 'docker_exec_timeout':
            if getattr(error, 'full_step_budget', None) is False:
                return 'cutover_budget_exhausted'
            return 'cutover_observation_timed_out'
        error = error.__cause__
    return None


def observation_timed_out(error):
    return observation_timeout_reason(error) is not None


def worker_heartbeat_ready(engine, worker):
    # A fresh file left by the previous container cannot establish new-worker
    # readiness. Use the same 30-second health window and the Engine start time.
    try:
        # Docker emits RFC3339Nano. Python 3.9 on macOS accepts at most six
        # fractional digits; normalize precision without changing the strict
        # comparison against an integer-second worker heartbeat.
        started_at=re.sub(r'(\.\d{6})\d+(?=Z$)',r'\1',worker['State']['StartedAt'])
        started=datetime.datetime.fromisoformat(started_at.replace('Z','+00:00')).timestamp()
    except (KeyError, TypeError, ValueError):
        return None  # A heartbeat cannot be attributed without a start time.
    raw=engine.call(['exec',worker['Id'],'/bin/sh','-c','cat /run/pandbox-worker/heartbeat; date +%s'])
    fields = raw.split()
    initializing = fields[:1] == ['initializing']
    if initializing:
        fields = fields[1:]
    try:
        beat, now = map(int, fields)
    except ValueError:
        return False
    fresh = beat > started and 0 <= now - beat < WORKER_HEARTBEAT_MAX_AGE_SECONDS
    if initializing and fresh:
        return None  # This container is alive and still initializing the builder.
    return fresh


def deploy_hold(state):
    path = state/'worker'/DEPLOY_HOLD
    try:
        path.lstat()
    except FileNotFoundError:
        return None
    marker = read_json(path)
    if not isinstance(marker, str) or not re.fullmatch('[a-f0-9]{24}', marker):
        raise Refusal('invalid deploy hold marker')
    return marker


def ensure_deploy_hold(state, intent):
    marker = deploy_hold(state)
    expected = operation_id(intent)
    if marker is None or superseded_deploy_hold(intent, marker):
        protected(state/'worker', directory=True)
        atomic_json(state/'worker'/DEPLOY_HOLD, expected)
    elif marker != expected:
        raise Refusal('deploy hold belongs to another operation')
    return expected


def superseded_deploy_hold(intent, marker):
    return marker is not None and intent['phase'] == 'prepared' and intent.get('superseded_hold') == marker


def clear_deploy_hold(state, intent):
    marker = deploy_hold(state)
    if marker is None:
        return
    receipt = read_json(state/'deployment.json')
    saved = receipt.get('update') or {}
    target = {'committed': 'desired', 'rolled_back': 'previous', 'restored': 'previous'}.get(saved.get('phase'))
    if (not target or operation_id(saved) != marker or operation_id(intent) != marker
            or receipt.get('current') != saved[target]):
        raise Refusal('deploy hold lacks its verified terminal outcome')
    (state/'worker'/DEPLOY_HOLD).unlink()


def verify_worker_hold(engine, worker, hold_id, deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise ObservationFailure('verification_budget_exhausted')
    # This executes inside the exact worker after its state mount was verified.
    script = ('test -d /run/pandbox-worker; file=/run/pandbox-worker/deploy-hold; '
              'if [ -e "$file" ] || [ -L "$file" ]; then cat "$file"; fi')
    raw = engine.call(['exec', worker['Id'], '/bin/sh', '-ceu', script], timeout=min(5, remaining)).strip()
    expected = json.dumps(hold_id) if hold_id else ''
    if raw != expected:
        raise Refusal('running worker deploy hold does not match the active operation', code='worker_deploy_hold_drift')


def verify_running(engine, installation, settings, release, seconds=90, phase='candidate', intent=None,
                   probe_volume=None, hold_id=None):
    verification_started = time.monotonic()
    deadline = min(engine.deadline, verification_started + seconds)
    reporting = getattr(engine, 'diagnostics', None) is not None
    since = time.time() - 30  # Include starts/restarts just before verification.
    versions = readiness_versions(engine, deadline) if reporting else {}
    waiting_for = 'service_health_and_image_identity'
    last_details = dict(category='services_not_ready')
    last_healthcheck = None
    attempt = 0
    observed = {}
    candidate = (intent if intent and intent.get('phase') == 'submitted' and intent.get('candidate_generation')
                 and release == intent['desired'] else None)
    track_persistent_failure = phase == 'recovery' and candidate is not None
    failure_since = {}
    persistent_failures = []
    # Leave room for the three five-second gates and their inventory reads.
    latest_attempt = deadline - MIN_READINESS_ATTEMPT_SECONDS if candidate else deadline
    worker_stopped = (phase in ('rollback', 'recovery') and intent and release == intent['previous']
                      and intent.get('previous_worker', {}).get('running') is False)
    started = verification_started
    binds = bind_observation(engine, installation)

    def snapshot():
        raw = cutover_inventory(engine, installation)
        if candidate:
            require_candidate(raw, release, candidate)
        return binds.normalize(raw, settings, release, verify_socket=False), raw

    def report_attempt(outcome, **details):
        nonlocal since
        if not reporting:
            return
        until = time.time()
        events = readiness_events(engine, observed, since, until, deadline)
        since = until
        diagnose(engine, installation, release, phase, waiting_for, intent, outcome=outcome,
                 observed=observed, attempt=attempt, duration_seconds=round(time.monotonic()-started, 3),
                 container_events=events, **versions, **details)

    while time.monotonic() < latest_attempt:
        attempt += 1
        started = time.monotonic()
        observed = {}
        readiness_failures = {}
        waiting_for = 'service_health_and_image_identity'
        try:
            with bounded_deadline(engine, deadline if candidate else engine.deadline):
                inventory, raw = snapshot()
                observed = service_snapshot(inventory)
                verify_runtime_snapshot(installation, settings, inventory, release, candidate, probe_volume, engine=engine)
                manager = inventory['pandbox']
                if candidate:
                    verify_candidate_crash_loop(manager)
                if track_persistent_failure:
                    for service in SERVICES:
                        state = inventory[service]['State']
                        started_at = state.get('StartedAt')
                        if isinstance(started_at, str) and started_at and state.get('Health', {}).get('Status') == 'unhealthy':
                            readiness_failures[service, 'docker_unhealthy', started_at] = DOCKER_HEALTHCHECK_INTERVAL_SECONDS
                services_ready = all(service_ready(inventory[service], release['images'][component],
                                     running=not (service == 'tool-worker' and worker_stopped))
                                     for service, component in SERVICES_TO_COMPONENTS.items())
                socket_ready = False
                if services_ready:
                    with bounded_deadline(engine, deadline):
                        socket_ready = binds.verify_socket(raw, settings, fresh=True)
                if services_ready and socket_ready:
                    verify_live_probe(inventory, probe_volume)
                    if not worker_stopped and (hold_id or probe_volume):
                        waiting_for = 'worker_deploy_hold'
                        verify_worker_hold(engine, inventory['tool-worker'], hold_id, deadline)
                    waiting_for = 'worker_heartbeat_after_start'
                    worker = inventory['tool-worker']
                    try:
                        heartbeat = worker_stopped or worker_heartbeat_ready(engine, worker)
                        if track_persistent_failure and heartbeat is False and worker['State'].get('Running'):
                            readiness_failures['tool-worker', 'worker_heartbeat_not_ready',
                                               worker['State'].get('StartedAt')] = WORKER_HEARTBEAT_MAX_AGE_SECONDS
                    except Refusal as failure:
                        if candidate and (observation_timed_out(failure) or time.monotonic() >= deadline):
                            raise
                        state = engine.inspect('container', inventory['tool-worker']['Id'])['State']
                        if state.get('Running') and not state.get('Restarting'):
                            raise
                        heartbeat = False
                    if heartbeat:
                        for service, binary in (('pandbox', '/app/pandbox'), ('tool-worker', '/usr/local/bin/pandbox-tool-worker')):
                            if service == 'tool-worker' and worker_stopped:
                                continue
                            waiting_for = 'binary_identity_' + service
                            version = json.loads(engine.call(['exec', inventory[service]['Id'], binary, 'version', '--output=json']))
                            if version.get('revision') != release['source_sha']:
                                raise CandidateFailure('running binary revision mismatch: ' + service)
                        waiting_for = 'installation_identity'
                        identity = json.loads(engine.call(['exec', inventory['pandbox']['Id'], '/app/pandbox', 'auth', 'bootstrap-status', '--output', 'json']))
                        if identity.get('installation_id') != installation['installation_id'] or identity.get('setup_state') != 'active' or identity.get('username') != installation.get('username'):
                            raise CandidateFailure('running installation identity/administrator mismatch')
                        waiting_for = 'manager_healthcheck'
                        # This is Docker's existing production healthcheck: a fresh
                        # HTTP /ready request inside the exact verified manager.
                        remaining = deadline - time.monotonic()
                        if remaining <= 0:
                            raise ObservationFailure('verification_budget_exhausted')
                        with bounded_deadline(engine, deadline):
                            try:
                                engine.call(['exec', manager['Id'], '/app/pandbox', 'healthcheck'],
                                            timeout=READINESS_CHECK_SECONDS)
                                if probe_volume and not worker_stopped:
                                    waiting_for = 'environment_confirmation_rpc'
                                    check_worker_probe(engine, inventory['tool-worker'])
                            except (DockerCallTimeout, ObservationFailure) as failure:
                                if candidate and getattr(failure, 'full_step_budget', False) and observation_timed_out(failure):
                                    raise CandidateDeadlineFailure(cause=failure, readiness_failed=True)
                                raise
                        confirmed, raw_confirmed = snapshot()
                        observed = service_snapshot(confirmed)
                        verify_runtime_snapshot(installation, settings, confirmed, release, candidate, probe_volume, engine=engine)
                        if (mount(raw_confirmed['tool-worker'], DOCKER_SOCKET) != mount(raw['tool-worker'], DOCKER_SOCKET)
                            or any(confirmed[service]['Id'] != inventory[service]['Id'] or
                               confirmed[service]['State'].get('StartedAt') != inventory[service]['State'].get('StartedAt') or
                               not service_ready(confirmed[service], release['images'][component],
                                                 running=not (service == 'tool-worker' and worker_stopped))
                               for service, component in SERVICES_TO_COMPONENTS.items())):
                            if candidate:
                                raise CandidateFailure('the identified candidate restarted or became unready during verification',
                                                       code='candidate_not_ready')
                            raise Refusal('service identity changed during readiness observation')
                        verify_live_probe(confirmed, probe_volume)
                        report_attempt('passed', exit_status=0)
                        return confirmed
                    else:
                        last_details = dict(category='worker_heartbeat_not_ready')
                elif services_ready:
                    waiting_for = 'worker_socket_engine'
                    last_details = dict(category='worker_socket_not_ready')
                else:
                    last_details = dict(category='services_not_ready')
        except HealthcheckFailure as failure:
            last_details = failure.details
            last_healthcheck = failure.details
        except Refusal as failure:
            if candidate and isinstance(failure, (ObservationFailure, CommandFailure)) and not observation_timed_out(failure) \
                    and time.monotonic() < deadline:
                with bounded_deadline(engine, deadline):
                    failure = recheck_candidate_readiness(engine, installation, settings, release, intent, failure,
                                                          probe_volume, lambda: snapshot()[0])
            if candidate and not isinstance(failure, CandidateDeadlineFailure) and observation_timed_out(failure):
                failure = CandidateDeadlineFailure(cause=failure)
            report_attempt('failed' if isinstance(failure, CandidateFailure) else 'indeterminate',
                           reason=safe_failure(failure), details=getattr(failure, 'details', {}))
            raise failure
        if track_persistent_failure:
            # Count only consecutive observations of the same process and symptom.
            observed_at = time.monotonic()
            failure_since = {key: failure_since.get(key, observed_at) for key in readiness_failures}
            persistent_failures = [dict(service=key[0], check=key[1]) for key, interval in readiness_failures.items()
                                   if observed_at - failure_since[key] >= interval]
        report_attempt('waiting', details=last_details)
        time.sleep(min(1, max(0, deadline-time.monotonic())))
    last_details = last_healthcheck or last_details
    if persistent_failures:
        last_details = dict(last_details, category='candidate_not_ready', persistent_failures=persistent_failures)
    message = ('release readiness verification failed at ' + waiting_for + ': ' + last_details['category'] +
               (' HTTP ' + str(last_details['http_status']) if 'http_status' in last_details else ''))
    if candidate:
        if not attempt:
            last_details = dict(category='verification_budget_exhausted')
            message = 'candidate readiness budget exhausted before the first attempt'
        failure = CandidateDeadlineFailure(message, readiness_failed=bool(last_healthcheck or persistent_failures))
    else:
        failure = CandidateFailure(message, code='candidate_not_ready')
    failure.details = last_details
    started = verification_started
    report_attempt('failed', details=last_details, reason=safe_failure(failure))
    raise failure


def verify_candidate_running(engine, installation, settings, intent, probe_volume, hold_id, phase='candidate'):
    desired = intent['desired']
    verify_running(engine, installation, settings, desired, phase=phase, intent=intent,
                   probe_volume=probe_volume, hold_id=hold_id)
    assert_cutover_authority(engine, installation)


def check_worker_probe(engine, worker):
    try:
        engine.call(['exec', '--user', '65532:65532', worker['Id'],
                     '/usr/local/bin/pandbox-tool-worker', 'environment-probe', 'check'],
                    timeout=READINESS_CHECK_SECONDS)
    except CommandFailure as error:
        raise CandidateFailure('running worker cannot reach confirmation RPC', code='probe_rpc_unavailable') from error


SLICE_UNAVAILABLE = 'could not verify the systemd sandbox slice'
SLICE_UNAVAILABLE_CODE = 'sandbox_slice_unavailable'
SLICE_ERRORS = (KeyError, TypeError, OSError, ValueError, subprocess.SubprocessError)


def candidate_slice(engine, installation, release, *, apply):
    """The candidate's slice overlay, or None when its Manager uses no slice.

    Every systemctl call shares the Engine deadline, so the preparation stays
    inside the candidate budget and leaves the rollback reserve alone.
    """
    if not systemd_pool.local_systemd():
        return None
    if manager_labels(engine.inspect('image', release['images']['manager'])).get(systemd_pool.LABEL) != 'true':
        return None
    if not apply:
        # The lock and the Engine identity hold before the slice is read. The
        # cutover asserts them itself after its stop, before it applies.
        assert_cutover_authority(engine, installation)
    info = json.loads(engine.call(['info', '--format', '{{json .}}']))
    if not isinstance(info, dict):
        raise ValueError('the Engine information is not an object')
    return systemd_pool.prepare(installation['installation_id'], info, apply=apply, deadline=engine.deadline)


def manager_labels(image):
    """The Manager image labels. Only absent or null labels mean none.

    Another shape is no answer to whether the slice is used, so it is a
    refusal and never taken for a Manager without the slice.
    """
    config = image.get('Config') if isinstance(image, dict) else None
    if not isinstance(config, dict):
        raise ValueError('the Manager image configuration is not an object')
    labels = config.get('Labels')
    if labels is None:
        return {}
    if not isinstance(labels, dict):
        raise ValueError('the Manager image labels are not an object')
    return labels


def check_candidate_slice(engine, installation, release):
    """Before the cutover is submitted: the same decision, without changes.

    Nothing is stopped yet, so a refusal leaves the running release alone.
    """
    try:
        candidate_slice(engine, installation, release, apply=False)
    except systemd_pool.BusySlice as error:
        raise Refusal(ROOMS_OPEN, code=ROOMS_OPEN_CODE) from error
    except SLICE_ERRORS as error:
        raise Refusal(SLICE_UNAVAILABLE, code=SLICE_UNAVAILABLE_CODE) from error


def apply_candidate_slice(engine, installation, release):
    """After the confirmed stop: prepare the slice, or return the previous release.

    A room may have started since the check. Every failure here is a
    candidate failure, and running out of the candidate budget is its
    deadline failure, so the rollback restarts the previous services.
    """
    try:
        return candidate_slice(engine, installation, release, apply=True)
    except systemd_pool.BusySlice as error:
        raise CandidateFailure(ROOMS_OPEN, code=ROOMS_OPEN_CODE) from error
    except systemd_pool.SystemctlError as error:
        if error.reason == 'deadline':
            raise CandidateDeadlineFailure(cause=error) from error
        raise CandidateFailure(SLICE_UNAVAILABLE, code=SLICE_UNAVAILABLE_CODE) from error
    except Refusal as failure:
        if observation_timed_out(failure):
            raise CandidateDeadlineFailure(cause=failure) from failure
        raise CandidateFailure(SLICE_UNAVAILABLE, code=SLICE_UNAVAILABLE_CODE) from failure
    except SLICE_ERRORS as error:
        raise CandidateFailure(SLICE_UNAVAILABLE, code=SLICE_UNAVAILABLE_CODE) from error


def replace_services(engine, installation, settings, release, *, before_start=None):
    assert_cutover_authority(engine, installation)
    if release.get('restore_slice'):
        release = dict(release, slice_overlay=systemd_pool.bindings(installation['installation_id']))
    compose(engine, settings, release, ['stop', '--timeout', '20', *SERVICES])
    candidate = release.get('cutover_generation')
    try:
        for service, item in observe(engine, installation, recovery=True).items():
            if service in SERVICES and item['State'].get('Running'):
                raise Refusal('existing mutation owner did not stop: ' + service)
        assert_cutover_authority(engine, installation)
    except Refusal as failure:
        if candidate and observation_timed_out(failure):
            raise CandidateDeadlineFailure() from failure
        raise
    # The stop and the authority are confirmed. Write the slice only now,
    # before the start is dispatched, so no room can start in between.
    if candidate and not release.get('restore_slice'):
        overlay = apply_candidate_slice(engine, installation, release)
        if overlay is not None:
            release = dict(release, slice_overlay=overlay)
        # The stop, the authority and a slow but successful preparation can
        # leave too little time to start and check the candidate, also without
        # a slice. verify_running needs more than this margin for its first
        # attempt, so return the previous release instead.
        if engine.deadline - time.monotonic() <= MIN_READINESS_ATTEMPT_SECONDS:
            raise CandidateDeadlineFailure()
    up = ['up', '-d', '--no-build', '--no-deps']
    if before_start is not None:
        before_start()
    if release.get('keep_worker_stopped'):
        compose(engine, settings, release, ['up', '--no-start', '--no-build', '--no-deps', 'tool-worker'])
        assert_cutover_authority(engine, installation)
        compose(engine, settings, release, [*up, 'pandbox'])
    else:
        try:
            compose(engine, settings, release, [*up, *SERVICES])
        except DockerDeadlineExceeded as failure:
            # Stop returned successfully and up was never dispatched.
            if candidate:
                raise CandidateDeadlineFailure() from failure
            raise


@contextlib.contextmanager
def bounded_deadline(engine, deadline):
    original = engine.deadline
    engine.deadline = min(original, deadline)
    try:
        yield
    finally:
        engine.deadline = original


def require_cutover_time(candidate_deadline, minimum=0):
    remaining = candidate_deadline - time.monotonic()
    if remaining <= 0 or remaining < minimum:
        raise Refusal('insufficient deployment time for cutover and its rollback reserve', code='cutover_budget_exhausted')


def record_cutover_failure(state, engine, receipt, failure, outcome='indeterminate'):
    intent = receipt['update']
    intent.update(outcome=outcome, reason=safe_failure(failure))
    intent.pop('running_release', None)
    lock_path = state / 'install.lock'
    lock_fd = getattr(engine, 'operation_locks', {}).get(lock_path)
    if lock_fd is None or exclusive_lease_held(lock_fd, lock_path):
        atomic_json(state / 'deployment.json', receipt)
        return
    # A replacement lock authorizes only a journal annotation, never another
    # Docker mutation. Leave any newer or concurrently owned receipt alone.
    try:
        with os.fdopen(os.open(lock_path, os.O_RDWR | os.O_NOFOLLOW), 'rb') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if not exclusive_lease_held(lock.fileno(), lock_path):
                return
            saved = read_json(state / 'deployment.json')
            pending = saved.get('update') or {}
            fields = ('installation_id', 'started_at', 'phase', 'candidate_generation', 'candidate_containers')
            if (saved.get('engine') != receipt.get('engine') or not pending
                    or any(pending.get(field) != intent.get(field) for field in fields)):
                return
            pending.update(outcome=outcome, reason=intent['reason'])
            pending.pop('running_release', None)
            atomic_json(state / 'deployment.json', saved)
    except (OSError, Refusal, ValueError):
        pass  # Diagnostics still records the lost lock.


def validate_record(state, record, platform):
    root=Path(record['root'])
    if (root.is_symlink() or root.parent != state/'releases' or not root.is_dir()
            or assets(root)[0] != record.get('assets_digest')
            or set(record.get('images',{})) != set(COMPONENTS)
            or any(not re.fullmatch(r'sha256:[a-f0-9]{64}',image) for image in record['images'].values())
            or not re.fullmatch(r'[a-f0-9]{40}',record.get('source_sha',''))):
        raise Refusal('protected effective release identity/assets are invalid')
    if record.get('manifest_sha256'):
        value,_=verify(root, expected=ReleaseExpectation(project=record['project_id'], pipeline=record['pipeline_id'], sha=record['source_sha'], platform=platform))
        if digest(root/'installer.env')!=record['manifest_sha256'] or record['refs']!={key:value[key] for key in COMPONENTS}:
            raise Refusal('protected effective release manifest is invalid')


def update(state, engine, root, expected_project=None, expected_pipeline=None, expected_sha=None):
    installation = metadata(state, engine)
    engine.runtime_bind_observation = RuntimeBindObservation(engine, installation)
    receipt_path = state / 'deployment.json'
    receipt = read_json(receipt_path) if receipt_path.exists() else dict(schema=1, installation_id=installation['installation_id'], engine=installation['engine_id'], current=None, rollback=None, update=None)
    if receipt.get('schema') != 1 or receipt.get('installation_id') != installation['installation_id'] or receipt.get('engine') != installation['engine_id']:
        raise Refusal('foreign deployment receipt')
    if (receipt.get('current') or {}).get('kind') == 'public':
        raise Refusal('use the saved public installer for this installation')
    pending = receipt.get('update')
    for record in (receipt.get('current'),receipt.get('rollback')):
        if record:validate_record(state,record,installation['platform'])
    if pending and pending.get('phase') not in PHASES:
        raise Refusal('unknown prepared update phase')
    recovering = bool(pending and pending['phase'] not in ('committed','rolled_back',ABANDONED))
    abandoned = bool(pending and pending['phase'] == ABANDONED)
    marker = deploy_hold(state)
    if marker is not None:
        if pending is None or (marker != operation_id(pending) and not superseded_deploy_hold(pending, marker)):
            raise Refusal('deploy hold belongs to another operation')
        if pending['phase'] in ('committed', 'rolled_back'):
            clear_deploy_hold(state, pending)
    if recovering or abandoned:
        for record in (pending['previous'],pending['desired'],*pending.get('rejected',[])):validate_record(state,record,installation['platform'])
        if pending.get('installation_id') != installation['installation_id']:
            raise Refusal('pending update belongs to another installation')
    report = getattr(engine, 'diagnostics', None)
    if report is not None and pending:
        report.remember(pending)
    submitted = recovering and pending['phase'] == 'submitted' and pending.get('candidate_generation')
    expected = ReleaseExpectation(project=expected_project, pipeline=expected_pipeline, sha=expected_sha,
                                  platform=installation['platform'])
    current = receipt['current']
    value = envelope = None
    if not recovering and not abandoned and current is None:
        # Before the first update, the installer has settings but no prepared
        # receipt. The verified incoming graph still declares the same binds.
        value, envelope = verify(root, expected=expected)
        current = dict(root=str(root), images={component: value[component] for component in COMPONENTS})
    settings = (read_settings(state, installation) if submitted else
                load_settings(state, engine, installation, recovery=recovering or abandoned, intent=pending,
                              release=current))
    rejected = None
    if recovering and pending['phase'] == 'rolling_back':
        # Saved identities authorize reconciliation, independently of whatever
        # candidate invoked this corrected updater. Never relabel the old intent.
        rejected = pending['desired']
        if previous_incompatibility(engine, installation, settings, pending) is not None:
            # Restarting it again cannot succeed: it refuses the stored data.
            raise Refusal('rollback could not be verified; ' + INCOMPATIBLE_HINT)
        rollback(state, engine, installation, settings, receipt,
                 'interrupted rollback recovered; candidate remains rejected', recovery=True)
        recovering = False
        settings = load_settings(state, engine, installation, release=receipt['current'])
    if value is None:
        value, envelope = verify(root, expected=expected)
    if rejected and (rejected.get('manifest_sha256') == digest(root/'installer.env')
                     and rejected.get('pipeline_id') == envelope['pipeline_id']
                     and rejected.get('project_id') == envelope['project_id']):
        raise Refusal('rolled_back: interrupted rollback recovered; candidate remains rejected')
    if abandoned:
        # Only another candidate: neither a rejected one nor the previous
        # release, which refuses the stored data.
        manifest_digest = digest(root/'installer.env')
        if manifest_digest in rejected_manifests(pending):
            raise Refusal('candidate remains rejected; the previous release refuses the stored data, install another release')
        if pending['previous'].get('manifest_sha256') == manifest_digest or pending['previous'].get('source_sha') == value['source_sha']:
            raise Refusal('the previous release refuses the stored data; install another release')
    if recovering:
        desired = pending['desired']
        if (desired.get('manifest_sha256') != digest(root/'installer.env')
                or desired.get('pipeline_id') != envelope['pipeline_id']
                or desired.get('project_id') != envelope['project_id']):
            raise Refusal('pending update must be reconciled with its original release')
    if not recovering and not abandoned:
        manager = observe(engine,installation)['pandbox']
        owner = json.loads(engine.call(['exec',manager['Id'],'/app/pandbox','auth','bootstrap-status','--output','json']))
        if owner.get('setup_state') != 'active' or owner.get('installation_id') != installation['installation_id'] or owner.get('username') != installation.get('username'):
            raise Refusal('prepared update requires the existing initialized administrator')
    current = pending['previous'] if recovering or abandoned else receipt['current'] or baseline_release(engine, installation, settings, root)
    remaining = None
    if abandoned:
        # No running Manager is required: every container left must belong
        # to the installation and to a release the abandoned intent names.
        remaining = observe_operation(engine, installation, settings, pending)
    elif not recovering:
        observed=observe(engine,installation)
        if any(observed[service]['Image'] != current['images'][component] for service,component in SERVICES_TO_COMPONENTS.items()):
            raise Refusal('running release changed outside the prepared update receipt')
    if current.get('pipeline_id', 0) > envelope['pipeline_id']:
        raise OutdatedPipeline()
    if submitted:
        if recover_submitted(state, engine, installation, settings, receipt):
            return 'updated'
    elif recovering:
        inventory = observe_operation(engine, installation, settings, pending)
        probe_volume = verify_compose(engine, installation, settings, desired, recovery=True, previous=current)
        # Lost acknowledgement: commit an already verified exact release.
        if all(service in inventory for service in SERVICES):
            try:
                hold_id = ensure_deploy_hold(state, pending)
                verify_running(engine, installation, settings, desired, phase='recovery', intent=pending,
                               probe_volume=probe_volume, hold_id=hold_id)
                return commit_cutover(state, engine, installation, receipt, phase='recovery')
            except CandidateFailure:
                observe_operation(engine, installation, settings, pending)
    images = release_images(engine, value, installation=installation, producer=envelope)
    if engine.inspect('image',images['manager'])['Config'].get('User') != settings['baseline']['manager_user']:
        raise Refusal('candidate manager changes the existing container user')
    desired = dict(images=images, refs={key: value[key] for key in COMPONENTS}, source_sha=value['source_sha'],
                   assets_digest=value['assets_digest'],
                   pipeline_id=envelope['pipeline_id'], project_id=envelope['project_id'],
                   manifest_sha256=digest(root / 'installer.env'),
                   root=copy_release(root, state, digest(root / 'installer.env')))
    probe_volume = verify_compose(engine, installation, settings, desired,
                                  recovery=recovering or abandoned, previous=current if recovering or abandoned else None)
    if recovering and pending['desired'] != desired:
        raise Refusal('pending update must be reconciled with its original release')
    if current.get('manifest_sha256') == desired['manifest_sha256']:
        verify_running(engine, installation, settings, desired, probe_volume=probe_volume)
        return 'already_current'
    candidate_deadline = engine.deadline - ROLLBACK_SECONDS
    require_cutover_time(candidate_deadline)
    # The old release is still running. Give preflight a separate, bounded
    # window, then ensure that the whole rollback reserve still fits.
    with bounded_deadline(engine, time.monotonic() + PROBE_PREFLIGHT_SECONDS):
        probe_preflight(engine, installation, settings, desired, probe_volume)
    rooms_closed = None
    if not abandoned and pool_transition(engine, current['images'], desired['images'], installation):
        # The first check refuses plainly while the previous writers still
        # run. A retry of a submitted cutover may find them stopped: it only
        # rechecks after the stop, where any failure, also of finding Mongo,
        # returns the previous release.
        mongo_id = None
        if not (recovering and pending['phase'] == 'submitted'):
            mongo_id = observe(engine, installation, recovery=True)['mongo']['Id']
            require_closed_rooms(engine, installation, mongo_id)

        def rooms_closed():
            try:
                identity = mongo_id or observe(engine, installation, recovery=True)['mongo']['Id']
            except (Refusal, KeyError) as error:
                raise CandidateFailure(ROOMS_UNCONFIRMED, code=ROOMS_UNCONFIRMED_CODE) from error
            require_closed_rooms(engine, installation, identity, failure=CandidateFailure)
    # Compose stop itself allows 20 seconds before up and the first inventory.
    require_cutover_time(candidate_deadline, MIN_CANDIDATE_SECONDS)
    intent = pending if recovering else dict(schema=1, installation_id=installation['installation_id'], phase='prepared',
                                            previous=current, desired=desired, started_at=time.time())
    if not recovering and not abandoned:
        with bounded_deadline(engine, candidate_deadline):
            inventory = cutover_inventory(engine, installation)
            if any(inventory[service]['Image'] != current['images'][component]
                   for service, component in SERVICES_TO_COMPONENTS.items()):
                raise Refusal('the previous release changed before the cutover', code='candidate_identity_unproven')
            inventory = runtime_bind_snapshot(engine, installation, settings, inventory, current)
            validate_runtime(engine, installation, settings, inventory=inventory)
            intent['previous_containers'] = {service: inventory[service]['Id'] for service in SERVICES}
            intent['previous_slice'] = systemd_pool.mounted(inventory['pandbox'])
            worker = inventory['tool-worker']
            intent['previous_worker'] = dict(container_id=worker['Id'],
                                             running=bool(worker['State'].get('Running') or worker['State'].get('Restarting')))
    if abandoned:
        # The previous release stays incompatible. A rejected candidate's
        # manifest stays rejected; its record (and images) only while a
        # remaining container runs them.
        present = {item['Image'] for service, item in remaining.items() if service in SERVICES}
        intent['previous_containers'] = {service: remaining[service]['Id'] for service in SERVICES if service in remaining}
        intent.update(incompatible_previous=pending['incompatible_previous'], rejected_manifests=rejected_manifests(pending),
                      rejected=[record for record in (*pending.get('rejected', []), pending['desired'])
                                if any(image in present for image in record['images'].values())])
        if marker is not None:
            # Carry the hold continuously into the corrected prepared intent.
            # If interrupted here, its first repeat can replace the old ID.
            intent['superseded_hold'] = marker
    if not (recovering and pending['phase'] == 'submitted'):
        # A new cutover decides on the slice before anything is recorded or
        # stopped. A resumed one may already have stopped the services: it
        # prepares the slice only after the stop, inside the cutover.
        with bounded_deadline(engine, candidate_deadline):
            check_candidate_slice(engine, installation, desired)
    require_cutover_time(candidate_deadline, MIN_CANDIDATE_SECONDS)
    if not recovering and pending:
        receipt['history'] = (receipt.get('history', []) + [operation_summary(pending, protected_journal=True)])[-8:]
    receipt.update(current=current,update=intent)
    atomic_json(receipt_path, receipt)
    hold_id = ensure_deploy_hold(state, intent)
    if report is not None:
        report.remember(intent)
    diagnose(engine, installation, desired, 'candidate', 'service_cutover', intent, outcome='started')
    require_cutover_time(candidate_deadline, MIN_CANDIDATE_SECONDS)
    # A partial retry may leave the existing candidate containers untouched.
    # Keep their generation and pinned IDs until this operation is verified.
    if not submitted:
        intent['candidate_generation'] = secrets.token_hex(16)
        intent.pop('candidate_containers', None)
    intent.update(phase='submitted', candidate_probe_volume=probe_volume)
    for key in ('outcome', 'reason', 'failure_reason', 'running_release'):
        intent.pop(key, None)
    atomic_json(receipt_path, receipt)
    cutover_started = time.monotonic()
    cutover_completed = False
    try:
        with bounded_deadline(engine, candidate_deadline):
            replace_services(engine, installation, settings, dict(desired, cutover_generation=intent['candidate_generation']),
                             **(dict(before_start=rooms_closed) if rooms_closed else {}))
            cutover_completed = True
            inventory = cutover_inventory(engine, installation)
            confirmed_ids = candidate_container_ids(inventory, desired, intent)
            if any(confirmed_ids.get(service) != container_id
                   for service, container_id in intent.get('candidate_containers', {}).items()):
                raise Refusal('a candidate container changed during resumed cutover', code='candidate_identity_unproven')
            intent['candidate_containers'] = confirmed_ids
            atomic_json(receipt_path, receipt)
            verify_candidate_running(engine, installation, settings, intent, probe_volume, hold_id)
    except (CandidateFailure, CommandFailure) as failure:
        # A completed failed command is not proof of its side effects. Require
        # the original Engine and only previous/candidate owned services first.
        if isinstance(failure, CommandFailure):
            diagnose(engine, installation, desired, 'candidate', 'service_cutover', intent,
                     outcome='failed', reason=safe_failure(failure), details=getattr(failure, 'details', {}),
                     attempt=1, duration_seconds=round(time.monotonic()-cutover_started, 3))
        rollback_candidate(state, engine, installation, settings, receipt, failure)
    except Refusal as failure:
        if cutover_completed and observation_timed_out(failure):
            rollback_candidate(state, engine, installation, settings, receipt, CandidateDeadlineFailure(cause=failure))
        if not cutover_completed and failure.code == 'prepared_update_refused':
            failure.code = 'cutover_mutation_unconfirmed'
        record_cutover_failure(state, engine, receipt, failure)
        if report is None or 'candidate' not in report.value['failures']:
            diagnose(engine, installation, desired, 'candidate', 'service_cutover', intent,
                     outcome='indeterminate', reason=safe_failure(failure), details=getattr(failure, 'details', {}),
                     attempt=1, duration_seconds=round(time.monotonic()-cutover_started, 3))
        elif report is not None:
            report.remember(intent)
        raise
    return commit_cutover(state, engine, installation, receipt)


def recover_submitted(state, engine, installation, settings, receipt):
    intent = receipt['update']
    desired = intent['desired']
    proven = None
    try:
        inventory = cutover_inventory(engine, installation, recovery=True)
        candidates = pending_candidates(inventory, intent)
        if len(candidates) != len(SERVICES):
            observe_operation(engine, installation, settings, intent, candidate_evidence='submitted',
                              inventory=inventory, classify_binding=True)
            require_cutover_time(engine.deadline - ROLLBACK_SECONDS, MIN_CANDIDATE_SECONDS)
            return False
        proven = candidates
        checked, binding_drift = verified_binding_snapshot(inventory, settings)
        with bounded_deadline(engine, engine.deadline - ROLLBACK_SECONDS):
            checked = runtime_bind_snapshot(engine, installation, settings, checked, *recovery_releases(intent),
                                            verify_socket=False)
        validate_runtime(engine, installation, settings, recovery=True, inventory=checked)
        if binding_drift:
            verify_live_probe(inventory, intent.get('candidate_probe_volume'))
            raise CandidateBindingDrift()
        verify_candidate_crash_loop(inventory['pandbox'])
        with bounded_deadline(engine, engine.deadline - ROLLBACK_SECONDS):
            require_cutover_time(engine.deadline, MIN_READINESS_ATTEMPT_SECONDS)
            probe_volume = verify_compose(engine, installation, settings, desired, recovery=True,
                                          previous=intent['previous'], inventory=inventory)
            assert_cutover_authority(engine, installation)
            if intent.get('candidate_containers') != candidates:
                intent['candidate_containers'] = candidates
                atomic_json(state/'deployment.json', receipt)
            hold_id = ensure_deploy_hold(state, intent)
            verify_candidate_running(engine, installation, settings, intent, probe_volume, hold_id, phase='recovery')
    except Refusal as failure:
        candidate_failed = (failure.readiness_failed if isinstance(failure, CandidateDeadlineFailure)
                            else isinstance(failure, CandidateFailure))
        # The outer deadline is restored. The full reserve must pay for both
        # re-proving ownership and restoring the previous release.
        if candidate_failed and engine.deadline - time.monotonic() >= ROLLBACK_SECONDS:
            if proven:
                intent['candidate_containers'] = proven
            rollback_candidate(state, engine, installation, settings, receipt, failure)
        failure = submitted_recovery_refusal(failure, candidate_failed, proven)
        if failure.code != 'prepared_update_refused' or isinstance(failure, CommandFailure):
            record_cutover_failure(state, engine, receipt, failure)
        diagnose(engine, installation, desired, 'recovery', 'service_cutover', intent,
                 outcome='indeterminate', reason=safe_failure(failure))
        raise failure
    commit_cutover(state, engine, installation, receipt, phase='recovery')
    return True


def submitted_recovery_refusal(failure, candidate_failed, proven):
    if candidate_failed:
        reason = 'cutover_budget_exhausted'
        message = 'insufficient remaining time to start submitted rollback'
    elif proven:
        reason = observation_timeout_reason(failure)
        if isinstance(failure, CandidateDeadlineFailure) and reason is None:
            reason = ('cutover_budget_exhausted' if getattr(failure, 'details', {}).get('category') == 'verification_budget_exhausted'
                      else 'candidate_failure_unproven')
        message = {
            'cutover_budget_exhausted': 'submitted candidate readiness budget exhausted',
            'cutover_observation_timed_out': 'Docker observation timed out during submitted recovery',
            'candidate_failure_unproven': 'submitted candidate failure could not be established',
        }.get(reason)
        if message is None:
            return failure
    else:
        return failure
    result = Refusal(message, code=reason)
    result.__cause__ = failure
    return result


def rollback_candidate(state, engine, installation, settings, receipt, failure):
    intent = receipt['update']
    intent['failure_reason'] = safe_failure(failure)
    if intent.get('incompatible_previous'):
        reject_candidate(state, engine, installation, settings, receipt, str(failure))
        raise Refusal('rejected: ' + str(failure) + '; the previous release refuses the stored data and is not restarted') from failure
    try:
        failure_text = rollback(state, engine, installation, settings, receipt, failure)
    except Refusal as rollback_failure:
        if intent['phase'] == 'rolling_back' and previous_incompatibility(engine, installation, settings, intent) is not None:
            raise Refusal(str(rollback_failure) + '; ' + INCOMPATIBLE_HINT) from rollback_failure
        raise
    # A room opened during the cutover keeps its own reason after the return.
    code = failure.code if getattr(failure, 'code', None) in (ROOMS_OPEN_CODE, ROOMS_UNCONFIRMED_CODE) else 'prepared_update_refused'
    raise Refusal('rolled_back: ' + failure_text, code=code) from failure


def commit_cutover(state, engine, installation, receipt, phase='candidate'):
    intent = receipt['update']
    intent.pop('reason', None)
    intent.pop('outcome', None)
    intent['phase'] = 'committed'
    desired = intent['desired']
    receipt.update(current=desired, rollback=None if intent.get('incompatible_previous') else intent['previous'])
    atomic_json(state/'deployment.json', receipt)
    clear_deploy_hold(state, intent)
    diagnose(engine, installation, desired, phase, 'journal_commit', intent, outcome='passed')
    prune_bundles(state, receipt)
    return 'updated'


def observe_operation(engine, installation, settings, intent, candidate_evidence=None, inventory=None,
                      classify_binding=False):
    if inventory is None:
        inventory = cutover_inventory(engine, installation, recovery=True)
    candidates = {}
    if candidate_evidence and intent.get('candidate_generation'):
        candidates = pending_candidates(inventory, intent, restoring=candidate_evidence == 'restoring')
    checked, binding_drift = inventory, False
    if classify_binding and 'pandbox' in candidates:
        checked, binding_drift = verified_binding_snapshot(inventory, settings)
    else:
        checked = rollback_binding_snapshot(inventory, settings, intent)
    releases = recovery_releases(intent)
    for service, component in SERVICES_TO_COMPONENTS.items():
        if service not in inventory:
            continue
        item = inventory[service]
        if (not any(item['Image'] == record['images'][component] for record in releases)
                or item['State'].get('Status') in ('removing', 'dead')):
            raise Refusal('pending update has an unexpected service identity or state', code='candidate_identity_unproven')
    try:
        if binding_drift:
            verify_live_probe(inventory, intent.get('candidate_probe_volume'), candidates)
        checked = runtime_bind_snapshot(engine, installation, settings, checked, *releases)
        validate_runtime(engine, installation, settings, recovery=True, inventory=checked)
        verify_compose(engine, installation, settings, intent['previous'], recovery=True, previous=intent['previous'],
                       retained=True, inventory=inventory)
    except Refusal as error:
        raise Refusal(str(error), code='cutover_runtime_unproven') from error
    if binding_drift:
        # Pin the proved IDs before the Manager's binding is rechecked.
        intent['candidate_containers'] = candidates
        raise CandidateBindingDrift()
    return inventory


def rollback(state, engine, installation, settings, receipt, failure, recovery=False):
    with bounded_deadline(engine, time.monotonic() + ROLLBACK_SECONDS):
        return restore_previous_release(state, engine, installation, settings, receipt, failure, recovery)


def restore_previous_release(state, engine, installation, settings, receipt, failure, recovery):
    intent = receipt['update']
    current = intent['previous']
    phase = 'recovery' if recovery else 'rollback'
    candidate_evidence = 'restoring' if recovery else 'submitted'
    diagnose(engine, installation, current, phase, 'rollback_identity', intent, outcome='started')
    try:
        try:
            inventory = observe_operation(engine, installation, settings, intent, candidate_evidence,
                                          classify_binding=not recovery and isinstance(failure, (CommandFailure, CandidateDeadlineFailure)))
        except CandidateBindingDrift as drift:
            failure = drift
            intent['failure_reason'] = safe_failure(drift)
            inventory = observe_operation(engine, installation, settings, intent, candidate_evidence)
    except Refusal as observation:
        record_cutover_failure(state, engine, receipt, observation)
        diagnose(engine, installation, current, phase, 'rollback_identity', intent,
                 outcome='indeterminate', reason=safe_failure(observation))
        raise Refusal('rollback identity or outcome unconfirmed; original intent retained: ' + str(observation)) from observation
    if not recovery and intent.get('candidate_generation') and 'candidate_containers' not in intent:
        intent['candidate_containers'] = pending_candidates(inventory, intent)
    intent['phase'] = 'rolling_back'
    intent.setdefault('failure', str(failure))
    atomic_json(state/'deployment.json', receipt)
    hold_id = ensure_deploy_hold(state, intent)
    worker_stopped = intent.get('previous_worker', {}).get('running') is False
    final_inventory = None
    try:
        # Rollback uses retained local identities, never candidate downloads.
        for component, image in current['images'].items():
            try:
                actual = engine.inspect('image', image)
            except CommandFailure as error:
                raise Refusal('retained rollback image is unavailable: ' + component, code='rollback_image_unavailable') from error
            if actual['Id'] != image or actual['Os']+'/'+actual['Architecture'] != installation['platform']:
                raise Refusal('retained rollback image identity is unavailable: ' + component, code='rollback_image_unavailable')
        probe_volume = verify_compose(engine, installation, settings, current,
                                      recovery=True, previous=current, retained=True)
        already_running = recovery and all(service in inventory and service_ready(
            inventory[service], current['images'][component], running=not (service == 'tool-worker' and worker_stopped))
            for service, component in SERVICES_TO_COMPONENTS.items())
        if already_running:
            try:
                final_inventory = verify_running(engine, installation, settings, current, phase=phase, intent=intent,
                                                 probe_volume=probe_volume, hold_id=hold_id)
            except CandidateFailure:
                already_running = False
        if not already_running:
            observe_operation(engine, installation, settings, intent, candidate_evidence)
            replacement = dict(current, keep_worker_stopped=worker_stopped, restore_slice=intent.get('previous_slice', False))
            replace_services(engine, installation, settings, replacement)
            final_inventory = verify_running(engine, installation, settings, current, phase=phase, intent=intent,
                                             probe_volume=probe_volume, hold_id=hold_id)
        verify_compose(engine, installation, settings, current, retained=True, inventory=final_inventory)
        assert_cutover_authority(engine, installation)
    except Refusal as rollback_failure:
        intent.setdefault('rollback_failure', str(rollback_failure))
        intent['rollback_history'] = (intent.get('rollback_history', []) +
                                      [dict(phase=phase, reason=str(rollback_failure))])[-8:]
        if getattr(engine, 'diagnostics', None) is not None:
            engine.diagnostics.remember(intent)
        known_failure = isinstance(rollback_failure, CandidateFailure) or rollback_failure.code == 'rollback_image_unavailable'
        record_cutover_failure(state, engine, receipt, rollback_failure, 'rollback_failed' if known_failure else 'indeterminate')
        diagnose(engine, installation, current, phase, 'rollback', intent, outcome='failed' if known_failure else 'indeterminate',
                 reason=safe_failure(rollback_failure), details=getattr(rollback_failure, 'details', {}))
        raise Refusal('rollback could not be verified; recovery required; original intent retained: '+str(rollback_failure)) from rollback_failure
    intent.pop('reason', None)
    intent.update(phase='rolled_back', outcome='rollback_verified', running_release=release_identity(current))
    receipt['current'] = current
    atomic_json(state/'deployment.json', receipt)
    clear_deploy_hold(state, intent)
    if getattr(engine, 'diagnostics', None) is not None:
        engine.diagnostics.remember(intent)
    diagnose(engine, installation, current, phase, 'rollback', intent, outcome='passed',
             result='rollback_verified', replaced_services=not already_running)
    prune_bundles(state, receipt)
    return str(failure)


# A release that carries the stored data over to a format the previous
# release refuses: rollback cannot restore service. The operator confirms it
# with --abandon-rollback once the previous release refused to start; the
# intent then becomes ABANDONED (not committed, not rolled back) and only
# another candidate may be installed. A candidate that fails over an
# incompatible previous release is rejected without restarting it.
ABANDONED = 'rollback_abandoned'
PHASES = ('prepared', 'submitted', 'rolling_back', 'committed', 'rolled_back', ABANDONED)
INCOMPATIBLE_HINT = ('the previous release refuses the stored data the candidate carried over; '
                     'confirm with --abandon-rollback, then install another release')
# The storage marker the carrying-over release writes before it changes
# anything, read in the installation's own Mongo container.
MARKER_QUERY = ('EJSON.stringify(db.getSiblingDB("pandbox").conversation_messages.findOne('
                '{_id: "storage_marker", kind: "storage_marker"}, {kind: 1, created_at: 1}), {relaxed: true})')
# The error type of the schema preflight refusal of a release before the
# carrying-over one, as its logger reports a leaf cause.
STORAGE_REFUSAL = '*mongodb.IncompatibleStorageError'
# The host and the containers share one clock; this only absorbs rounding.
MARKER_CLOCK_SLACK = 60


def stored_marker(engine, settings, inventory):
    mongo = inventory.get('mongo')
    if not mongo or mongo['Id'] != settings['baseline']['infrastructure'].get('mongo') or not mongo['State'].get('Running'):
        raise Refusal('installation Mongo is unavailable for the storage check')
    raw = engine.call(['exec', mongo['Id'], 'mongosh', '--quiet', '--norc', 'mongodb://127.0.0.1:27017/pandbox', '--eval', MARKER_QUERY], timeout=20)
    lines = raw.strip().splitlines()
    marker = json.loads(lines[-1]) if lines else None
    if marker is None:
        return None
    if not isinstance(marker, dict) or marker.get('kind') != 'storage_marker' or not isinstance(marker.get('created_at'), dict):
        raise Refusal('unrecognized storage marker')
    created = datetime.datetime.fromisoformat(re.sub(r'(\.\d{6})\d+', r'\1', marker['created_at']['$date']).replace('Z', '+00:00'))
    return created.timestamp()


def refused_storage(engine, manager):
    # The previous release's own report on stdout. Its logger never writes an
    # error's text: the run error is a safe code, and the concrete type of
    # each leaf cause is kept, here its schema preflight's refusal.
    for line in engine.call(['logs', '--tail', '400', manager['Id']], timeout=20).splitlines():
        try:
            entry = json.loads(line)
        except ValueError:
            continue
        if not isinstance(entry, dict) or entry.get('reason_code') != 'manager_run_failed':
            continue
        packed = entry.get('cause_chain')
        if isinstance(packed, str) and len(packed) <= 4096:
            try:
                chain = json.loads(packed)
            except ValueError:
                chain = None
            causes = chain.get('causes') if isinstance(chain, dict) else None
            if isinstance(causes, list) and any(isinstance(cause, dict) and cause.get('error_type') == STORAGE_REFUSAL
                                                for cause in causes):
                return True
        if any(re.fullmatch(r'cause_\d+_error_type', key) and value == STORAGE_REFUSAL for key, value in entry.items()):
            return True
    return False


def previous_incompatibility(engine, installation, settings, intent):
    """Evidence that rollback cannot restore service, or None.

    It holds only when this attempt's candidate wrote the storage marker (not
    a release before it), and the previous release's Manager, run again by
    the rollback, refused the stored data at its schema preflight. The
    caller has checked the Engine."""
    try:
        inventory = observe(engine, installation, recovery=True)
        created = stored_marker(engine, settings, inventory)
        if created is None or created < intent.get('started_at', float('inf')) - MARKER_CLOCK_SLACK:
            return None
        manager = inventory.get('pandbox')
        if (not manager or manager['Image'] != intent['previous']['images']['manager']
                or (manager['State'].get('Running') and not manager['State'].get('Restarting')
                    and manager['State'].get('Health', {}).get('Status') == 'healthy')):
            return None
        if not refused_storage(engine, manager):
            return None
    except (Refusal, ValueError, KeyError, TypeError):
        return None
    return dict(storage_marker_created_at=created, previous_manager=manager['Id'], observed_at=time.time())


def abandon_rollback(state, engine):
    """The operator's confirmation that rollback cannot restore service."""
    installation = metadata(state, engine)
    receipt_path = state / 'deployment.json'
    if not receipt_path.exists():
        raise Refusal('no prepared update to abandon')
    receipt = read_json(receipt_path)
    if receipt.get('schema') != 1 or receipt.get('installation_id') != installation['installation_id'] or receipt.get('engine') != installation['engine_id']:
        raise Refusal('foreign deployment receipt')
    if (receipt.get('current') or {}).get('kind') == 'public':
        raise Refusal('use the saved public installer for this installation')
    intent = receipt.get('update') or {}
    if intent.get('phase') not in (ABANDONED, 'rolling_back') or intent.get('installation_id') != installation['installation_id']:
        raise Refusal('only an unverified rollback can be abandoned')
    for record in (intent['previous'], intent['desired'], *intent.get('rejected', [])):
        validate_record(state, record, installation['platform'])
    engine.runtime_bind_observation = RuntimeBindObservation(engine, installation)
    settings = load_settings(state, engine, installation, recovery=True, release=intent['previous'])
    observe_operation(engine, installation, settings, intent)
    if intent['phase'] == ABANDONED:
        return ABANDONED  # a repeat after a lost answer
    if intent.get('incompatible_previous'):
        raise Refusal('a candidate over an incompatible release is never rolled back')
    evidence = previous_incompatibility(engine, installation, settings, intent)
    if evidence is None:
        raise Refusal('the previous release did not refuse the stored data of this update; rollback remains required')
    intent.update(phase=ABANDONED, incompatible_previous=evidence)
    atomic_json(receipt_path, receipt)
    if getattr(engine, 'diagnostics', None) is not None:
        engine.diagnostics.remember(intent)
    return ABANDONED


def rejected_manifests(intent):
    """The manifests of every candidate rejected over an incompatible previous
    release, kept after their records (and containers) are gone."""
    known = {*intent.get('rejected_manifests', []),
             *(record.get('manifest_sha256') for record in (intent['desired'], *intent.get('rejected', [])))}
    return sorted(item for item in known if isinstance(item, str))


def reject_candidate(state, engine, installation, settings, receipt, failure):
    """A candidate failed over an incompatible previous release: it stays
    rejected and the previous release is not restarted."""
    intent = receipt['update']
    try:
        observe_operation(engine, installation, settings, intent, candidate_evidence='submitted')
    except Refusal as observation:
        raise Refusal('update outcome unconfirmed; original intent retained: ' + str(observation)) from observation
    intent.update(phase=ABANDONED, failure=failure)
    atomic_json(state/'deployment.json', receipt)
    if getattr(engine, 'diagnostics', None) is not None:
        engine.diagnostics.remember(intent)


def prune_bundles(state, receipt):
    releases = state/'releases'
    records = [receipt.get('current'),receipt.get('rollback')]
    pending=receipt.get('update') or {}
    records.extend([pending.get('previous'),pending.get('desired'),*pending.get('rejected',[])])
    retained={str(Path(item['root']).resolve()) for item in records if item}
    for directory in releases.iterdir():
        if re.fullmatch(r'(?:[a-f0-9]{64}|source-baseline-[a-f0-9]{40}-[a-f0-9]{16})',directory.name) and not directory.is_symlink() and str(directory.resolve()) not in retained:
            shutil.rmtree(directory)


@contextlib.contextmanager
def operation_locks(state, engine, *, record_settings=False, lock_fd=None):
    lock_path = state / 'install.lock'
    if lock_path.is_symlink():
        raise Refusal('installation lock must not be a symlink')
    lock_context = (os.fdopen(os.dup(lock_fd), 'a')
                    if record_settings and lock_fd is not None else open(lock_path, 'a'))
    lease_root = None if record_settings else state_root(engine.identity()[0])
    coordination_context = (contextlib.nullcontext((None, None)) if lease_root is None else deployment_lease(lease_root))
    with coordination_context as (maintenance, deployment), lock_context as lock:
        if os.fstat(lock.fileno()).st_ino != lock_path.stat().st_ino:
            raise Refusal('foreign installation lock descriptor')
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise Refusal('another installation/update owns the state lock') from error
        engine.lock_fds = [lock.fileno()]
        engine.operation_locks = {lock_path: lock.fileno()}
        if maintenance is not None:
            engine.lock_fds.extend([maintenance.fileno(), deployment])
            engine.operation_locks.update({lease_root / 'maintenance.lock': maintenance.fileno(),
                                           lease_root / 'deployment.lock': deployment})
            if os.environ.get('PANDBOX_PRODUCTION_GATE_FD', '').isdigit():
                engine.operation_locks[lease_root / 'production-admission.lock'] = int(os.environ['PANDBOX_PRODUCTION_GATE_FD'])
        for name in ('PANDBOX_DEPLOY_LEASE_FD', 'PANDBOX_MAINTENANCE_LEASE_FD', 'PANDBOX_PRODUCTION_GATE_FD'):
            if os.environ.get(name, '').isdigit():
                engine.lock_fds.append(int(os.environ[name]))
        yield


def main():
    global REPORT
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_mutually_exclusive_group(required=True)
    for name in ('update', 'abandon-rollback', 'capture-settings', 'record-settings', 'discover-state'):
        actions.add_argument('--' + name, action='store_true')
    parser.add_argument('--state-dir', type=Path)
    parser.add_argument('--component-manifest', type=Path)
    parser.add_argument('--config-file', type=Path)
    parser.add_argument('--expected-project')
    parser.add_argument('--expected-pipeline')
    parser.add_argument('--expected-sha')
    parser.add_argument('--lock-fd', type=int)
    parser.add_argument('--output', choices=('json', 'human'), default='human')
    parser.add_argument('--diagnostics', type=Path, help='bounded sanitized deployment evidence')
    parser.add_argument('--skip-outdated', action='store_true', help='skip a pipeline older than the confirmed release')
    args = parser.parse_args()
    if args.skip_outdated and not (args.update and args.expected_pipeline):
        parser.error('--skip-outdated requires an update with an expected pipeline')
    REPORT = Diagnostics(args.diagnostics)
    REPORT.record(phase='entry', check='prepared_update', outcome='started')
    if args.discover_state:
        engine = Engine()
        candidates = engine.call(['ps', '-aq', '--filter', 'label=io.pandbox.install.managed=true',
                                  '--filter', 'label=com.docker.compose.service=pandbox']).split()
        if len(candidates) != 1:
            raise Refusal('exactly one existing canonical V1 installation must be identified')
        item = engine.inspect('container', candidates[0])
        state = Path(item['Config']['Labels']['io.pandbox.install.state'])
        selected=stored_engine(state)
        if selected.identity()[0]!=engine.identity()[0]:
            raise Refusal('discovered installation selects another Docker Engine')
        observe(selected, metadata(state, selected))
        print(state)
        return
    if args.state_dir is None or not args.state_dir.is_absolute() or args.state_dir.is_symlink():
        raise Refusal('an absolute existing installation state directory is required')
    state = args.state_dir.resolve()
    if args.record_settings and args.lock_fd is None:
        raise Refusal('record-settings is reserved for the locked canonical installer')
    protected(state, directory=True)
    engine=stored_engine(state)
    engine.diagnostics = REPORT
    with operation_locks(state, engine, record_settings=args.record_settings, lock_fd=args.lock_fd):
        if args.update:
            if args.component_manifest is None or args.component_manifest.name != 'installer.env':
                raise Refusal('update requires the packaged installer.env')
            try:
                result = update(state, engine, args.component_manifest.resolve().parent,
                                args.expected_project, args.expected_pipeline, args.expected_sha)
            except OutdatedPipeline as error:
                if not args.skip_outdated:
                    raise
                REPORT.record(phase='complete', check='prepared_update', outcome='skipped', reason=error.code)
                print(json.dumps(dict(status='skipped', reason=error.code)))
                raise SystemExit(OUTDATED_PIPELINE_EXIT)
        elif args.abandon_rollback:
            result = abandon_rollback(state, engine)
        else:
            capture(state, engine, args.config_file, overwrite=args.record_settings,initial_install=args.record_settings)
            result = 'settings_saved'
    REPORT.record(phase='complete', check='prepared_update', outcome='passed', result=result)
    print(json.dumps(dict(status=result, state_dir=str(state))))


def cli():
    try:
        main()
    except (Refusal, ValueError, KeyError, OSError, subprocess.SubprocessError) as error:
        message = safe_failure(error)
        details = safe_failure_details(error)
        if REPORT is not None:
            REPORT.record(phase='complete', check='prepared_update', outcome='failed', reason=message, details=details)
        report = dict(status='failed', reason=message, details=details)
        # Fixed guidance the owner acts on; other messages may carry local names.
        guidance = {ROOMS_OPEN_CODE: ROOMS_OPEN, ROOMS_UNCONFIRMED_CODE: ROOMS_UNCONFIRMED}.get(message)
        if guidance:
            report['message'] = guidance
        print(json.dumps(report,separators=(',',':')), file=sys.stderr)
        sys.exit(1)


if __name__ == '__main__':
    cli()
