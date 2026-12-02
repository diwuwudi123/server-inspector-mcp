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
import sys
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
        replies = ['127.0.0.1:18080', 'chosen-private-token', 'n', 'y', 'example', 'Example project',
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
        with patch('sys.stdin', io.StringIO('\n\nn\nn\nn\n')), contextlib.redirect_stdout(self.output):
            generated = setup.new_config()
        self.assertGreaterEqual(len(generated['http']['token']), 32)
        with self.assertRaises(setup.SetupError), patch('sys.stdin', io.StringIO('')), contextlib.redirect_stdout(self.output):
            setup.ask('required input')

    def run_add_log(self, replies='extra\n/srv/extra-logs\nShared operational logs\n', fail_validation=False, fail_restart=False, installed=True):
        path = self.repo / 'config.json'
        if not path.exists():
            path.write_text(json.dumps(self.config()))
            path.chmod(0o600)
        (self.repo / 'bin').mkdir(exist_ok=True)
        shutil.copyfile(self.binary, self.repo / 'bin/server-inspector')
        (self.repo / 'bin/server-inspector').chmod(0o755)
        if installed:
            (self.system / 'mcp-server.conf').write_text(setup.render_supervisor(self.repo, self.owner))
        def run(args, **kwargs):
            self.calls.append((args, kwargs))
            bad = (fail_validation and '-check-config' in args) or (fail_restart and args == ['supervisorctl', 'restart', 'mcp-server'])
            if '-check-config' in args:
                candidate = Path(args[args.index('-config') + 1])
                self.assertEqual(candidate.stat().st_mode & 0o777, 0o600)
                self.assertIn('extra', json.loads(candidate.read_text())['logs'])
            return subprocess.CompletedProcess(args, int(bad), b'mcp-server RUNNING pid 1\n', b'')
        with patch.object(setup, 'SUPERVISOR_CONFIG_DIR', self.system), patch.object(setup.shutil, 'which', return_value='/stub/supervisorctl'), \
             patch.object(setup.subprocess, 'run', side_effect=run), patch.object(setup, 'check_health') as health, \
             patch('sys.stdin', io.StringIO(replies)), contextlib.redirect_stdout(self.output):
            setup.add_log(self.repo)
        return health

    def test_add_independent_log_preserves_data_and_restarts_installed_service(self):
        before = self.config()
        health = self.run_add_log()
        path = self.repo / 'config.json'
        saved = json.loads(path.read_text())
        self.assertEqual(saved['http'], before['http'])
        self.assertEqual(saved['mysql'], before['mysql'])
        self.assertEqual(saved['projects'], before['projects'])
        self.assertEqual(saved['logs']['extra'], {'root': '/srv/extra-logs', 'description': 'Shared operational logs'})
        self.assertEqual(path.stat().st_uid, self.owner.pw_uid)
        self.assertEqual(path.stat().st_gid, self.owner.pw_gid)
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        commands = [args for args, _ in self.calls]
        self.assertEqual(commands[0], ['supervisorctl', 'pid'])
        self.assertIn('-check-config', commands[1])
        self.assertEqual(commands[2:], [['supervisorctl', 'restart', 'mcp-server'], ['supervisorctl', 'status', 'mcp-server']])
        health.assert_called_once_with(path)
        self.assertIn('authenticated HTTP health check passed', self.output.getvalue())
        self.assertNotIn('private-password', self.output.getvalue())
        self.assertNotIn('Project ID', self.output.getvalue())

    def test_add_log_validation_and_activation_failures_are_distinct(self):
        path = self.repo / 'config.json'
        original = json.dumps(self.config()).encode()
        path.write_bytes(original)
        with self.assertRaises(setup.SetupError):
            self.run_add_log(fail_validation=True)
        self.assertEqual(path.read_bytes(), original)
        self.assertFalse(any(args == ['supervisorctl', 'restart', 'mcp-server'] for args, _ in self.calls))
        self.assertNotIn('RUNNING', self.output.getvalue())
        self.calls = []
        self.output = io.StringIO()
        with self.assertRaisesRegex(setup.SetupError, 'configuration saved, but service activation failed'):
            self.run_add_log(fail_restart=True)
        self.assertIn('extra', json.loads(path.read_text())['logs'])
        self.assertNotIn('RUNNING', self.output.getvalue())

    def test_add_log_rejects_duplicates_and_relative_roots(self):
        for replies in ['api\n', 'extra\nrelative/path\n']:
            with self.subTest(replies=replies):
                self.calls = []
                with self.assertRaises(setup.SetupError):
                    self.run_add_log(replies=replies)
                self.assertFalse(any('-check-config' in args for args, _ in self.calls))
                self.assertNotIn('logs', json.loads((self.repo / 'config.json').read_text()))

    def test_add_log_without_installed_service_reports_config_only(self):
        self.run_add_log(installed=False)
        self.assertTrue((self.repo / 'config.json').is_file())
        self.assertFalse(any(args[0] == 'supervisorctl' for args, _ in self.calls))
        self.assertIn('service is not installed', self.output.getvalue())
        self.assertNotIn('RUNNING', self.output.getvalue())

    def test_first_run_can_configure_logs_without_project_or_database(self):
        replies = ['','', 'y', 'standalone', '/srv/standalone/logs', 'Independent application logs', 'n', 'n', 'n']
        with patch('sys.stdin', io.StringIO('\n'.join(replies) + '\n')), contextlib.redirect_stdout(self.output):
            config = setup.new_config()
        self.assertEqual(config['logs']['standalone']['description'], 'Independent application logs')
        self.assertFalse(config['projects'])
        self.assertFalse(config['mysql']['databases'])
        self.assertEqual(setup.source_count(config), 1)

    def test_wizard_retries_alias_path_and_confirmation_in_place(self):
        replies = ['', '', 'y', '/etc/supervisor/conf.d/', 'supervisor_conf', 'relative/path', '/etc/supervisor/conf.d/',
                   'supervisor 进程的配置文件', 'maybe', 'n', 'n', 'n']
        with patch('sys.stdin', io.StringIO('\n'.join(replies) + '\n')), contextlib.redirect_stdout(self.output), contextlib.redirect_stderr(self.output):
            config = setup.new_config()
        self.assertEqual(config['logs']['supervisor_conf'], {'root': '/etc/supervisor/conf.d/', 'description': 'supervisor 进程的配置文件'})
        self.assertIn('not a path', self.output.getvalue())
        self.assertNotIn('maybe', self.output.getvalue())
        existing = {'existing': {'root': '/srv/existing', 'description': 'Existing configuration'}}
        with patch('sys.stdin', io.StringIO('existing\nnew_source\n/srv/new\nNew source\n')), contextlib.redirect_stdout(self.output), contextlib.redirect_stderr(self.output):
            setup.prompt_log(existing)
        self.assertEqual(existing['existing']['root'], '/srv/existing')
        self.assertEqual(existing['new_source']['root'], '/srv/new')

    def test_server_wrapper_keeps_chinese_description_under_ascii_locales(self):
        shutil.copyfile(SOURCE / 'deploy/setup.sh', self.repo / 'deploy/setup.sh')
        shutil.copyfile(SOURCE / 'deploy/setup.py', self.repo / 'deploy/setup.py')
        tools = self.base / 'utf8-tools'
        tools.mkdir()
        code = "import json,runpy,sys; c=runpy.run_path(sys.argv[1])['new_config'](); json.dumps(c,ensure_ascii=False).encode('utf-8'); assert c['logs']['supervisor_conf']['description']==" + json.dumps('supervisor 进程的配置文件', ensure_ascii=True) + "; print('UTF8_SUCCESS')"
        fake_python = '#!/bin/sh\nif [ "$1" = -c ]; then exec "$TEST_PYTHON" "$@"; fi\nexec "$TEST_PYTHON" -c ' + shlex.quote(code) + ' "$1"\n'
        for command, body in {'uname': '#!/bin/sh\nprintf Linux\n', 'id': '#!/bin/sh\nprintf 0\n', 'python3': fake_python}.items():
            target = tools / command
            target.write_text(body)
            target.chmod(0o755)
        replies = ['','', 'y', 'supervisor_conf', '/etc/supervisor/conf.d/', 'supervisor 进程的配置文件', 'n', 'n', 'n']
        for encoding in [None, 'ascii:strict']:
            env = os.environ.copy()
            env.update(PATH=str(tools) + ':' + env['PATH'], TEST_PYTHON=sys.executable, LC_ALL='C', PYTHONCOERCECLOCALE='0', PYTHONUTF8='0')
            if encoding is None:
                env.pop('PYTHONIOENCODING', None)
            else:
                env['PYTHONIOENCODING'] = encoding
            result = subprocess.run(['bash', str(self.repo / 'deploy/setup.sh')], input=('\n'.join(replies)+'\n').encode('utf-8'), capture_output=True, env=env)
            self.assertEqual(result.returncode, 0, result.stderr.decode('ascii', errors='replace'))
            self.assertIn(b'UTF8_SUCCESS', result.stdout)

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
        for flags in [['--binary', str(self.binary)], ['add-dir'], ['add-log']]:
            result = subprocess.run(['bash', str(self.repo / 'deploy/setup.sh')] + flags, cwd=self.base, env=env, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(capture.read_text().splitlines(), [str((self.repo / 'deploy/setup.py').resolve())] + flags)
        self.assertFalse((self.base / 'config.json').exists())


if __name__ == '__main__':
    unittest.main()
