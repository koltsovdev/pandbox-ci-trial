"""Bounded updater evidence and safe failures; no transaction mutations."""
import hashlib
import json
import re
import sys
import subprocess
import time
from release import atomic_json

class Refusal(Exception):
    def __init__(self, message, *, code='prepared_update_refused', input_role=None):
        super().__init__(message)
        self.code = code
        self.input_role = input_role


class CandidateFailure(Refusal):
    pass


class CandidateDeadlineFailure(CandidateFailure):
    def __init__(self, message='candidate readiness budget exhausted', *, cause=None, readiness_failed=False):
        super().__init__(message, code='candidate_not_ready')
        self.__cause__ = cause
        self.readiness_failed = readiness_failed


class CandidateBindingDrift(CandidateFailure):
    def __init__(self):
        super().__init__('candidate Manager port bindings changed', code='candidate_binding_drift')


class CommandFailure(Refusal):
    """A completed Docker command failed; its effects still require observation."""


class DockerDeadlineExceeded(Refusal):
    """The Engine deadline prevented starting a Docker command."""


class DockerCallTimeout(Refusal):
    """A started Docker command timed out; its outcome may be unknown."""


class HealthcheckFailure(CandidateFailure):
    def __init__(self, details):
        self.details = details
        super().__init__('manager healthcheck failed: ' + details['category'] +
                         (' HTTP ' + str(details['http_status']) if 'http_status' in details else ''))


class ObservationFailure(Refusal):
    def __init__(self, category, exit_status=None):
        self.details = dict(category=category, exit_status=exit_status)
        super().__init__(('Local verification budget exhausted: ' if category == 'verification_budget_exhausted' else 'Docker healthcheck observation unavailable: ') + category)


def pull_error_details(stderr, exit_status=None):
    """Keep bounded CLI evidence, excluding credentials and provider payloads."""
    if isinstance(stderr, bytes):
        stderr = stderr.decode('utf-8', errors='replace')
    raw = (stderr or '')[-16384:]
    lower = raw.lower()
    reasons = (
        ('credential_helper_unavailable', ('credential helper not found',)),
        ('credential_helper_keychain', ('interaction is not allowed', 'keychain is locked')),
        ('credential_helper_failed', ('error getting credentials', 'error storing credentials')),
        ('registry_unauthorized', ('unauthorized', 'authentication required', 'authentication failed')),
        ('registry_access_denied', ('pull access denied', 'requested access to the resource is denied', 'insufficient_scope')),
        ('registry_rate_limited', ('toomanyrequests', 'too many requests')),
        ('tls_verification_failed', ('x509:', 'certificate verify failed', 'tls handshake')),
        ('dns_lookup_failed', ('no such host', 'temporary failure in name resolution', 'server misbehaving')),
        ('storage_exhausted', ('no space left on device', 'disk quota exceeded')),
        ('filesystem_read_only', ('read-only file system',)),
        ('access_denied', ('permission denied', 'operation not permitted', 'mounts denied')),
        ('platform_unavailable', ('no matching manifest', 'does not match the specified platform')),
        ('manifest_unavailable', ('manifest unknown', 'manifest_unknown', 'manifest not found', 'blob unknown')),
        ('unsupported_media_type', ('unsupported media type',)),
        ('connection_refused', ('connection refused',)),
        ('connection_reset', ('connection reset',)),
        ('network_timeout', ('i/o timeout', 'context deadline exceeded', 'timed out')),
        ('request_canceled', ('context canceled', 'request canceled')),
        ('unexpected_eof', ('unexpected eof', 'eof')),
    )
    category = next((name for name, phrases in reasons if any(phrase in lower for phrase in phrases)), 'operation_failed')
    if 'error getting credentials' in lower:
        if 'executable file not found' in lower:
            category = 'credential_helper_unavailable'
        elif 'keychain' in lower:
            category = 'credential_helper_keychain'
    details = dict(category=category, exit_status=exit_status, stderr_present=bool(stderr), stderr_sanitized=True)
    status = re.search(r'(?:status(?: code)?[: ]+|http/[0-9.]+\s+)([45][0-9]{2})\b', lower)
    if status:
        details['http_status'] = int(status[1])
        if category == 'operation_failed':
            details['category'] = {401: 'registry_unauthorized', 403: 'registry_access_denied',
                                   429: 'registry_rate_limited'}.get(int(status[1]), 'registry_http_error')
    # Export only closed classifications and numeric evidence. Provider/helper
    # text can contain identities or arbitrary private data without token syntax.
    details['stderr_excerpt'] = details['category'].replace('_', ' ')
    details['stderr_content_exported'] = False
    details['stderr_truncated'] = len(stderr or '') > 16384

    return details


def healthcheck_error(stderr, exit_status):
    # Only the existing healthcheck's structured error is application evidence.
    # Never retain raw stderr, URLs, response bodies or environment values.
    try:
        value = json.loads(stderr[:4096])
    except (ValueError, TypeError):
        return None
    if value.get('msg') != 'healthcheck failed' or not isinstance(value.get('error'), str):
        return None
    error = value['error'].lower()
    details = dict(category='http_request_failed', exit_status=exit_status)
    status = re.search(r'unexpected status ([1-5][0-9]{2})\b', error)
    if status:
        details.update(category='http_rejected', http_status=int(status[1]))
    elif any(text in error for text in ('timeout', 'deadline exceeded')):
        details['category'] = 'http_timeout'
    elif 'connection refused' in error:
        details['category'] = 'connection_refused'
    elif 'no route to host' in error:
        details['category'] = 'no_route_to_host'
    elif 'connection reset' in error:
        details['category'] = 'connection_reset'
    return details


def operation_id(intent):
    identity = [intent.get('installation_id'), intent.get('started_at'),
                intent.get('desired', {}).get('manifest_sha256')]
    return hashlib.sha256(json.dumps(identity).encode()).hexdigest()[:24]


def release_identity(record):
    return {key: record.get(key) for key in ('source_sha', 'project_id', 'pipeline_id', 'manifest_sha256', 'assets_digest', 'images')}


def service_snapshot(inventory):
    observed = {}
    for service in ('pandbox', 'tool-worker'):
        if service not in inventory:
            continue
        item = inventory[service]
        state = item['State']
        snapshot = dict(container_id=item['Id'], image=item['Image'], running=state.get('Running'),
                        restarting=state.get('Restarting'), restart_count=item.get('RestartCount'),
                        health=state.get('Health', {}).get('Status'))
        if service == 'pandbox':
            snapshot['host_port_bindings'] = (item['HostConfig'].get('PortBindings') or {}).get('8080/tcp')
            snapshot['network_port_bindings'] = (item.get('NetworkSettings', {}).get('Ports') or {}).get('8080/tcp')
        observed[service] = snapshot
    return observed


def readiness_versions(engine, deadline):
    versions = dict(compose_version=None, engine_version=None)
    for field, args in (('compose_version', ['compose', 'version', '--short']),
                        ('engine_version', ['version', '--format', '{{.Server.Version}}'])):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        try:
            value = engine.call(args, timeout=min(2, remaining)).strip()
        except Refusal:
            continue
        if re.fullmatch(r'v?[0-9][0-9A-Za-z.+-]{0,63}', value):
            versions[field] = value
    return versions


def readiness_events(engine, observed, since, until, deadline):
    ids = {item['container_id'] for item in observed.values()}
    if not ids or deadline <= time.monotonic():
        return []
    filters = [arg for identity in sorted(ids) for arg in ('--filter', 'container=' + identity)]
    try:
        raw = engine.call(['events', '--since', f'{since:.6f}', '--until', f'{until:.6f}',
                           '--filter', 'type=container', *filters,
                           '--format', '{{.Action}}\t{{.Actor.ID}}\t{{.TimeNano}}'],
                          timeout=min(2, max(0, deadline-time.monotonic())))
    except Refusal:
        return None  # Event observation was unavailable, distinct from an empty result.
    events = []
    for line in raw.splitlines()[-32:]:
        fields = line.split('\t')
        if len(fields) != 3:
            continue
        action, identity, nanos = fields
        if (identity in ids and re.fullmatch(r'[0-9]{1,20}', nanos)
                and action in ('start', 'die', 'restart', 'stop', 'kill', 'oom',
                               'health_status: starting', 'health_status: healthy', 'health_status: unhealthy')):
            events.append(dict(container_id=identity, action=action, time_nano=int(nanos)))
    return events


def safe_failure(error):
    # The protected authoritative journal retains original operational causes.
    # Export only closed categories: ASCII paths/names are still personal text.
    allowed = {
        'prepared_update_refused', 'outdated_pipeline', 'protected_input_stat_failed',
        'protected_input_identity_invalid', 'protected_directory_permissions',
        'protected_file_permissions', 'verification_budget_exhausted',
        'unsupported_configuration_drift', 'unsupported_release_constant',
        'http_request_failed', 'http_rejected', 'http_timeout',
        'connection_refused', 'no_route_to_host', 'connection_reset',
        'registry_unauthorized', 'registry_access_denied', 'registry_rate_limited',
        'credential_helper_unavailable', 'credential_helper_keychain',
        'credential_helper_failed', 'tls_verification_failed', 'dns_lookup_failed',
        'storage_exhausted', 'filesystem_read_only', 'access_denied',
        'platform_unavailable', 'manifest_unavailable', 'unsupported_media_type',
        'network_timeout', 'request_canceled', 'unexpected_eof', 'operation_failed',
        'docker_transport_failed', 'docker_exec_failed', 'healthcheck_failed',
        'unsupported_probe_ipc', 'probe_socket_smoke_failed', 'probe_ipc_mount_drift', 'probe_rpc_unavailable',
        'worker_deploy_hold_drift',
        'cutover_engine_unproven', 'cutover_lock_lost', 'candidate_identity_unproven', 'cutover_runtime_unproven',
        'cutover_mutation_unconfirmed', 'cutover_observation_timed_out', 'candidate_failure_unproven',
        'candidate_binding_drift', 'candidate_not_ready', 'candidate_runtime_drift', 'cutover_budget_exhausted',
        'rollback_image_unavailable', 'open_rooms', 'rooms_unconfirmed', 'sandbox_slice_unavailable',
    }
    category = getattr(error, 'details', {}).get('category')
    if category in allowed:
        return category
    code = getattr(error, 'code', None)
    if code in allowed:
        return code
    if isinstance(error, str) and error in allowed:
        return error
    if isinstance(error, OSError):
        return 'prepared_update_io_failed'
    if isinstance(error, subprocess.SubprocessError):
        return 'prepared_update_command_failed'
    if isinstance(error, (ValueError, KeyError)):
        return 'invalid_prepared_update_input'
    return 'historical_failure_details_unavailable'


def safe_failure_details(error):
    details = {'error_type': type(error).__name__}
    role = getattr(error, 'input_role', None)
    if role in ('installation_state', 'installation_metadata', 'installation_input'):
        details['input_role'] = role
    cause = error
    for _ in range(4):
        if isinstance(cause, OSError) and isinstance(cause.errno, int):
            details['errno'] = cause.errno
            break
        cause = getattr(cause, '__cause__', None)
        if cause is None:
            break
    return details


def operation_summary(intent, *, protected_journal=False):
    # Original causes remain in deployment.json; exported artifacts receive the
    # closed projection. These two destinations have different privacy contracts.
    reason = str if protected_journal else safe_failure
    return dict(operation_id=operation_id(intent), phase=intent.get('phase'), outcome=intent.get('outcome'),
                reason=reason(intent['reason']) if intent.get('reason') else None,
                failure_reason=reason(intent['failure_reason']) if intent.get('failure_reason') else None,
                running_release=release_identity(intent['running_release']) if intent.get('running_release') else None,
                previous=release_identity(intent['previous']), desired=release_identity(intent['desired']),
                failure=reason(intent.get('failure', 'not recorded by previous updater')),
                rollback_failure=reason(intent.get('rollback_failure', 'not recorded')),
                rollback_history=[dict(phase=item.get('phase'), reason=reason(item.get('reason')))
                                  for item in intent.get('rollback_history', [])[-8:]])


class Diagnostics:
    """Bounded evidence only; deployment.json remains the lifecycle authority."""
    def __init__(self, path=None):
        self.path = path
        self.value = dict(schema=1, events=[], failures={}, operations=[])
        self.write_failures = 0

    def record(self, **event):
        event['observed_at'] = time.time()
        self.value['events'] = (self.value['events'] + [event])[-64:]
        if event.get('outcome') in ('failed', 'indeterminate'):
            self.value['failures'][event['phase']] = event
        if self.path:
            try:
                self.path.parent.mkdir(parents=True, exist_ok=True)
                atomic_json(self.path, self.value)
            except OSError as failure:
                # Evidence is best effort. The authoritative deployment journal
                # remains strict and must still drive rollback after a failure.
                self.write_failures += 1
                if self.write_failures == 1:
                    try:
                        print(json.dumps(dict(event='deployment_diagnostics_write_failed',
                                              artifact_saved=False, error_type=type(failure).__name__,
                                              errno=failure.errno)), file=sys.stderr)
                    except (OSError, ValueError):
                        pass  # A closed evidence sink cannot govern rollback either.

    def remember(self, intent):
        summary = operation_summary(intent)
        self.value['operations'] = ([item for item in self.value['operations']
                                     if item['operation_id'] != summary['operation_id']] + [summary])[-8:]


def diagnose(engine, installation, release, phase, check, intent=None, **details):
    report = getattr(engine, 'diagnostics', None)
    if report is not None:
        if intent is not None:
            report.remember(intent)
        report.record(phase=phase, check=check, installation_id=installation['installation_id'],
                      engine_id=installation['engine_id'], operation_id=operation_id(intent) if intent else None,
                      expected=release_identity(release), **details)
