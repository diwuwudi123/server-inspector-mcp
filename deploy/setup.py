#!/usr/bin/env python3
"""Configure and activate this server-side clone without printing its secrets."""
import argparse
import configparser
import getpass
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import urllib.request

SUPERVISOR_CONFIG_DIR = Path('/etc/supervisor/conf.d')
PROGRAM = 'mcp-server'


class SetupError(Exception):
    pass


def ask(label, default='', secret=False):
    prompt = label + (f' [{default}]' if default and not secret else '') + ': '
    if secret and sys.stdin.isatty():
        value = getpass.getpass(prompt)
    else:
        print(prompt, end='', flush=True)
        value = sys.stdin.readline()
        if value == '':
            raise SetupError('input ended before configuration was complete')
        value = value.rstrip('\r\n')
    return value if value else default


def confirm(label):
    while True:
        value = ask(label + ' (y/N)').strip().lower()
        if value in ('', 'n', 'no', 'y', 'yes'):
            return value in ('y', 'yes')
        print('Please answer y or n.', file=sys.stderr)


def name(value, label):
    if not value or value in ('.', '..') or '/' in value or any(ord(c) < 32 or ord(c) == 127 for c in value):
        raise SetupError(label + ' must be a nonempty single name')
    return value


def supervisor_path(path):
    # Supervisor strips inline comments before parsing command quotes.
    value = str(path)
    if any(ord(c) < 32 or ord(c) == 127 for c in value) or ';' in value or '#' in value:
        raise SetupError('installation paths cannot contain control characters, semicolons or #')
    return value.replace('%', '%%')


def account(username):
    if not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_.-]{0,31}', username):
        raise SetupError('invalid runtime username')
    try:
        return pwd.getpwnam(username)
    except KeyError:
        raise SetupError('runtime account does not exist; create/authorize it first') from None


def prompt_log(logs, reserved=()):
    while True:
        value = ask('Directory alias (e.g. supervisor_conf; not a path)')
        try:
            alias = name(value, 'directory alias')
        except SetupError:
            print('Enter a single alias such as supervisor_conf; the absolute path is requested next.', file=sys.stderr)
            continue
        if alias in logs or alias in reserved:
            print('This alias is already configured; enter a distinct alias.', file=sys.stderr)
            continue
        break
    while True:
        root = ask('Absolute directory path (e.g. /etc/supervisor/conf.d/)')
        if Path(root).is_absolute():
            break
        print('Enter an absolute path beginning with /.', file=sys.stderr)
    logs[alias] = {'root': root, 'description': ask('What is this directory used for?')}
    return alias


def new_config():
    listen = ask('HTTP loopback listen address', '127.0.0.1:18080')
    token = ask('HTTP token (hidden; blank generates a random token)', secret=True) or secrets.token_urlsafe(32)
    config = {'http': {'listen': listen, 'token': token}, 'logs': {}, 'projects': {}, 'mysql': {'databases': {}}}
    while confirm('Add an independent directory (no project required)?'):
        prompt_log(config['logs'])
    while confirm('Add a project with directories?'):
        project = name(ask('Project ID'), 'project')
        if project in config['projects']:
            raise SetupError('project ID is already configured')
        description = ask('Project purpose/description')
        logs = {}
        while confirm('Add a directory to this project?'):
            prompt_log(logs, config['logs'])
        if not logs:
            raise SetupError('a directory group needs at least one directory')
        config['projects'][project] = {'description': description, 'logs': logs}
    while confirm('Add a MySQL database?'):
        database = name(ask('Actual database name'), 'database')
        if database in config['mysql']['databases']:
            raise SetupError('database is already configured')
        host = ask('MySQL host/IP', '127.0.0.1')
        if any(c in host for c in '()/?#@\r\n'):
            raise SetupError('invalid MySQL host')
        if ':' in host:
            try:
                ipaddress.IPv6Address(host)
            except ValueError:
                raise SetupError('invalid IPv6 host') from None
            host = '[' + host + ']'
        port = ask('MySQL port', '3306')
        if not port.isdecimal() or not 1 <= int(port) <= 65535:
            raise SetupError('invalid MySQL port')
        user = ask('MySQL username')
        if not user or any(c in user for c in ':@/\r\n'):
            raise SetupError('invalid MySQL username')
        password = ask('MySQL password (hidden)', secret=True)
        if any(c in password for c in '\r\n'):
            raise SetupError('password cannot contain a newline')
        tls = ask('MySQL TLS mode (true, false, skip-verify, preferred)', 'false')
        if tls not in ('true', 'false', 'skip-verify', 'preferred'):
            raise SetupError('invalid MySQL TLS mode')
        # The Go MySQL driver parses credentials before the final @tcp(...)/ delimiter.
        from urllib.parse import quote
        dsn = f'{user}:{password}@tcp({host}:{port})/{quote(database, safe="")}?timeout=5s&readTimeout=5s&writeTimeout=5s&tls={tls}'
        config['mysql']['databases'][database] = {'dsn': dsn}
    return config


def source_count(config):
    try:
        return (len(config.get('logs') or {}) + sum(len(p.get('logs') or {}) for p in (config.get('projects') or {}).values())
                + len((config.get('mysql') or {}).get('databases') or {}) + bool((config.get('mysql') or {}).get('database')))
    except (AttributeError, TypeError):
        raise SetupError('invalid data source configuration; existing config was preserved') from None


def run_checked(args, label, **kwargs):
    # Compiler/validator/Supervisor diagnostics may contain arbitrary data. Keep the boundary concise.
    result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kwargs)
    if result.returncode:
        raise SetupError(label + ' failed; existing service was not reported as healthy')
    return result.stdout


def runtime_options(owner):
    if os.geteuid() == owner.pw_uid:
        return {}
    return {'user': owner.pw_uid, 'group': owner.pw_gid,
            'extra_groups': os.getgrouplist(owner.pw_name, owner.pw_gid)}


def render_supervisor(repo, owner):
    template = (repo / 'deploy/supervisor.conf').read_text(encoding='utf-8')
    replacements = {'__APP_DIR__': supervisor_path(repo),
                    '__COMMAND__': supervisor_path(' '.join(shlex.quote(str(v)) for v in [repo / 'bin/server-inspector', '-config', repo / 'config.json', '-transport', 'http'])),
                    '__RUN_USER__': owner.pw_name,
                    '__LOG_DIR__': supervisor_path(repo / 'runtime-logs')}
    for key, value in replacements.items():
        template = template.replace(key, value)
    return template


def check_health(config_path):
    settings = json.loads(config_path.read_text(encoding='utf-8'))['http']
    request = urllib.request.Request('http://' + (settings.get('listen') or '127.0.0.1:18080') + '/healthz', headers={'Authorization': 'Bearer ' + settings['token']})
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    for attempt in range(20):
        try:
            with opener.open(request, timeout=2) as response:
                if response.status == 200 and json.loads(response.read(4096)) == {'service': 'server-inspector', 'status': 'ok', 'transport': 'http'}:
                    return
        except Exception:
            pass
        time.sleep(1)
    raise SetupError('authenticated HTTP health check failed; inspect runtime-logs/supervisor.stderr.log')


def write_private_config(path, data, uid, gid):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(descriptor, 'wb') as handle:
        handle.write(data)
        os.fchown(handle.fileno(), uid, gid)


def restart_service(config_path):
    run_checked(['supervisorctl', 'restart', PROGRAM], 'Supervisor restart')
    status = run_checked(['supervisorctl', 'status', PROGRAM], 'Supervisor status').decode()
    if not re.match(r'^mcp-server\s+RUNNING(?:\s|$)', status):
        raise SetupError('Supervisor did not report mcp-server RUNNING')
    check_health(config_path)


def add_log(repo):
    supervisor_path(repo)
    config_path = repo / 'config.json'
    binary = repo / 'bin/server-inspector'
    if config_path.is_symlink() or not config_path.is_file():
        raise SetupError('add-dir requires an existing regular clone/config.json; run setup first')
    if (repo / 'bin').is_symlink() or binary.is_symlink() or not binary.is_file() or not os.access(binary, os.X_OK):
        raise SetupError('add-dir requires clone/bin/server-inspector; run setup first')
    original = config_path.read_bytes()
    metadata = config_path.stat()
    try:
        config = json.loads(original)
        if not isinstance(config, dict) or (config.get('logs') is not None and not isinstance(config['logs'], dict)):
            raise ValueError()
        owner = account(pwd.getpwuid(metadata.st_uid).pw_name)
        reserved = {alias for project in (config.get('projects') or {}).values() for alias in ((project or {}).get('logs') or {})}
        if config.get('logs') is None:
            config['logs'] = {}
    except (ValueError, KeyError, AttributeError, TypeError):
        raise SetupError('existing config.json is invalid; it was preserved') from None
    service_file = SUPERVISOR_CONFIG_DIR / 'mcp-server.conf'
    installed = service_file.exists()
    if service_file.is_symlink():
        raise SetupError('refusing a symlink Supervisor configuration')
    if installed:
        service = configparser.ConfigParser()
        try:
            service.read(service_file, encoding='utf-8')
            if service.get('program:mcp-server', 'directory') != str(repo):
                raise SetupError('mcp-server is installed for a different clone; use that clone or run setup here first')
        except configparser.Error:
            raise SetupError('cannot verify the installed Supervisor configuration; config was preserved') from None
        if not shutil.which('supervisorctl'):
            raise SetupError('supervisorctl is required to activate this installed service')
        run_checked(['supervisorctl', 'pid'], 'Supervisor connection')
    alias = prompt_log(config.setdefault('logs', {}), reserved)
    with tempfile.TemporaryDirectory(prefix='.setup.', dir=repo) as temporary:
        stage = Path(temporary)
        stage.chmod(0o755)
        prepared = stage / 'config.json'
        data = (json.dumps(config, ensure_ascii=False, indent=2) + '\n').encode()
        write_private_config(prepared, data, metadata.st_uid, metadata.st_gid)
        run_checked([str(binary), '-config', str(prepared), '-transport', 'http', '-check-config'],
                    'File directory configuration validation as runtime account', **runtime_options(owner))
        if config_path.is_symlink() or config_path.read_bytes() != original:
            raise SetupError('config.json changed during add-log; no update was applied')
        os.replace(prepared, config_path)
    if installed:
        try:
            restart_service(config_path)
        except SetupError:
            raise SetupError('directory configuration saved, but service activation failed; inspect runtime-logs and rerun setup or restart mcp-server') from None
        print('Directory added; mcp-server RUNNING; authenticated HTTP health check passed.')
    else:
        print('Directory added to config.json; service is not installed. Run bash deploy/setup.sh to activate it.')
    print('Source alias: ' + alias)


def install(repo, supplied_binary=None):
    supervisor_path(repo)
    for path in [repo / 'bin', repo / 'config.json', repo / 'runtime-logs', SUPERVISOR_CONFIG_DIR / 'mcp-server.conf']:
        if path.is_symlink():
            raise SetupError('refusing a symlink binary/config/log/service path')
    if not shutil.which('supervisorctl'):
        raise SetupError('Supervisor is required. On Debian/Ubuntu: apt-get install supervisor && systemctl enable --now supervisor. This installer expects /etc/supervisor/conf.d/*.conf; other layouts must configure that include first.')
    if not SUPERVISOR_CONFIG_DIR.is_dir():
        raise SetupError('Supervisor must include /etc/supervisor/conf.d/*.conf; configure that include directory first, then rerun setup')
    # This read-only probe happens before collecting secrets or changing existing service files.
    run_checked(['supervisorctl', 'pid'], 'Supervisor connection')
    binary = Path(supplied_binary).expanduser().absolute() if supplied_binary else None
    if binary and (not binary.is_file() or binary.is_symlink() or not os.access(binary, os.X_OK)):
        raise SetupError('--binary must point to an executable regular Linux server-inspector binary')
    if not binary and not shutil.which('go'):
        raise SetupError('Go is required to build this clone (version in go.mod); install it from https://go.dev/dl/ or rerun: bash deploy/setup.sh --binary /absolute/prebuilt/server-inspector')
    config_path = repo / 'config.json'
    if config_path.exists():
        if not config_path.is_file():
            raise SetupError('config.json must be a regular file')
        original = config_path.read_bytes()
        try:
            config = json.loads(original)
            default_user = pwd.getpwuid(config_path.stat().st_uid).pw_name
        except (ValueError, KeyError):
            raise SetupError('existing config.json is invalid; fix it manually, then rerun (it was preserved)') from None
        print('Existing config.json will be preserved; edit it separately to change data sources.')
    else:
        original = None
        config = new_config()
        default_user = os.environ.get('SUDO_USER') or pwd.getpwuid(os.getuid()).pw_name
    if not isinstance(config, dict) or not source_count(config):
        raise SetupError('configure at least one directory or MySQL database')
    owner = account(ask('Existing Linux runtime account (needs access to configured directories)', default_user))
    template = render_supervisor(repo, owner)
    with tempfile.TemporaryDirectory(prefix='.setup.', dir=repo) as temporary:
        stage = Path(temporary)
        stage.chmod(0o755)
        candidate = stage / 'server-inspector'
        if binary:
            shutil.copyfile(binary, candidate)
        else:
            print('Building server-inspector from this clone...')
            env = os.environ.copy()
            env.update(GOTOOLCHAIN='local', GOWORK='off', CGO_ENABLED='0')
            run_checked(['go', 'build', '-buildvcs=false', '-trimpath', '-o', str(candidate), '.'], 'Go build (check Go version/dependencies)', cwd=repo, env=env)
        candidate.chmod(0o755)
        prepared_config = stage / 'config.json'
        write_private_config(prepared_config, original if original is not None else (json.dumps(config, ensure_ascii=False, indent=2) + '\n').encode(), owner.pw_uid, owner.pw_gid)
        run_checked([str(candidate), '-config', str(prepared_config), '-transport', 'http', '-check-config'],
                    'Configuration validation as runtime account (check config, HTTP settings and clone directory access)', **runtime_options(owner))
        # Nothing above this point replaces a running binary/configuration or touches Supervisor.
        (repo / 'bin').mkdir(mode=0o755, exist_ok=True)
        logs = repo / 'runtime-logs'
        logs.mkdir(mode=0o755, exist_ok=True)
        os.chown(logs, owner.pw_uid, owner.pw_gid)
        os.replace(candidate, repo / 'bin/server-inspector')
        if original is None:
            os.replace(prepared_config, config_path)
        else:
            # Keep exact config bytes and the selected owner; tighten permissions to the documented private mode.
            config_path.chmod(0o600)
            if config_path.stat().st_uid != owner.pw_uid:
                os.chown(config_path, owner.pw_uid, owner.pw_gid)
        target = SUPERVISOR_CONFIG_DIR / 'mcp-server.conf'
        with tempfile.NamedTemporaryFile(prefix='.mcp-server.', dir=SUPERVISOR_CONFIG_DIR, delete=False) as handle:
            service_file = Path(handle.name)
            try:
                handle.write(template.encode())
                handle.flush()
                os.fchmod(handle.fileno(), 0o644)
                os.replace(service_file, target)
            finally:
                service_file.unlink(missing_ok=True)
    run_checked(['supervisorctl', 'reread'], 'Supervisor reread')
    run_checked(['supervisorctl', 'update', PROGRAM], 'Supervisor update')
    restart_service(config_path)
    print('mcp-server RUNNING; authenticated HTTP health check passed.')
    print('Installation: ' + str(repo))
    print('MCP URL on this server: http://' + (config['http'].get('listen') or '127.0.0.1:18080') + '/mcp')
    print('Token remains in private config.json; it was not printed. Health does not verify database/log access.')


def main():
    parser = argparse.ArgumentParser(description='Install and start this clone on the current Linux server.')
    parser.add_argument('action', nargs='?', choices=['install', 'add-dir', 'add-log'], default='install', help='install (default), or add one independent file directory to existing config')
    parser.add_argument('--binary', help='existing executable server-inspector binary; skips Go build')
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise SetupError('run with sudo bash deploy/setup.sh')
    repo = Path(__file__).resolve().parent.parent
    if args.action in ('add-dir', 'add-log'):
        if args.binary:
            raise SetupError('add-dir uses the existing installed binary; omit --binary')
        add_log(repo)
    else:
        install(repo, args.binary)


if __name__ == '__main__':
    try:
        main()
    except UnicodeError:
        print('setup: invalid text encoding; use UTF-8 terminal input/configuration and rerun bash deploy/setup.sh (details withheld)', file=sys.stderr)
        sys.exit(1)
    except (SetupError, OSError, ValueError, TypeError, AttributeError, KeyError, configparser.Error) as error:
        # OS exceptions can echo credential-bearing config/binary names or arbitrary subprocess text.
        print('setup: ' + (str(error) if isinstance(error, SetupError) else 'installation failed; check paths, permissions and configuration (details withheld)'), file=sys.stderr)
        sys.exit(1)
