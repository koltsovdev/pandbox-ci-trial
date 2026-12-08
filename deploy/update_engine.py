"""Bounded Docker observations for the canonical prepared updater."""
import json
import re
import subprocess
import time
from update_diagnostics import (Refusal, ObservationFailure, HealthcheckFailure,
                                CommandFailure, DockerDeadlineExceeded, DockerCallTimeout,
                                pull_error_details, healthcheck_error)

class Engine:
    def __init__(self, context=None, deadline=None):
        self.context = context or self.call_raw(['docker', 'context', 'show']).strip()
        self.deadline = deadline or time.monotonic() + 540
        if not re.fullmatch(r'[A-Za-z0-9_.-]+', self.context):
            raise Refusal('invalid Docker context')

    def call_raw(self, args, timeout=30, env=None):
        start = 3 if args[1:2] == ['--context'] else 1
        operation = 'docker ' + ' '.join(args[start:start+2])
        readiness = args[start:start+1] == ['exec'] and args[start+2:] == ['/app/pandbox', 'healthcheck']
        pulling = args[start:start+1] == ['pull']
        if args[start:start+1] == ['compose']:
            operation = 'docker compose ' + next((part for part in args[start+1:] if part in ('config','stop','up','ps')), 'observe')
        try:
            result = subprocess.run(args, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                    timeout=timeout, env=env, check=False,
                                    pass_fds=tuple(getattr(self, 'lock_fds', ())))
        except (OSError, subprocess.TimeoutExpired) as error:
            if readiness:
                raise ObservationFailure('docker_exec_timeout' if isinstance(error, subprocess.TimeoutExpired) else 'docker_exec_unavailable') from error
            failure_type = DockerCallTimeout if isinstance(error, subprocess.TimeoutExpired) else Refusal
            failure = failure_type('Docker operation unavailable: ' + operation)
            if pulling:
                failure.details = pull_error_details(getattr(error, 'stderr', None))
                failure.details.update(category='docker_pull_timeout' if isinstance(error, subprocess.TimeoutExpired) else 'docker_cli_unavailable',
                                       error_type=type(error).__name__, errno=getattr(error, 'errno', None))
            raise failure from error
        if result.returncode < 0:
            if readiness:
                raise ObservationFailure('docker_exec_interrupted', result.returncode)
            failure = Refusal('Docker operation interrupted; outcome unknown: ' + operation)
            if pulling:
                failure.details = pull_error_details(result.stderr, result.returncode)
                failure.details['category'] = 'docker_pull_interrupted'
            raise failure
        if result.returncode:
            if readiness:
                details = healthcheck_error(result.stderr, result.returncode)
                if details is not None:
                    raise HealthcheckFailure(details)
                raise ObservationFailure('docker_exec_failed', result.returncode)
            # stderr can contain registry credentials or provider payloads.
            classification = 'access_denied' if any(text in result.stderr.lower() for text in ('permission denied','operation not permitted','mounts denied')) else 'operation_failed'
            failure = CommandFailure('Docker ' + classification + ': ' + operation + ' (exit ' + str(result.returncode) + ')')
            failure.details = dict(category=classification, exit_status=result.returncode)
            if pulling:
                failure.details = pull_error_details(result.stderr, result.returncode)
            raise failure
        return result.stdout

    def call(self, args, timeout=30, env=None):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            failure = DockerDeadlineExceeded('prepared update deadline exceeded', code='verification_budget_exhausted')
            if args[:1] == ['pull']:
                failure.details = dict(category='operation_budget_exhausted', exit_status=None, stderr_present=False)
            raise failure
        try:
            return self.call_raw(['docker', '--context', self.context] + args, min(timeout, remaining), env)
        except (DockerCallTimeout, ObservationFailure) as failure:
            failure.full_step_budget = remaining >= timeout
            raise

    def inspect(self, kind, value):
        result = json.loads(self.call([kind, 'inspect', value]))
        if len(result) != 1:
            raise Refusal('ambiguous Docker identity')
        return result[0]

    def identity(self):
        info = json.loads(self.call(['info', '--format', '{{json .}}']))
        arch = {'aarch64': 'arm64', 'arm64': 'arm64', 'x86_64': 'amd64', 'amd64': 'amd64'}.get(info.get('Architecture'))
        if info.get('OSType') != 'linux' or not arch or not info.get('ID'):
            raise Refusal('unsupported or unobservable Docker Engine')
        return info['ID'], 'linux/' + arch
