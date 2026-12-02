#!/usr/bin/env python3
"""Isolated installation checks. No system service/config/package changes or external requests."""
import configparser
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import pwd
import shlex
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

SOURCE = Path(__file__).resolve().parent.parent
spec = importlib.util.spec_from_file_location('setup', SOURCE / 'deploy/setup.py')
setup = importlib.util.module_from_spec(spec)
spec.loader.exec_module(setup)


class SetupTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='mcp-setup-test.')
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.repo = self.base / 'clone with spaces % sign'
        (self.repo / 'deploy').mkdir(parents=True)
        shutil.copyfile(SOURCE / 'deploy/supervisor.conf', self.repo / 'deploy/supervisor.conf')
        self.system = self.base / 'supervisor/conf.d'
        self.system.mkdir(parents=True)
        self.binary = self.base / 'prebuilt'
        self.binary.write_text('#!/bin/sh\nexit 0\n')
        self.binary.chmod(0o755)
        self.owner = pwd.getpwuid(os.getuid())
        self.output = io.StringIO()
        self.calls = []

    def config(self):
        return {'http': {'listen': '127.0.0.1:18080', 'token': 'hidden-http-token'},
                'projects': {'example': {'description': 'Example project', 'logs': {
                    'api': {'root': '/srv/example/api-logs', 'description': 'Request and error output'},
                    'jobs': {'root': '/srv/example/job-logs', 'description': 'Job failures'}}}},
                'mysql': {'databases': {'first_db': {'dsn': 'reader:private-password@tcp(127.0.0.1:3306)/first_db'},
                                        'second_db': {'dsn': 'reader:other-private-password@tcp(127.0.0.1:3306)/second_db'}}}}

    def run_installer(self, config=None, fail=None, existing=False, prebuilt=True, username=None):
        def run(args, **kwargs):
            self.calls.append((args, kwargs))
            if fail and fail(args):
                return subprocess.CompletedProcess(args, 1, b'', b'arbitrary-secret-diagnostic')
            if args[:2] == ['go', 'build']:
                destination = Path(args[args.index('-o') + 1])
                shutil.copyfile(self.binary, destination)
            stdout = b'mcp-server RUNNING pid 1\n' if args[:2] == ['supervisorctl', 'status'] else b''
            return subprocess.CompletedProcess(args, 0, stdout, b'')
        with patch.object(setup, 'SUPERVISOR_CONFIG_DIR', self.system), patch.object(setup.shutil, 'which', return_value='/stub/tool'), \
             patch.object(setup, 'new_config', return_value=config or self.config()), patch.object(setup, 'ask', return_value=username or self.owner.pw_name), \
             patch.object(setup.subprocess, 'run', side_effect=run), patch.object(setup, 'check_health') as health, contextlib.redirect_stdout(self.output):
            setup.install(self.repo, str(self.binary) if prebuilt else None)
        return health

    def test_new_install_build_validate_then_activate(self):
        self.run_installer(prebuilt=False)
        config_path = self.repo / 'config.json'
        saved = json.loads(config_path.read_text())
        self.assertEqual(len(saved['projects']['example']['logs']), 2)
        self.assertEqual(saved['projects']['example']['logs']['api']['description'], 'Request and error output')
        self.assertEqual(len(saved['mysql']['databases']), 2)
        self.assertEqual(config_path.stat().st_mode & 0o777, 0o600)
        self.assertTrue((self.repo / 'bin/server-inspector').is_file())
        validate_index = next(i for i, (args, _) in enumerate(self.calls) if '-check-config' in args)
        activate_index = next(i for i, (args, _) in enumerate(self.calls) if args == ['supervisorctl', 'reread'])
        self.assertLess(validate_index, activate_index)
        validate_args = self.calls[validate_index][0]
        self.assertEqual(validate_args[-3:], ['-transport', 'http', '-check-config'])
        self.assertTrue(str(self.repo) in validate_args[0])
        self.assertTrue('RUNNING' in self.output.getvalue())
        for value in ['hidden-http-token', 'private-password', 'other-private-password']:
            self.assertNotIn(value, self.output.getvalue())
            self.assertNotIn(value, repr(self.calls))
        parser = configparser.ConfigParser()
        parser.read(self.system / 'mcp-server.conf')
        section = parser['program:mcp-server']
        self.assertEqual(section['directory'], str(self.repo))
        self.assertEqual(shlex.split(section['command']), [str(self.repo / 'bin/server-inspector'), '-config', str(config_path), '-transport', 'http'])
        self.assertTrue(section['stderr_logfile'].startswith(str(self.repo / 'runtime-logs')))
        self.assertFalse(list(self.repo.glob('.setup.*')))

    def test_rerun_preserves_exact_configuration_and_token(self):
        path = self.repo / 'config.json'
        config = self.config()
        del config['http']['listen']  # Core HTTP defaults remain compatible without rewriting config.
        original = (json.dumps(config, separators=(',', ':')) + '\n').encode()
        path.write_bytes(original)
        path.chmod(0o644)
        self.run_installer(config={'invalid': 'must never replace existing config'}, existing=True)
        self.assertEqual(path.read_bytes(), original)
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.assertEqual(path.stat().st_uid, self.owner.pw_uid)
        self.assertFalse(any(args[:2] == ['go', 'build'] for args, _ in self.calls))

    def test_failed_validation_preserves_running_files(self):
        (self.repo / 'bin').mkdir()
        binary = self.repo / 'bin/server-inspector'
        binary.write_text('running binary')
        config = self.repo / 'config.json'
        original = json.dumps(self.config()).encode()
        config.write_bytes(original)
        target = self.system / 'mcp-server.conf'
        target.write_text('existing supervisor configuration')
        with self.assertRaises(setup.SetupError):
            self.run_installer(fail=lambda args: '-check-config' in args)
        self.assertEqual(binary.read_text(), 'running binary')
        self.assertEqual(config.read_bytes(), original)
        self.assertEqual(target.read_text(), 'existing supervisor configuration')
        self.assertFalse(any(args[0] == 'supervisorctl' and args[1] != 'pid' for args, _ in self.calls))
        self.assertNotIn('RUNNING', self.output.getvalue())
        self.assertFalse(list(self.repo.glob('.setup.*')))

    def test_restart_and_health_failures_never_report_success(self):
        with self.assertRaises(setup.SetupError):
            self.run_installer(fail=lambda args: args == ['supervisorctl', 'restart', 'mcp-server'])
        self.assertNotIn('RUNNING', self.output.getvalue())
        self.output = io.StringIO()
        with patch.object(setup, 'SUPERVISOR_CONFIG_DIR', self.system), patch.object(setup.shutil, 'which', return_value='/stub/tool'), \
             patch.object(setup, 'ask', return_value=self.owner.pw_name), patch.object(setup, 'run_checked', return_value=b'mcp-server RUNNING pid 1\n'), \
             patch.object(setup, 'check_health', side_effect=setup.SetupError('health failed')), contextlib.redirect_stdout(self.output):
            with self.assertRaises(setup.SetupError):
                setup.install(self.repo, str(self.binary))
        self.assertNotIn('RUNNING', self.output.getvalue())

    def test_missing_dependencies_and_unsafe_paths_fail_before_activation(self):
        with patch.object(setup, 'SUPERVISOR_CONFIG_DIR', self.system), patch.object(setup.shutil, 'which', return_value=None):
            with self.assertRaisesRegex(setup.SetupError, 'apt-get install supervisor'):
                setup.install(self.repo)
        with patch.object(setup, 'SUPERVISOR_CONFIG_DIR', self.system), patch.object(setup.shutil, 'which', side_effect=lambda tool: '/stub/supervisorctl' if tool == 'supervisorctl' else None), patch.object(setup, 'run_checked'):
            with self.assertRaisesRegex(setup.SetupError, '--binary'):
                setup.install(self.repo)
        for value in ['/srv/repo\nuser=root', '/srv/repo; echo injected', '/srv/#repo']:
            with self.assertRaises(setup.SetupError):
                setup.supervisor_path(value)
        with self.assertRaises(setup.SetupError):
            setup.account('root\ncommand=evil')
        with self.assertRaisesRegex(setup.SetupError, 'invalid data source'):
            self.run_installer(config={'projects': {'bad': []}})
        with self.assertRaises(setup.SetupError):
            self.run_installer(username='root\ncommand=evil')
        self.assertFalse((self.repo / 'config.json').exists())
        self.assertFalse(any(args == ['supervisorctl', 'reread'] for args, _ in self.calls))

    def test_interactive_multiple_sources_no_secret_echo(self):
        replies = ['127.0.0.1:18080', 'chosen-private-token', 'y', 'example', 'Example project',
                   'y', 'api', '/srv/api', 'Request and error output', 'y', 'worker', '/srv/worker', 'Background jobs', 'n', 'n',
                   'y', 'first_db', '', '', 'reader', 'first-private-password', '',
                   'y', 'second_db', '', '', 'reader', 'second-private-password', '', 'n']
        with patch('sys.stdin', io.StringIO('\n'.join(replies) + '\n')), contextlib.redirect_stdout(self.output):
            config = setup.new_config()
        self.assertEqual(len(config['projects']['example']['logs']), 2)
        self.assertEqual(config['projects']['example']['logs']['worker']['description'], 'Background jobs')
        self.assertEqual(len(config['mysql']['databases']), 2)
        self.assertEqual(config['http']['token'], 'chosen-private-token')
        for value in ['chosen-private-token', 'first-private-password', 'second-private-password']:
            self.assertNotIn(value, self.output.getvalue())
        self.assertEqual(setup.source_count(config), 4)
        with patch('sys.stdin', io.StringIO('\n\nn\nn\n')), contextlib.redirect_stdout(self.output):
            generated = setup.new_config()
        self.assertGreaterEqual(len(generated['http']['token']), 32)
        with self.assertRaises(setup.SetupError), patch('sys.stdin', io.StringIO('')), contextlib.redirect_stdout(self.output):
            setup.ask('required input')

    def test_health_checks_authentication_and_exact_service_identity(self):
        path = self.repo / 'config.json'
        path.write_text(json.dumps({'http': {'token': 'private-test-health-token'}}))
        response = io.BytesIO(json.dumps({'service': 'server-inspector', 'status': 'ok', 'transport': 'http'}).encode())
        response.status = 200
        opener = Mock()
        opener.open.return_value = response
        with patch.object(setup.urllib.request, 'build_opener', return_value=opener):
            setup.check_health(path)
        request = opener.open.call_args.args[0]
        self.assertEqual(request.full_url, 'http://127.0.0.1:18080/healthz')
        self.assertEqual(request.get_header('Authorization'), 'Bearer private-test-health-token')
        self.assertNotIn('private-test-health-token', request.full_url)
        def wrong_identity(*args, **kwargs):
            response = io.BytesIO(b'{"status":"ok"}')
            response.status = 200
            return response
        opener.open.side_effect = wrong_identity
        with patch.object(setup.urllib.request, 'build_opener', return_value=opener), patch.object(setup.time, 'sleep'):
            with self.assertRaisesRegex(setup.SetupError, 'health check failed'):
                setup.check_health(path)

    def test_shell_wrapper_always_selects_its_clone_from_other_cwd(self):
        shutil.copyfile(SOURCE / 'deploy/setup.sh', self.repo / 'deploy/setup.sh')
        tools = self.base / 'tools'
        tools.mkdir()
        for command, body in {'uname': 'printf Linux', 'id': 'printf 0', 'python3': 'printf "%s\\n" "$@" > "$TEST_CAPTURE"'}.items():
            script = tools / command
            script.write_text('#!/bin/sh\n' + body + '\n')
            script.chmod(0o755)
        capture = self.base / 'capture'
        env = os.environ.copy()
        env.update(PATH=str(tools) + ':' + env['PATH'], TEST_CAPTURE=str(capture))
        result = subprocess.run(['bash', str(self.repo / 'deploy/setup.sh'), '--binary', str(self.binary)], cwd=self.base, env=env, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(capture.read_text().splitlines(), [str((self.repo / 'deploy/setup.py').resolve()), '--binary', str(self.binary)])
        self.assertFalse((self.base / 'config.json').exists())


if __name__ == '__main__':
    unittest.main()
