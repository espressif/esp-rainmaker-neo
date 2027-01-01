# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Offline tests for the command tree, the shell and the formatter.

Nothing here reaches AWS or a deployment: the point is that the surface — commands, flags, exit
codes, and the shell's error containment — holds without one.
"""

import base64
import json
import os
import sys
import tomllib
import types
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace

import click
import pytest
from botocore.credentials import Credentials
from botocore.exceptions import ClientError, ProfileNotFound
from click.testing import CliRunner
from esp_morpheus.cli import output, shell
from esp_morpheus.cli.context import Session, pass_device
from esp_morpheus.cli.main import admin, cli, device, user
from esp_morpheus.outputs import OutputsError
from esp_morpheus.sdk.user import User as SdkUser


@pytest.fixture
def run():
    runner = CliRunner()
    return lambda *args, **kwargs: runner.invoke(cli, list(args), **kwargs)


@pytest.fixture(autouse=True)
def plain_output():
    output.configure(json_mode=False, verbose=0)


@pytest.fixture(autouse=True)
def isolated_config(tmp_path, monkeypatch):
    """Configs under tmp_path, the fake deployment as the default outputs and an empty S3, so no test reads the developer's deployment or reaches AWS."""
    from esp_morpheus import outputs
    from esp_morpheus.cli.admin import configsync

    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    default_outputs = tmp_path / 'default-outputs.json'
    default_outputs.write_text(json.dumps(OUTPUTS))
    monkeypatch.setattr(outputs, 'DEFAULT_OUTPUTS_FILE', str(default_outputs))
    s3 = MockS3()
    monkeypatch.setattr(configsync, '_s3_client', lambda region: s3)
    return s3


# --- the tree ---------------------------------------------------------------

@pytest.mark.parametrize('args', [
    ['--help'],
    ['user', '--help'],
    ['device', '--help'],
    ['admin', '--help'],
    ['admin', 'guide', '--help'],
    ['admin', 'test-data', '--help'],
    ['admin', 'bot-user', '--help'],
    ['admin', 'platforms', '--help'],
    ['admin', 'clients', '--help'],
    ['admin', 'claiming', 'quota-overrides', '--help'],
    ['admin', 'providers', '--help'],
    ['admin', 'integrations', 'alexa', '--help'],
    ['admin', 'test-data', 'gen-device', '--help'],
    ['admin', 'sidewalk-sim', '--help'],
    ['user', 'someone', 'api', '--help'],
    ['user', 'someone', 'group', '--help'],
    ['user', 'someone', 'group', 'subgroup', '--help'],
    ['user', 'someone', 'group', 'custom-data', '--help'],
    ['user', 'someone', 'group', 'subgroup', 'custom-data', '--help'],
    ['user', 'someone', 'custom-data', '--help'],
    ['user', 'someone', 'group', 'users', '--help'],
    ['user', 'someone', 'matter', '--help'],
    ['user', 'someone', 'node', '--help'],
    ['user', 'someone', 'sharing', '--help'],
    ['user', 'someone', 'sharing', 'received', '--help'],
    ['user', 'someone', 'sharing', 'sent', '--help'],
    ['user', 'someone', 'sharing', 'withdraw', '--help'],
    ['user', 'someone', 'push', '--help'],
    ['device', 'node_light', 'subscribe', '--help'],
])
def test_help_needs_no_deployment(run, args):
    """Help renders everywhere without credentials or an outputs file."""
    result = run(*args)
    assert result.exit_code == 0, result.output


def test_a_sharing_request_names_its_sender_and_expiry_with_fallbacks():
    from esp_morpheus.cli.sharing import _expires, _primary

    assert _primary({'primary_email': 'owner@example.com', 'primary_user_id': 'u1'}) == 'owner@example.com'
    assert _primary({'primary_email': '', 'primary_phone_number': '+14155550100', 'primary_user_id': 'u1'}) == '+14155550100'
    assert _primary({'primary_user_id': 'u1'}) == 'u1'
    assert _primary({}) == '-'
    assert _expires(1_000 + 18 * 3600, now=1_000).endswith('(in 18h)')
    assert _expires(1_000 + 6 * 86400 + 60, now=1_000).endswith('(in 6d)')
    assert _expires(1_000 + 30, now=1_000).endswith('(in 1m)')
    assert _expires(1_000, now=2_000).endswith('(expired)')
    assert _expires(None) == '-'


class _Response:
    def __init__(self, status_code, body):
        self.status_code, self.text = status_code, json.dumps(body)

    def json(self):
        return json.loads(self.text)


def test_an_api_failure_names_the_action_status_and_api_message():
    with pytest.raises(output.CommandError) as failed:
        output.fail_response('accept sharing request r1', _Response(404, {'message': 'Not found'}))
    assert failed.value.format_message() == 'Failed to accept sharing request r1: 404 Not found'
    assert failed.value.exit_code == output.EXIT_FAILURE

    with pytest.raises(output.AuthError):
        output.fail_response('list users of group g1', _Response(403, {'message': 'Forbidden'}))


def test_unknown_command_is_a_usage_error(run):
    result = run('user', 'someone', 'no-such-command')
    assert result.exit_code == output.EXIT_USAGE


def test_version(run):
    assert run('--version').exit_code == 0


def test_the_console_script_is_esp_morpheus():
    pyproject = tomllib.loads((Path(__file__).parents[1] / 'pyproject.toml').read_text())
    assert pyproject['project']['scripts'] == {'esp-morpheus': 'esp_morpheus.cli.main:main'}


def test_the_privileged_surface_is_one_top_level_tree(run):
    """Every command that needs AWS credentials or the admin API sits under `admin`, so what the
    rest of the tree reaches is what an ordinary account reaches."""
    top = run('--help').output.split('Commands:')[1]
    assert 'admin' in top
    for moved in ('test-data', 'bot-user'):
        assert moved not in top
    assert 'admin' not in run('user', 'someone@example.com', '--help').output.split('Commands:')[1]


def test_admin_is_the_only_config_key_that_grants_the_admin_pool(outputs_file, tmp_path,
                                                                 monkeypatch):
    """`super_admin` was the pre-rename key, and its compatibility shim never worked: it read
    `admin` on both sides. Only `admin` grants the admin pool, so a stale entry is a plain user."""
    from esp_morpheus.cli.admin import _configured_admin

    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    (tmp_path / CONFIG_NAME).write_text(json.dumps({'users': [
        {'name': 'stale@example.com', 'password': 'pw', 'super_admin': True},
        {'name': 'boss@example.com', 'password': 'pw', 'admin': True}]}))
    session = Session(outputs_source=outputs_file)
    assert _configured_admin(session) == 'boss@example.com'
    assert session.get_user('boss@example.com').is_admin
    assert not session.get_user('stale@example.com').is_admin


def test_from_settings_signs_admins_and_end_users_into_their_own_pools():
    from esp_morpheus.outputs import RmngSettings
    from esp_morpheus.sdk.user import User

    outputs = {**OUTPUTS, 'espuser-base': {**OUTPUTS['espuser-base'], 'EspAdminUserPoolId': 'admin-pool',
                                           'EspAdminUserPoolClientId': 'admin-client', 'EspEndUserPoolId': 'end-pool'}}
    settings = RmngSettings.from_outputs(outputs)
    admin = User.from_settings(settings, 'boss@example.com', 'pw', is_admin=True)
    assert (admin.is_admin, admin.admin_client_id, admin.end_user_pool_id) == (True, 'admin-client', '')
    end_user = User.from_settings(settings, 'someone@example.com', 'pw')
    assert (end_user.is_admin, end_user.admin_client_id, end_user.end_user_pool_id) == (False, '', 'end-pool')
    assert end_user.iot_endpoint == 'iot.example.com'


def test_the_admin_identity_is_optional(run):
    """Half of these commands call AWS rather than the admin API, so a required identity would
    lock them out."""
    listing = run('admin', '--help').output
    assert '[IDENTITY] [OPTIONS] COMMAND' in listing and '--password' in listing


def test_a_first_word_that_names_a_command_is_that_command(run, outputs_file, tmp_path,
                                                           monkeypatch):
    """The identity being optional is what makes the word ambiguous: click would read `guide` as
    an identity and then find no command at all."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    selected = []
    monkeypatch.setattr(Session, 'select_user', lambda self, identity: selected.append(identity))

    assert run('--client-outputs', outputs_file, 'admin', 'guide', 'ios').exit_code == 0
    assert selected == []

    assert run('--client-outputs', outputs_file, 'admin', 'boss@example.com', 'guide',
               'ios').exit_code == 0
    assert selected == ['boss@example.com']


def test_a_mistyped_admin_command_says_it_was_read_as_the_identity(run, tmp_path, monkeypatch):
    """Any first word is a plausible identity, so a command that does not exist silently becomes
    one. The error has to say which way the line was read."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    result = run('admin', 'platfroms', 'list')
    assert result.exit_code == output.EXIT_USAGE
    assert "read as the identity ('platfroms')" in result.output


def test_a_group_option_after_the_identity_says_where_it_goes(run):
    """click stops parsing a group's options at its positional, so this would otherwise read as
    an unknown command and point at the wrong thing."""
    result = run('user', 'someone', '--password', 'pw', 'api')
    assert result.exit_code == output.EXIT_USAGE
    assert 'goes before the identity' in result.output


def test_guide_runs_without_authenticating(run, monkeypatch, tmp_path):
    """`guide` sits under `admin` because its steps end in an admin command, not because it needs
    anything: it must still run with no identity, no password and no credentials."""
    outputs = tmp_path / 'outputs.json'
    outputs.write_text(json.dumps({'rmng-base': {
        'StackRegion': 'us-east-1', 'StackAccountId': '1', 'IdentityPoolId': 'p',
        'ApiGatewayUrl': 'https://api', 'IoTEndpointUrl': 'iot', 'DefaultThingPolicyName': 'pol'}}))
    result = run('--client-outputs', str(outputs), 'admin', 'guide', 'ios')
    assert result.exit_code == 0
    assert 'Apple Push Notifications' in result.output


def test_guide_rejects_an_unknown_topic(run):
    assert run('admin', 'guide', 'nonsense').exit_code == output.EXIT_USAGE


# --- AWS credentials --------------------------------------------------------

OUTPUTS = {
    'rmng-base': {
        'StackRegion': 'ap-south-1', 'StackAccountId': '111122223333',
        'IdentityPoolId': 'ap-south-1:abc', 'ApiGatewayUrl': 'https://api.example.com',
        'IoTEndpointUrl': 'iot.example.com', 'DefaultThingPolicyName': 'DefaultThingPolicy',
    },
    'espuser-base': {'EspUserApiUrl': 'https://user.example.com/'},
}


# The file the fake deployment in OUTPUTS reads its test users and nodes from.
CONFIG_NAME = 'test_config.111122223333-ap-south-1.json'


@pytest.fixture
def outputs_file(tmp_path):
    path = tmp_path / 'rmng-outputs.json'
    path.write_text(json.dumps(OUTPUTS))
    return str(path)


def test_settings_load_without_touching_aws(outputs_file, monkeypatch):
    """Reading the outputs is file or HTTP I/O. Nothing about it needs a caller identity."""
    def explode(*args, **kwargs):
        raise AssertionError('verify_aws_identity must not run for a plain settings read')

    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', explode)
    session = Session(outputs_source=outputs_file)
    assert session.settings.account_id == '111122223333'


def test_user_context_needs_no_aws_credentials(outputs_file, monkeypatch):
    """An end user signs in against the deployment's own API and is handed credentials by it, so
    requiring ambient AWS credentials locks out every caller who legitimately has none."""
    def explode(*args, **kwargs):
        raise AssertionError('the user path must not require AWS credentials')

    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', explode)
    session = Session(outputs_source=outputs_file)
    session.password = 'secret'
    session.select_user('someone@example.com')
    assert session.user.username == 'someone@example.com'


def test_device_context_needs_no_aws_credentials(outputs_file, monkeypatch, tmp_path):
    """The device path is mutual-TLS MQTT, authenticated by the node's own certificate."""
    from esp_morpheus.cli import context as context_module

    def explode(*args, **kwargs):
        raise AssertionError('the device path must not require AWS credentials')

    monkeypatch.setattr(context_module, 'verify_aws_identity', explode)
    session = Session(outputs_source=outputs_file)
    session._config = {'ca_cert': 'ca', 'nodes': [
        {'thing_name': 'node_rsa', 'cert': 'cert', 'key': 'key'}]}
    session.select_device('node_rsa')
    assert session.device.node_thing_name == 'node_rsa'


def test_require_aws_verifies_once(outputs_file, monkeypatch):
    calls = []
    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', calls.append)
    session = Session(outputs_source=outputs_file)
    session.require_aws()
    session.require_aws()
    assert len(calls) == 1


def test_an_unusable_deployment_fails_the_command_not_the_process(outputs_file, monkeypatch):
    """OutputsError is a SystemExit, which no `except Exception` catches, so an expired token or a
    mismatched account used to end the whole REPL instead of the one command."""
    def reject(settings):
        raise OutputsError('could not verify AWS identity via STS: Token has expired')

    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', reject)
    session = Session(outputs_source=outputs_file)
    with pytest.raises(output.CommandError) as raised:
        session.require_aws()
    assert 'Token has expired' in raised.value.format_message()


def test_unreadable_outputs_fail_the_command_not_the_process(monkeypatch):
    monkeypatch.setattr('esp_morpheus.cli.context.RmngSettings.from_source',
                        lambda source: (_ for _ in ()).throw(OutputsError('missing StackRegion')))
    with pytest.raises(output.CommandError):
        _ = Session(outputs_source='rmng-outputs.json').settings


def test_no_outputs_named_and_no_local_file_targets_neo_public(tmp_path, monkeypatch):
    from esp_morpheus import outputs
    local = tmp_path / 'rmng-outputs.json'
    monkeypatch.setattr(outputs, 'DEFAULT_OUTPUTS_FILE', str(local))
    assert outputs.resolve_source() == outputs.NEO_PUBLIC_OUTPUTS_URL
    assert outputs.resolve_source(str(tmp_path / 'named.json')) == str(tmp_path / 'named.json')
    local.write_text('{}')
    assert outputs.resolve_source() == str(local)


# --- the admin context banner -----------------------------------------------

class BannerUser:
    def __init__(self, token=None):
        self.username = 'boss@example.com'
        self.token = token


class FakeBoto:
    """A boto3 session that hands over credentials but refuses to build a client."""

    def __init__(self, credentials=True):
        self.credentials = type('Credentials', (), {'method': 'sso'})() if credentials else None

    def get_credentials(self):
        return self.credentials

    def client(self, *args, **kwargs):
        raise AssertionError('the banner must not call AWS')


def test_the_banner_names_both_identities(outputs_file, monkeypatch, capsys):
    """`admin` holds two of them — the admin account and the ambient AWS credentials — and naming
    only one left the other to be guessed at."""
    from esp_morpheus.cli import admin as admin_module

    monkeypatch.setattr(admin_module, '_aws_row', lambda: ('sso, AWS_PROFILE=esp-test', 'account checked later'))
    session = Session(outputs_source=outputs_file)
    session.authenticated_user = lambda on_failure='raise': BannerUser(token='t')

    assert admin_module._print_context(session, 'boss@example.com') == 'boss@example.com'
    shown = capsys.readouterr().out
    assert '111122223333 / ap-south-1' in shown
    assert 'boss@example.com' in shown
    assert 'AWS_PROFILE=esp-test' in shown

    # The notes are a column of their own: two identities read as two, not as one run-on line.
    rows = [line for line in shown.splitlines() if line.startswith('  ')]
    assert len({len(line) - len(line.rsplit('   ', 1)[-1]) for line in rows}) == 1


def test_the_deployment_row_shortens_a_path_below_the_working_directory(tmp_path, monkeypatch):
    """The absolute path to an in-repo outputs file pushes every other note off the terminal."""
    from esp_morpheus.cli import admin as admin_module

    monkeypatch.chdir(tmp_path)
    inside = str(tmp_path / 'build' / 'rmng-outputs.json')
    assert admin_module._source_label(inside) == os.path.join('build', 'rmng-outputs.json')

    outside = str(tmp_path.parent / 'elsewhere.json')
    assert admin_module._source_label(outside) == outside
    assert admin_module._source_label('https://x/out.json') == 'https://x/out.json'


def test_the_banner_reports_a_deployment_it_could_not_read(monkeypatch, capsys, tmp_path):
    """No outputs file is a state the prompt still opens in, so the banner reports it rather than
    aborting — and signs nobody in, because the admin pool is named by the outputs."""
    from esp_morpheus.cli import admin as admin_module

    def explode(on_failure='raise'):
        raise AssertionError('an unresolved deployment cannot sign anybody in')

    monkeypatch.setattr(admin_module, '_aws_row', lambda: ('sso', ''))
    session = Session(outputs_source=str(tmp_path / 'absent.json'))
    session.authenticated_user = explode

    assert admin_module._print_context(session, 'boss@example.com') is None
    shown = capsys.readouterr().out
    assert 'unresolved' in shown and 'absent.json' in shown


def test_the_banner_says_where_an_admin_comes_from(outputs_file, monkeypatch, capsys):
    """Half of these commands need no admin account, so none selected is a state, not an error."""
    from esp_morpheus.cli import admin as admin_module

    monkeypatch.setattr(admin_module, '_aws_row', lambda: ('sso', ''))
    assert admin_module._print_context(Session(outputs_source=outputs_file), None) is None
    assert 'esp-morpheus admin <identity>' in capsys.readouterr().out


def test_the_banner_names_a_sign_in_that_failed(outputs_file, monkeypatch, capsys):
    """The prompt opens either way: an admin that does not exist yet is created from inside it."""
    from esp_morpheus.cli import admin as admin_module

    monkeypatch.setattr(admin_module, '_aws_row', lambda: ('sso', ''))
    session = Session(outputs_source=outputs_file)
    session.authenticated_user = lambda on_failure='raise': BannerUser()

    assert admin_module._print_context(session, 'boss@example.com') == 'boss@example.com'
    assert 'sign-in failed' in capsys.readouterr().out


def test_the_banner_reports_credentials_without_reaching_aws(monkeypatch):
    """Resolving them for real would force credentials on a prompt whose admin half needs none."""
    from esp_morpheus.cli import admin as admin_module

    monkeypatch.setenv('AWS_PROFILE', 'esp-test')
    monkeypatch.setattr(admin_module.boto3.session, 'Session', lambda: FakeBoto())
    assert 'AWS_PROFILE=esp-test' in admin_module._aws_row()[0]

    monkeypatch.setattr(admin_module.boto3.session, 'Session', lambda: FakeBoto(credentials=False))
    assert 'none found' in admin_module._aws_row()[0]


def test_the_banner_reports_credentials_it_could_not_load(monkeypatch):
    """An expired SSO token or an unknown profile raises here; the prompt still has to open."""
    from esp_morpheus.cli import admin as admin_module

    def reject():
        raise ProfileNotFound(profile='gone')

    monkeypatch.setattr(admin_module.boto3.session, 'Session', reject)
    assert 'unusable' in admin_module._aws_row()[0]


def test_the_shell_survives_a_stray_process_exit():
    """A library that calls sys.exit must not take the session with it."""
    @click.command('boom')
    def boom():
        raise SystemExit('Error: something exited')

    group = click.Group('root', commands={'boom': boom})
    shell.dispatch(group, click.Context(group), ['boom'])


def test_there_is_no_way_to_skip_the_account_check(run):
    """The check only runs for commands that create, delete or sweep real resources, so an escape
    hatch would only ever weaken it where a wrong account is unrecoverable."""
    assert '--skip-account-check' not in run('--help').output
    assert run('--skip-account-check', 'admin', 'test-data', 'setup').exit_code == output.EXIT_USAGE


# --- password verification --------------------------------------------------

class FakeUser:
    """A User that signs in only when handed the right password."""

    def __init__(self, correct='right', username='someone@example.com'):
        self.username = username
        self.password = 'wrong'
        self.correct = correct
        self.token = None
        self.attempts = []

    def get_cognito_token(self):
        self.attempts.append(self.password)
        self.token = 'a-token' if self.password == self.correct else None
        return self.token


@pytest.fixture
def signed_in(outputs_file, monkeypatch):
    def build(user, typed=()):
        session = Session(outputs_source=outputs_file)
        session._user = user
        session._user_identity = user.username
        session._password_prompted = bool(typed)
        typed = list(typed)
        monkeypatch.setattr('esp_morpheus.cli.context.getpass.getpass',
                            lambda prompt: typed.pop(0))
        return session
    return build


def test_a_correct_password_signs_in_once(signed_in):
    user = FakeUser()
    user.password = 'right'
    assert signed_in(user).authenticated_user() is user
    assert user.attempts == ['right']


def test_a_typed_password_can_be_retyped(signed_in):
    """A typo at the prompt is recoverable; the alternative is finding out after the shell opens."""
    user = FakeUser()
    session = signed_in(user, typed=['still-wrong', 'right'])
    assert session.authenticated_user() is user
    assert user.attempts == ['wrong', 'still-wrong', 'right']


def test_retries_are_bounded(signed_in):
    user = FakeUser(correct='never-typed')
    session = signed_in(user, typed=['nope', 'nope-again'])
    with pytest.raises(output.AuthError):
        session.authenticated_user()
    assert len(user.attempts) == 3


def test_a_password_from_a_script_is_not_re_prompted(signed_in):
    """--password and RMNG_PASSWORD come from something that cannot answer a prompt."""
    user = FakeUser(correct='never')
    session = signed_in(user)          # not prompted for
    with pytest.raises(output.AuthError) as caught:
        session.authenticated_user()
    assert caught.value.exit_code == output.EXIT_AUTH
    assert user.attempts == ['wrong']


def test_the_shell_warns_instead_of_aborting(signed_in):
    """An account that does not exist yet cannot sign in, and `auth` from the prompt creates it."""
    user = FakeUser(correct='never')
    session = signed_in(user)
    assert session.authenticated_user(on_failure='warn') is user


def test_an_already_signed_in_user_is_not_re_authenticated(signed_in):
    user = FakeUser()
    user.token = 'a-token'
    signed_in(user).authenticated_user()
    assert user.attempts == []


class NewAccount:
    """An account that does not exist until it is provisioned."""

    username = 'new@example.com'
    is_admin = False

    def __init__(self):
        self.exists = False
        self.provisioned = 0

    def get_aws_credentials(self):
        return self.exists

    def register_user_via_lambda(self, email=None):
        self.provisioned += 1
        self.exists = True


def test_auth_provisions_an_account_that_does_not_exist_yet():
    """The first sign-in for a new account necessarily fails, and provisioning is what creates it,
    so treating that failure as fatal left no way to make one."""
    from esp_morpheus.cli.user import auth

    user = NewAccount()
    auth.callback.__wrapped__(user)
    assert user.provisioned == 1 and user.exists


def test_auth_reports_an_account_it_could_not_sign_in(capsys):
    from esp_morpheus.cli.user import auth

    user = NewAccount()
    user.register_user_via_lambda = lambda email=None: None   # provisioning does not take
    with pytest.raises(output.AuthError) as caught:
        auth.callback.__wrapped__(user)
    assert caught.value.exit_code == output.EXIT_AUTH


def test_auth_does_not_pre_verify_the_password(monkeypatch):
    """`auth` must reach Session.user, not authenticated_user, or it can never create an account."""
    def explode(*args, **kwargs):
        raise AssertionError('auth must not require a working sign-in first')

    monkeypatch.setattr(Session, 'authenticated_user', explode)
    session = Session()
    session._user = NewAccount()
    session._user_identity = 'new@example.com'
    assert session.user.username == 'new@example.com'


# --- gen-device -------------------------------------------------------------

def test_gen_device_stdout_prints_the_material_and_writes_nothing(run, tmp_path, monkeypatch):
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    result = run('admin', 'test-data', 'gen-device', 'node_test', 'ec', '--stdout')
    assert result.exit_code == 0
    assert 'BEGIN CERTIFICATE' in result.output
    assert not (tmp_path / CONFIG_NAME).exists()


def test_gen_device_appends_to_test_config(run, tmp_path, monkeypatch):
    """The point of the command: the node is usable as `esp-morpheus device <index>` straight after."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    config = tmp_path / CONFIG_NAME
    config.write_text(json.dumps({'nodes': [{'thing_name': 'node_ec', 'cert': 'c', 'key': 'k'}]}))

    assert run('admin', 'test-data', 'gen-device', 'node_test', 'ec').exit_code == 0
    nodes = json.loads(config.read_text())['nodes']
    assert [n['thing_name'] for n in nodes] == ['node_ec', 'node_test']
    assert 'BEGIN CERTIFICATE' in nodes[1]['cert']


def test_gen_device_seeds_the_defaults_when_there_is_no_config(run, tmp_path, monkeypatch):
    """`test-data setup` writes the same defaults, so dead-ending the caller there would reach a
    larger side effect than doing it here."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    assert run('admin', 'test-data', 'gen-device', 'node_test', 'ec').exit_code == 0
    config = json.loads((tmp_path / CONFIG_NAME).read_text())
    assert config['users'] and config['ca_cert']
    assert config['nodes'][-1]['thing_name'] == 'node_test'


def test_gen_device_refuses_to_overwrite_without_force(run, tmp_path, monkeypatch):
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    config = tmp_path / CONFIG_NAME
    config.write_text(json.dumps({'nodes': [{'thing_name': 'node_test', 'cert': 'c', 'key': 'k'}]}))

    result = run('admin', 'test-data', 'gen-device', 'node_test', 'ec')
    assert result.exit_code == output.EXIT_FAILURE
    assert json.loads(config.read_text())['nodes'][0]['cert'] == 'c'


def test_gen_device_force_keeps_the_other_node_fields(run, tmp_path, monkeypatch):
    """A regenerated certificate must not drop the association the entry already carried."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    config = tmp_path / CONFIG_NAME
    config.write_text(json.dumps({'nodes': [
        {'thing_name': 'node_test', 'cert': 'c', 'key': 'k',
         'associate_to': 'test-user1@example.com', 'node_cfg': 'node_config_va_multi.json'}]}))

    assert run('admin', 'test-data', 'gen-device', 'node_test', 'ec', '--force').exit_code == 0
    entry = json.loads(config.read_text())['nodes'][0]
    assert 'BEGIN CERTIFICATE' in entry['cert']
    assert entry['associate_to'] == 'test-user1@example.com'
    assert entry['node_cfg'] == 'node_config_va_multi.json'


def test_gen_device_rejects_a_bad_key_type(run):
    assert run('admin', 'test-data', 'gen-device', 'node_test', 'dsa').exit_code == output.EXIT_USAGE


# --- test_config.json in S3 -------------------------------------------------

class MockS3:
    """One object in one bucket, with S3's conditional-write semantics."""

    def __init__(self):
        self.body = None
        self.metadata = None
        self.version = 0
        self.buckets = set()

    @staticmethod
    def _error(code):
        return ClientError({'Error': {'Code': code}}, 'S3')

    def _etag(self):
        return f'"v{self.version}"'

    def head_object(self, Bucket, Key):
        if self.body is None:
            raise self._error('404')
        return {'Metadata': dict(self.metadata), 'ETag': self._etag()}

    def get_object(self, Bucket, Key):
        body = self.body
        return {'Body': type('Body', (), {'read': lambda self: body})()}

    def put_object(self, Bucket, Key, Body, Metadata, IfMatch=None, IfNoneMatch=None, **kwargs):
        if (IfNoneMatch and self.body is not None) or (IfMatch and IfMatch != self._etag()):
            raise self._error('PreconditionFailed')
        self.body, self.metadata = Body, Metadata
        self.version += 1

    def create_bucket(self, Bucket, **kwargs):
        if Bucket in self.buckets:
            raise self._error('BucketAlreadyOwnedByYou')
        self.buckets.add(Bucket)

    def put_public_access_block(self, **kwargs):
        pass

    def put_bucket_versioning(self, **kwargs):
        pass

    def put_bucket_policy(self, **kwargs):
        pass

    def remote(self):
        return json.loads(self.body)


@pytest.fixture
def s3_sync(tmp_path, isolated_config, outputs_file):
    """configsync.sync against the mock S3, with test_config.json under tmp_path."""
    from esp_morpheus.cli.admin import configsync

    def sync():
        configsync.sync(Session(outputs_source=outputs_file))

    sync.s3 = isolated_config
    sync.config = tmp_path / CONFIG_NAME
    sync.local = lambda: json.loads(sync.config.read_text())
    sync.write = lambda config: sync.config.write_text(json.dumps(config))
    return sync


STAMP = {'account_id': '111122223333', 'region': 'ap-south-1'}


def test_setup_uploads_the_config_it_generates(s3_sync):
    s3_sync()
    local = s3_sync.local()
    assert local['deployment'] == STAMP
    assert s3_sync.s3.remote()['users'] == local['users']
    assert 'synced_sha256' not in s3_sync.s3.remote()


def test_setup_fetches_a_lost_config_instead_of_generating_one(s3_sync):
    """The original bug: fresh passwords for users that already exist with the old ones."""
    s3_sync()
    uploaded = s3_sync.s3.remote()
    s3_sync.config.unlink()
    s3_sync()
    assert s3_sync.local()['users'] == uploaded['users']
    assert s3_sync.s3.version == 1


def test_setup_leaves_a_matching_config_alone(s3_sync):
    s3_sync()
    s3_sync()
    assert s3_sync.s3.version == 1


def test_setup_uploads_a_local_edit(s3_sync):
    """gen-device, bot-user and ses-sender add to the local file; the next setup carries that to S3."""
    s3_sync()
    s3_sync.write({**s3_sync.local(), 'ci_bot_user': 'rmng-ci'})
    s3_sync()
    assert s3_sync.s3.remote()['ci_bot_user'] == 'rmng-ci'


def test_setup_fetches_a_newer_s3_copy(s3_sync):
    s3_sync()
    newer = {**s3_sync.s3.remote(), 'ci_bot_user': 'rmng-ci'}
    s3_sync.s3.body = json.dumps(newer).encode()
    s3_sync.s3.metadata = {'content-sha256': 'newer'}
    s3_sync()
    assert s3_sync.local()['ci_bot_user'] == 'rmng-ci'


def test_setup_refuses_when_both_sides_changed(s3_sync):
    s3_sync()
    s3_sync.s3.metadata = {'content-sha256': 'newer'}
    s3_sync.write({**s3_sync.local(), 'ci_bot_user': 'local'})
    with pytest.raises(output.CommandError, match='both changed'):
        s3_sync()
    assert s3_sync.local()['ci_bot_user'] == 'local'


def test_setup_replaces_an_unstamped_config_with_the_s3_copy(s3_sync):
    """A file from before the stamp could belong to any account, so S3 wins."""
    s3_sync()
    uploaded = s3_sync.s3.remote()
    s3_sync.write({'users': [{'name': 'u@example.com', 'password': 'p'}]})
    s3_sync()
    assert s3_sync.local()['users'] == uploaded['users']
    assert s3_sync.s3.version == 1


def test_setup_replaces_an_unstamped_config_when_s3_has_none(s3_sync):
    s3_sync.write({'users': [{'name': 'u@example.com', 'password': 'p'}]})
    s3_sync()
    assert s3_sync.local()['deployment'] == STAMP
    assert s3_sync.s3.remote()['users'] != [{'name': 'u@example.com', 'password': 'p'}]


def test_a_config_stamped_for_another_account_is_refused(outputs_file, tmp_path, monkeypatch):
    """Checked on every command from the local file alone, so no command reads S3."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    (tmp_path / CONFIG_NAME).write_text(json.dumps({
        'deployment': {'account_id': '123456789012', 'region': 'ap-south-1'}, 'users': []}))
    with pytest.raises(output.CommandError, match='123456789012'):
        _ = Session(outputs_source=outputs_file).config


@pytest.fixture
def per_deployment(tmp_path, outputs_file):
    session = lambda: Session(outputs_source=outputs_file)  # noqa: E731
    session.path = tmp_path / CONFIG_NAME
    return session


def test_each_deployment_has_its_own_config(per_deployment):
    assert per_deployment().config_path() == per_deployment.path


def test_a_missing_config_is_fetched_from_s3(per_deployment, isolated_config):
    """The first use of a deployment on this machine; later commands read only the local file."""
    isolated_config.body = json.dumps({'deployment': STAMP, 'users': [{'name': 'u@example.com'}]}).encode()
    isolated_config.metadata = {'content-sha256': 'x'}
    assert per_deployment().config['users'] == [{'name': 'u@example.com'}]
    assert per_deployment.path.exists()


def test_a_failed_fetch_leaves_the_command_running(per_deployment, monkeypatch):
    """`user` and `device` need no AWS credentials, so a fetch without them must not fail the command."""
    from botocore.exceptions import NoCredentialsError
    from esp_morpheus.cli.admin import configsync

    def no_credentials(**kwargs):
        raise NoCredentialsError()

    monkeypatch.setattr(configsync, '_s3_client', lambda region: type('S3', (), {'head_object': staticmethod(no_credentials)})())
    assert per_deployment().config == {}


def test_bucket_name_is_account_regional():
    from esp_morpheus.cli.admin.configsync import bucket_name
    settings = type('Settings', (), {'account_id': '111122223333', 'region': 'ap-south-1'})()
    assert bucket_name(settings) == 'rmng-test-config-111122223333-ap-south-1-an'


# --- bot-user ---------------------------------------------------------------

class FakeIam:
    """The IAM surface `bot-user` uses, recording every call."""

    def __init__(self, existing=()):
        self.users = {name: {'keys': ['AKIAOLD'], 'policies': []} for name in existing}
        self.calls = []
        self._next_key = 0

    def _record(self, name, **kwargs):
        self.calls.append((name, kwargs))

    def get_user(self, UserName):
        if UserName not in self.users:
            raise ClientError({'Error': {'Code': 'NoSuchEntity'}}, 'GetUser')
        return {'User': {'UserName': UserName}}

    def create_user(self, UserName, Tags=None):
        self._record('create_user', UserName=UserName)
        self.users[UserName] = {'keys': [], 'policies': []}

    def attach_user_policy(self, UserName, PolicyArn):
        self._record('attach_user_policy', UserName=UserName)
        self.users[UserName]['policies'].append(PolicyArn)

    def detach_user_policy(self, UserName, PolicyArn):
        self._record('detach_user_policy', UserName=UserName)
        if PolicyArn not in self.users[UserName]['policies']:
            raise ClientError({'Error': {'Code': 'NoSuchEntity'}}, 'DetachUserPolicy')
        self.users[UserName]['policies'].remove(PolicyArn)

    def list_attached_user_policies(self, UserName):
        return {'AttachedPolicies': [{'PolicyArn': arn} for arn in self.users[UserName]['policies']]}

    def create_access_key(self, UserName):
        self._next_key += 1
        key_id = f"AKIANEW{self._next_key}"
        self.users[UserName]['keys'].append(key_id)
        return {'AccessKey': {'AccessKeyId': key_id, 'SecretAccessKey': 'secret'}}

    def delete_access_key(self, UserName, AccessKeyId):
        self._record('delete_access_key', UserName=UserName, AccessKeyId=AccessKeyId)
        self.users[UserName]['keys'].remove(AccessKeyId)

    def delete_user(self, UserName):
        self._record('delete_user', UserName=UserName)
        del self.users[UserName]

    def get_paginator(self, operation):
        assert operation == 'list_access_keys'
        outer = self

        class Paginator:
            def paginate(self, UserName):
                keys = list(outer.users[UserName]['keys'])
                return [{'AccessKeyMetadata': [{'AccessKeyId': k} for k in keys]}]

        return Paginator()


@pytest.fixture
def bot(tmp_path, monkeypatch, outputs_file):
    """`bot-user <args>` against a fake IAM, with test_config.json and the keys under tmp_path."""
    from esp_morpheus.cli.admin import botuser

    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', lambda settings: None)
    iam = FakeIam()
    monkeypatch.setattr(botuser.boto3, 'client', lambda service, **kwargs: iam)

    runner = CliRunner()

    def invoke(*args):
        return runner.invoke(cli, ['--client-outputs', outputs_file, 'admin', 'bot-user', *args])

    invoke.iam = iam
    invoke.config = tmp_path / CONFIG_NAME
    invoke.credentials = tmp_path / 'bot-iam-user-credentials.json'
    return invoke


def test_bot_user_create_needs_no_prepared_config(bot):
    """The whole point: a fresh checkout has no ci_bot_user key, and create still works."""
    assert not bot.config.exists()
    result = bot('create')
    assert result.exit_code == 0, result.output
    assert 'bot' in bot.iam.users
    assert json.loads(bot.credentials.read_text())['user_name'] == 'bot'


def test_bot_user_create_remembers_the_name_it_used(bot):
    assert bot('create', 'rmng-ci').exit_code == 0
    assert json.loads(bot.config.read_text())['ci_bot_user'] == 'rmng-ci'
    assert 'rmng-ci' in bot.iam.users


def test_bot_user_create_reads_the_remembered_name(bot):
    bot.config.write_text(json.dumps({'ci_bot_user': 'rmng-ci'}))
    assert bot('create').exit_code == 0
    assert 'rmng-ci' in bot.iam.users


def test_bot_user_create_refuses_an_existing_user(bot):
    """The user's active key must not be invalidated by a repeated create."""
    assert bot('create').exit_code == 0
    result = bot('create')
    assert result.exit_code == output.EXIT_FAILURE
    assert '--rotate' in result.output
    assert bot.iam.users['bot']['keys'] == ['AKIANEW1']


def test_bot_user_rotate_replaces_the_key(bot):
    """The recovery path when the credentials file is lost: IAM allows two keys per user."""
    assert bot('create').exit_code == 0
    bot.credentials.unlink()
    assert bot('create', '--rotate').exit_code == 0
    assert bot.iam.users['bot']['keys'] == ['AKIANEW2']
    assert json.loads(bot.credentials.read_text())['access_key_id'] == 'AKIANEW2'


def test_bot_user_create_refuses_a_second_name(bot):
    """One credentials file, so a second name would strand the first user's live admin key."""
    assert bot('create', 'alpha').exit_code == 0
    result = bot('create', 'beta')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'alpha' in result.output
    assert 'beta' not in bot.iam.users
    assert json.loads(bot.credentials.read_text())['user_name'] == 'alpha'


def test_bot_user_create_replaces_a_name_iam_no_longer_has(bot):
    """A tracked user deleted out of band is a stale record, not a reason to dead-end."""
    assert bot('create', 'alpha').exit_code == 0
    del bot.iam.users['alpha']
    assert bot('create', 'beta').exit_code == 0
    assert json.loads(bot.credentials.read_text())['user_name'] == 'beta'
    assert json.loads(bot.config.read_text())['ci_bot_user'] == 'beta'


def test_bot_user_create_tracks_the_credentials_file_over_the_config(bot):
    """The file holds the key a create would overwrite, so it names the bot that is really tracked."""
    bot.config.write_text(json.dumps({'ci_bot_user': 'beta'}))
    bot.credentials.write_text(json.dumps({'user_name': 'alpha', 'access_key_id': 'AKIAOLD',
                                           'secret_access_key': 'secret'}))
    bot.iam.users['alpha'] = {'keys': ['AKIAOLD'], 'policies': []}

    result = bot('create')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'alpha' in result.output


def test_bot_user_delete_keeps_another_bots_credentials(bot):
    assert bot('create', 'alpha').exit_code == 0
    bot.iam.users['beta'] = {'keys': [], 'policies': []}

    assert bot('delete', 'beta').exit_code == 0
    assert 'beta' not in bot.iam.users
    assert json.loads(bot.credentials.read_text())['user_name'] == 'alpha'


def test_bot_user_delete_clears_the_remembered_name(bot):
    """A record pointing at a deleted user would make the next create report the wrong conflict."""
    assert bot('create', 'alpha').exit_code == 0
    assert bot('delete').exit_code == 0
    assert 'ci_bot_user' not in json.loads(bot.config.read_text())
    assert bot('create', 'beta').exit_code == 0


def test_bot_user_show_names_the_owner_of_the_keys(bot):
    assert bot('create', 'alpha').exit_code == 0
    result = bot('show', 'beta')
    assert result.exit_code == 0
    assert 'credentials_belong_to' in result.output
    assert 'alpha' in result.output


def test_bot_user_delete_uses_the_remembered_name(bot):
    assert bot('create', 'rmng-ci').exit_code == 0
    assert bot('delete').exit_code == 0
    assert bot.iam.users == {}
    assert not bot.credentials.exists()


def test_bot_user_delete_removes_a_stale_credentials_file(bot):
    bot.credentials.write_text('{}')
    assert bot('delete').exit_code == 0
    assert not bot.credentials.exists()


def test_bot_user_show_reports_state_and_creates_nothing(bot):
    result = bot('show')
    assert result.exit_code == 0
    assert 'bot' in result.output
    assert bot.iam.users == {}
    assert not bot.config.exists()


# --- simulators ---------------------------------------------------------------

def test_app_sim_drives_an_identity_outside_test_config(outputs_file, tmp_path, monkeypatch):
    """test_config.json is read only to look an identity up, so a resolved user needs none — the
    simulator can drive any account in the deployment, like `esp-morpheus user` can."""
    from esp_morpheus.sims.app import AppSim

    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))   # empty: no test_config.json
    session = Session(outputs_source=outputs_file)
    session.password = 'typed-at-the-prompt'
    session.select_user('someone@example.com')

    sim = AppSim('someone@example.com', user=session.user, rmng_outputs_path=outputs_file)
    assert sim.user.username == 'someone@example.com'
    assert sim.config == {}
    assert not (tmp_path / CONFIG_NAME).exists()


def test_app_sim_still_reads_test_config_when_given_no_user(outputs_file, tmp_path):
    """The pre-existing lookup stays for callers that pass only an id."""
    from esp_morpheus.sims.app import AppSim

    config = tmp_path / CONFIG_NAME
    config.write_text(json.dumps({'users': [{'name': 'seeded@example.com', 'password': 'pw'}]}))
    sim = AppSim('seeded@example.com', config_path=str(config), rmng_outputs_path=outputs_file)
    assert sim.user.username == 'seeded@example.com'


@pytest.fixture
def app_sim(outputs_file):
    from esp_morpheus.sims.app import AppSim

    session = Session(outputs_source=outputs_file)
    session.password = 'pw'
    session.select_user('someone@example.com')
    return AppSim('someone@example.com', user=session.user, rmng_outputs_path=outputs_file)


def _shadow_message(node_id, kind='update', online=True):
    return {'topic': f'$aws/things/{node_id}/shadow/name/params-g1/{kind}/accepted',
            'state': {'version': 3, 'state': {'reported': {'online': online, 'params': {'Light': {'Power': True}}}}}}


def test_app_sim_prints_a_pushed_update_once_with_its_node(app_sim, capsys):
    app_sim.on_named_shadow_updated('params-g1', _shadow_message('n1'))
    lines = [line for line in capsys.readouterr().out.splitlines() if line]
    assert len(lines) == 1
    assert lines[0].startswith('[n1][params-g1][v3][reported]')
    assert "'Light'" in lines[0] and "'params'" not in lines[0]
    assert app_sim.device_states['n1']['reported']['online'] is True
    assert app_sim.user.read_shadow_queue(timeout=1)['state']['reported']['online'] is True


def test_app_sim_keeps_a_get_reply_and_stats_off_the_terminal(app_sim, capsys):
    app_sim.on_named_shadow_updated('params-g1', _shadow_message('n1', kind='get'))
    assert capsys.readouterr().out == ''
    assert app_sim.device_states['n1']['reported']['online'] is True


def test_app_sim_prints_only_the_nodes_in_focus(app_sim, capsys):
    app_sim.shadow_focus = {'n1'}
    app_sim.on_named_shadow_updated('params-g1', _shadow_message('n2'))
    assert capsys.readouterr().out == ''
    app_sim.on_named_shadow_updated('params-g1', _shadow_message('n1'))
    assert '[n1]' in capsys.readouterr().out


def test_app_sim_prov_focuses_on_nothing_until_it_knows_the_node(app_sim, monkeypatch):
    seen = []
    monkeypatch.setattr(app_sim, '_provision', lambda *args: seen.append(set(app_sim.shadow_focus)) or False)
    assert app_sim.handle_prov_command([]) is False
    assert seen == [set()]
    assert app_sim.shadow_focus is None


class _AutomationApi:
    """Records the trigger and automation writes AppSim makes, in place of the REST API."""

    def __init__(self, automation, node_triggers=None):
        self.automation = automation
        self.node_triggers = node_triggers or {}
        self.put_triggers = {}
        self.put_automation = None
        self.deleted = False

    def get_automation(self, group_id, automation_id):
        return json.loads(json.dumps(self.automation))

    def get_node_trigger(self, group_id, node_id):
        return {'triggers': list(self.node_triggers.get(node_id, []))}

    def set_node_trigger(self, group_id, node_id, body):
        self.put_triggers[node_id] = json.loads(body)['triggers']
        return True

    def update_automation(self, group_id, automation_id, body):
        self.put_automation = body
        return {'message': 'success'}

    def delete_automation(self, group_id, automation_id):
        self.deleted = True
        return True


def _automation_sim(app_sim, monkeypatch, api):
    app_sim.selected_group = {'group_id': 'g1', 'node_ids': ['n1', 'n2']}
    for name in ('get_automation', 'get_node_trigger', 'set_node_trigger', 'update_automation', 'delete_automation'):
        monkeypatch.setattr(app_sim.user, name, getattr(api, name))
    return app_sim


def test_add_trigger_writes_the_firmware_trigger_shape_and_keeps_the_automation(app_sim, monkeypatch):
    api = _AutomationApi({'id': 'a1b', 'name': 'Dim', 'description': 'd', 'status': 'disabled',
                          'conditions': {'or': ['n2~a1b~000']}, 'actions': {'targets': []}})
    _automation_sim(app_sim, monkeypatch, api)

    app_sim.handle_automation_command(['add-trigger', 'a1b', 'n1', 'Light', 'Brightness', 'GT', '50'])

    assert api.put_triggers == {'n1': [{'id': 'n1~a1b~000', 'path': 'Light.Brightness', 'operator': 'gt', 'value': 50}]}
    assert api.put_automation == {'name': 'Dim', 'description': 'd', 'status': 'disabled',
                                  'conditions': {'or': ['n2~a1b~000'], 'and': ['n1~a1b~000']}, 'actions': {'targets': []}}


@pytest.mark.parametrize('operator', ['>', 'gte', '=='])
def test_add_trigger_refuses_an_operator_the_firmware_rejects(app_sim, monkeypatch, capsys, operator):
    api = _AutomationApi({'id': 'a1b', 'name': 'Dim'})
    _automation_sim(app_sim, monkeypatch, api)

    app_sim.handle_automation_command(['add-trigger', 'a1b', 'n1', 'Light', 'Brightness', operator, '50'])

    assert api.put_triggers == {} and api.put_automation is None
    assert 'eq, ne, gt, lt, ge, le' in capsys.readouterr().out


def test_delete_removes_only_its_own_triggers_from_each_node(app_sim, monkeypatch):
    api = _AutomationApi(
        {'id': 'a1b', 'name': 'Dim', 'conditions': {'and': ['n1~a1b~000'], 'or': ['n2~a1b~000']}},
        node_triggers={'n1': [{'id': 'n1~a1b~000'}, {'id': 'n1~zzz~000'}], 'n2': [{'id': 'n2~a1b~000'}]})
    _automation_sim(app_sim, monkeypatch, api)

    app_sim.handle_automation_command(['delete', 'a1b'])

    assert api.put_triggers == {'n1': [{'id': 'n1~zzz~000'}], 'n2': []}
    assert api.deleted


def test_use_group_reads_no_shadow(app_sim, monkeypatch):
    groups = {'groups': [{'group_id': 'g1', 'node_ids': ['n1', 'n2']}, {'group_id': 'g2', 'node_ids': []}]}
    response = type('Response', (), {'json': lambda self: groups, '__bool__': lambda self: True})()
    monkeypatch.setattr(app_sim.user, 'make_api_request', lambda method, path: response)
    monkeypatch.setattr(app_sim.user, 'read_shadow', lambda *args: pytest.fail('read a shadow'))
    monkeypatch.setattr(app_sim.user, 'subscribe_to_named_shadows', lambda *args: pytest.fail('subscribed'))

    assert app_sim.use_group('g1') is True
    assert app_sim.selected_group['node_ids'] == ['n1', 'n2']
    assert app_sim.use_group() is False   # two groups: no default
    assert app_sim.use_group('g9') is False


def test_prov_refreshes_the_selected_group_with_the_new_node(app_sim, monkeypatch):
    from esp_morpheus.sims import prov_ble

    async def claimed(*args):
        return 'n1'

    after = {'groups': [{'group_id': 'g1', 'node_ids': ['n1']}]}
    response = type('Response', (), {'json': lambda self: after, '__bool__': lambda self: True})()
    app_sim.selected_group = {'group_id': 'g1', 'node_ids': []}
    monkeypatch.setattr(prov_ble, 'ensure_esp_prov', lambda: None)
    monkeypatch.setattr(app_sim, '_prov_ble_phase', claimed)
    monkeypatch.setattr(app_sim.user, 'make_api_request', lambda method, path: response)
    monkeypatch.setattr(app_sim, '_wait_node_online', lambda *args: True)
    monkeypatch.setattr(app_sim, '_set_node_timezone', lambda *args: True)

    assert app_sim.handle_prov_command([]) is True
    assert app_sim.selected_group['node_ids'] == ['n1']


class _FakeAppSim:
    """Records what a one-shot app-sim run asks of the simulator."""

    def __init__(self, selected=None):
        self.selected_group = {'group_id': selected} if selected else None
        self.calls = []

    def start(self, auto_select=True):
        self.calls.append(('start', auto_select))
        return True

    def stop(self):
        self.calls.append(('stop',))

    def use_group(self, group_id=None):
        self.calls.append(('use_group', group_id))
        self.selected_group = {'group_id': group_id or 'only'}
        return True

    def handle_prov_command(self, args, **kwargs):
        self.calls.append(('prov', self.selected_group['group_id']))
        return True

    def _print_stats(self):
        pass


def test_a_one_shot_prov_does_not_select_the_whole_group():
    from esp_morpheus.cli import sims

    sim = _FakeAppSim()
    sims.run_once(sim, sims.app_shell, ['prov', '--group', 'g1', '--device', 'PROV_1', '--pop', 'p',
                                        '--ssid', 's', '--passphrase', 'pw'])
    assert sim.calls == [('start', False), ('use_group', 'g1'), ('prov', 'g1'), ('stop',)]


def test_a_one_shot_prov_without_a_group_takes_the_only_one():
    from esp_morpheus.cli import sims

    sim = _FakeAppSim()
    sims.run_once(sim, sims.app_shell, ['prov', '--device', 'PROV_1', '--pop', 'p', '--ssid', 's',
                                        '--passphrase', 'pw'])
    assert ('use_group', None) in sim.calls and ('prov', 'only') in sim.calls


@pytest.mark.parametrize('flag, expected', [([], []), (['--group', 'g1'], []), (['--group', 'g2'], [('use_group', 'g2')])])
def test_prov_selects_a_group_only_when_it_is_not_the_selected_one(flag, expected):
    from esp_morpheus.cli import sims

    sim = _FakeAppSim(selected='g1')
    sims.run_once(sim, sims.app_shell, ['prov', *flag, '--device', 'PROV_1', '--pop', 'p', '--ssid', 's',
                                        '--passphrase', 'pw'])
    assert [call for call in sim.calls if call[0] == 'use_group'] == expected


def test_other_one_shot_commands_still_select_the_only_group():
    from esp_morpheus.cli import sims

    sim = _FakeAppSim()
    sims.run_once(sim, sims.app_shell, ['stats'])
    assert sim.calls[0] == ('start', True)


def test_neither_user_nor_app_sim_authenticates_against_the_admin_pool(run):
    """Both trees are the end-user API. The admin pool is reached under `esp-morpheus admin` alone."""
    for listing in (run('user', '--help').output, run('app-sim', '--help').output):
        assert '--password' in listing and '--admin' not in listing


# --- sidewalk ---------------------------------------------------------------

def _p256_xy(key):
    nums = key.public_key().public_numbers()
    return nums.x.to_bytes(32, 'big') + nums.y.to_bytes(32, 'big')


def _tlv(tag, value):
    """One record as sid_provision's make_tlv writes it: tag, length, value, 0xFF to a 4-byte boundary."""
    record = tag.to_bytes(2, 'big') + len(value).to_bytes(2, 'big') + value
    return record + b'\xff' * (-len(record) % 4)


def _mfg_store(key, records=None, version=8, magic=b'SID0'):
    if records is None:
        scalar = key.private_numbers().private_value.to_bytes(32, 'big')
        records = [(4, b'\xaa' * 32), (5, b'\x44' * 32), (9, scalar), (10, _p256_xy(key)), (38, b'ABCD')]
    return magic + version.to_bytes(4, 'big') + b''.join(_tlv(t, v) for t, v in records)


@pytest.fixture
def p256():
    from cryptography.hazmat.primitives.asymmetric import ec
    return ec.generate_private_key(ec.SECP256R1())


def _cert_pem(key, cn='00000000-0000-4000-8000-000000000000'):
    """A self-signed PEM certificate for key, standing in for the claiming CA's."""
    import datetime

    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.x509.oid import NameOID

    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, cn)])
    now = datetime.datetime.now(datetime.UTC)
    cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key())
            .serial_number(x509.random_serial_number()).not_valid_before(now)
            .not_valid_after(now + datetime.timedelta(days=1)).sign(key, hashes.SHA256()))
    return cert.public_bytes(serialization.Encoding.PEM).decode()


def test_mfg_store_yields_the_device_key_and_serial(p256):
    from esp_morpheus.sdk import sidewalk

    values = sidewalk.parse_mfg_store(_mfg_store(p256))
    assert sorted(values) == [4, 5, 9, 10, 38]
    assert values[sidewalk.MFG_TAG_SMSN] == b'\xaa' * 32
    assert values[38] == b'ABCD'
    key = sidewalk.p256_private_key(values)
    assert key.private_numbers().private_value == p256.private_numbers().private_value


def test_mfg_store_reads_what_go_mfg_pack_writes():
    """mfg_test.go asserts mfg.Pack writes this v4 store byte for byte, so this ties Go's writer to this reader."""
    import base64

    from cryptography.hazmat.primitives import serialization
    from esp_morpheus.sdk import sidewalk

    vector = Path(__file__).parents[2] / 'src' / 'sidewalk' / 'mfg' / 'testdata' / 'v4'
    key = sidewalk.p256_private_key(sidewalk.parse_mfg_store((vector / 'mfg.bin').read_bytes()))
    der = key.public_key().public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
    assert der == base64.b64decode((vector / 'device_public_key.b64').read_text())


def test_mfg_store_stops_at_erased_flash(p256):
    from esp_morpheus.sdk import sidewalk

    values = sidewalk.parse_mfg_store(_mfg_store(p256) + b'\xff' * 64)
    assert sorted(values) == [4, 5, 9, 10, 38]


@pytest.mark.parametrize('blob, reason', [
    (lambda k: _mfg_store(k, magic=b'SID1'), 'magic'),
    (lambda k: _mfg_store(k, version=7), 'version 7'),
    (lambda k: _mfg_store(k)[:-2], 'runs past the end'),
    (lambda k: _mfg_store(k, records=[(4, b'\xaa' * 32), (4, b'\xbb' * 32)]), 'appears twice'),
])
def test_mfg_store_refuses_a_store_the_device_could_not_boot(p256, blob, reason):
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(sidewalk.MfgError, match=reason):
        sidewalk.parse_mfg_store(blob(p256))


def test_mfg_key_refused_when_tag_9_does_not_derive_tag_10(p256):
    """A wrong byte order for AWS's key material shows up here, before any signature is sent."""
    from cryptography.hazmat.primitives.asymmetric import ec
    from esp_morpheus.sdk import sidewalk

    other = ec.generate_private_key(ec.SECP256R1())
    scalar = p256.private_numbers().private_value.to_bytes(32, 'big')
    for records in ([(9, scalar), (10, _p256_xy(other))], [(9, scalar[::-1]), (10, _p256_xy(p256))]):
        with pytest.raises(sidewalk.MfgError, match='does not derive'):
            sidewalk.p256_private_key(sidewalk.parse_mfg_store(_mfg_store(p256, records=records)))


@pytest.mark.parametrize('records, reason', [
    ([(10, b'\x01' * 64)], 'tag 9'),
    ([(9, b'\x01' * 31), (10, b'\x01' * 64)], 'tag 9'),
    ([(9, b'\x01' * 32)], 'tag 10'),
    ([(9, b'\x00' * 32), (10, b'\x01' * 64)], 'not a P-256 scalar'),
])
def test_mfg_key_refused_when_a_key_tag_is_missing_or_malformed(p256, records, reason):
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(sidewalk.MfgError, match=reason):
        sidewalk.p256_private_key(sidewalk.parse_mfg_store(_mfg_store(p256, records=records)))


def test_sign_challenge_is_der_ecdsa_sha256_over_the_challenge_string(p256):
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.asymmetric import ec
    from cryptography.hazmat.primitives.asymmetric.utils import decode_dss_signature
    from esp_morpheus.sdk import sidewalk

    challenge = 'c' * 64
    signature = bytes.fromhex(sidewalk.sign_challenge(p256, challenge))
    decode_dss_signature(signature)
    p256.public_key().verify(signature, challenge.encode(), ec.ECDSA(hashes.SHA256()))


def _cfg(*devices, services=()):
    """Owners of (param, type, data_type[, code[, valid_strs]]) tuples; a param with no fourth item carries no code, and
    a data_type of None is left out."""
    from esp_morpheus.sdk.sidewalk import CODE_FIELD

    def param(entry):
        p = {'id': entry[0], 'type': entry[1]}
        if entry[2] is not None:
            p['data_type'] = entry[2]
        if len(entry) > 3:
            p[CODE_FIELD] = entry[3]
        if len(entry) > 4:
            p['valid_strs'] = entry[4]
        return p

    def owner(entry):
        name, params = entry
        return {'id': name, 'params': [param(p) for p in params]}
    return {'devices': [owner(d) for d in devices], 'services': [owner(s) for s in services]}


# The firmware codec doc's reference config, codes in config order, so the frames below are its examples byte for byte.
REFERENCE = _cfg(
    ('Switch 1', [('Power', 'esp.param.power', 'bool', 1)]),
    ('Switch 2', [('Power', 'esp.param.power', 'bool', 2)]),
    ('Dimmer', [('Power', 'esp.param.power', 'bool', 3), ('Brightness', 'esp.param.brightness', 'int', 4)]),
    ('Light', [('Power', 'esp.param.power', 'bool', 5), ('Brightness', 'esp.param.brightness', 'int', 6),
               ('Hue', 'esp.param.hue', 'int', 7), ('Saturation', 'esp.param.saturation', 'int', 8)]),
    ('Thermostat', [('Power', 'esp.param.power', 'bool', 9), ('Setpoint', 'esp.param.setpoint-temperature', 'float', 10),
                    ('Temperature', 'esp.param.temperature', 'float', 11),
                    ('Mode', 'esp.param.mode', 'string', 12, ['off', 'heat', 'cool', 'auto'])]),
)
# The doc's whole node, all 12 params: 33 bytes, so two radio frames.
FULL_NODE = {'Switch 1': {'Power': False}, 'Switch 2': {'Power': True}, 'Dimmer': {'Power': True, 'Brightness': 60},
             'Light': {'Power': True, 'Brightness': 80, 'Hue': 210, 'Saturation': 90},
             'Thermostat': {'Power': True, 'Setpoint': 22.5, 'Temperature': 24.0, 'Mode': 'heat'}}
FULL_NODE_CBOR = 'ac 01f4 02f5 03f5 04183c 05f5 061850 0718d2 08185a 09f5 0af94da0 0bf94e00 0c01'


def test_key_table_uses_each_id_as_given_from_devices_and_services():
    from esp_morpheus.sdk.sidewalk import KeyTable

    table = KeyTable(_cfg(('Heater', [('Speed', '', 'int', 3)]), services=[('System', [('Factory-Reset', '', 'bool', 4)])]))
    assert table.lookup('Heater', 'Speed') == (3, 'int')
    assert table.lookup('System', 'Factory-Reset') == (4, 'bool')
    assert KeyTable(_cfg(('D', [('A', '', 'bool', 0), ('B', '', 'bool', 255.0)]))).by_id == {
        0: ('D', 'A', 'bool'), 255: ('D', 'B', 'bool')}


def test_key_table_carries_no_param_without_an_id_and_never_a_name():
    from esp_morpheus.sdk.sidewalk import KeyTable

    table = KeyTable(_cfg(('Light', [('Name', 'esp.param.name', 'string', 7), ('Power', '', 'bool', 1),
                                     ('Brightness', '', 'int'), ('Hue', '', 'int', None), ('Mode', '', 'string'),
                                     ('Schedules', '', 'array')])))
    for param in ('Name', 'Brightness', 'Hue', 'Mode', 'Schedules', 'Missing'):
        assert table.lookup('Light', param) is None
    assert table.by_id == {1: ('Light', 'Power', 'bool')}


def test_key_table_skips_a_coded_param_the_radio_never_sends():
    """Firmware codes every param. Name, a free-form string, an array and an object keep theirs off the radio, and
    unchecked: another's, out of range, not an int."""
    from esp_morpheus.sdk import sidewalk

    table = sidewalk.KeyTable(_cfg(('Light', [
        ('Name', 'esp.param.name', 'string', 1), ('Power', 'esp.param.power', 'bool', 2),
        ('Effect', 'esp.param.mode', 'string', 2), ('Schedules', 'esp.param.schedules', 'array', 300),
        ('Config', '', 'object', 'x'), ('Brightness', 'esp.param.brightness', 'int', 3)])))
    assert table.by_id == {2: ('Light', 'Power', 'bool'), 3: ('Light', 'Brightness', 'int')}
    assert sidewalk.encode_frame(table, {'Light': {'Power': True, 'Brightness': 60}}) == bytes.fromhex('a2 02f5 03183c')
    for param in ('Name', 'Effect', 'Schedules', 'Config'):
        with pytest.raises(sidewalk.UnsupportedType):
            sidewalk.encode_frame(table, {'Light': {param: 'x'}})


def test_key_table_carries_a_string_with_valid_strs_as_an_enum():
    """valid_strs counts only on a coded string: an empty or null list leaves it off the radio, an int dropdown stays an
    int, and a malformed list anywhere else breaks nothing."""
    from esp_morpheus.sdk.sidewalk import KeyTable

    table = KeyTable(_cfg(('Fan', [
        ('Mode', '', 'string', 1, ['low', 'high']), ('Effect', '', 'string', 2, []), ('Scene', '', 'string', 3, None),
        ('Speed', '', 'int', 4, ['1', '2']), ('On', '', 'bool', 5, 'low'), ('Label', '', 'string', None, 'low'),
        ('Name', 'esp.param.name', 'string', 6, [1]), ('Rules', '', 'array', 7, {'low': 1})])))
    assert table.by_id == {1: ('Fan', 'Mode', 'enum'), 4: ('Fan', 'Speed', 'int'), 5: ('Fan', 'On', 'bool')}
    assert table.valid_strs == {1: ['low', 'high']}


@pytest.mark.parametrize('config, error', [
    (_cfg(('Light', [('Power', '', 'bool', 1), ('On', '', 'bool', 1)])), 'DuplicateId'),
    (_cfg(('Light', [('Power', '', 'bool', 1), ('Mode', '', 'string', 1, ['heat'])])), 'DuplicateId'),
    (_cfg(('Light', [('Power', '', 'bool', 256)])), 'InvalidId'),
    (_cfg(('Light', [('Power', '', 'bool', -1)])), 'InvalidId'),
    (_cfg(('Light', [('Power', '', 'bool', 1.5)])), 'InvalidId'),
    (_cfg(('Light', [('Power', '', 'bool', True)])), 'InvalidId'),
    (_cfg(('Light', [('Mode', '', 'string', 256, ['heat'])])), 'InvalidId'),
    (_cfg(('Light', [('Power', '', 'bool', '1'), ('On', '', 'bool', 1)])), 'DuplicateId'),
    (_cfg(('Light', [('Power', '', 'bool', '01'), ('On', '', 'bool', '1')])), 'DuplicateId'),
    (_cfg(('Light', [('Mode', '', 'string', '256', ['heat'])])), 'InvalidId'),
    (_cfg(('Light', [('Level', '', 'blob', 3)])), 'UnsupportedType'),
    (_cfg(('Light', [('Level', '', '', 3)])), 'UnsupportedType'),
    (_cfg(('Light', [('Level', '', None, 3)])), 'UnsupportedType'),
    (_cfg(('Light', [('Mode', '', 'string', 3, 'heat')])), 'InvalidStrs'),
    (_cfg(('Light', [('Mode', '', 'string', 3, ['heat', 1])])), 'InvalidStrs'),
    (_cfg(('Light', [('Mode', '', 'string', 3, ['heat', None])])), 'InvalidStrs'),
    (_cfg(('Light', [('Mode', '', 'string', 3, {'heat': 1})])), 'InvalidStrs'),
    (_cfg(('Light', [('Power', '', 'bool'), ('Power', '', 'bool')])), 'DuplicateParam'),
    (_cfg(('notify', [('version', 'esp.param.name', 'string'), ('push', '', 'int', 9)])), 'ReservedOwner'),
    (_cfg(('notify', [('version', 'esp.param.name', 'string')])), 'ReservedOwner'),
    (_cfg(('Light', [('Power', '', 'bool', 1)]), services=[('notify', [('push', '', 'int', 9)])]), 'ReservedOwner'),
    (_cfg(('Light', [('Power', '', 'bool', 1)]), services=[('notify', [('push', '', 'int')])]), 'ReservedOwner'),
])
def test_key_table_refusals(config, error):
    """codec_test.go's refusals: a device or service named notify, with or without codes, a repeated id in either
    spelling, one out of range or not an integer, a code on a data type the codec does not know, and malformed
    valid_strs on a string that would travel."""
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(getattr(sidewalk, error)):
        sidewalk.KeyTable(config)


@pytest.mark.parametrize('code, ident', [('0', 0), ('6', 6), ('06', 6), ('006', 6), ('255', 255), (6, 6)])
def test_key_table_reads_a_code_given_as_a_string(code, ident):
    """Firmware writes each code as a JSON string of 1 to 3 ASCII digits; an int is read the same."""
    from esp_morpheus.sdk.sidewalk import KeyTable

    assert KeyTable(_cfg(('Light', [('Power', '', 'bool', code)]))).by_id == {ident: ('Light', 'Power', 'bool')}


@pytest.mark.parametrize('code', [
    '', ' 6', '6 ', '6\n', '+6', '-1', '6.0', '1e2', '0x6', '256', '999', '0006', '٦', '６', 'six', [6]])
def test_key_table_refuses_a_string_code_that_is_not_1_to_3_ascii_digits_up_to_255(code):
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(sidewalk.InvalidId):
        sidewalk.KeyTable(_cfg(('Light', [('Power', '', 'bool', code)])))


def test_sim_config_codes_its_params_as_firmware_does():
    """The sim's config carries string codes, on all but the position the cloud writes, and builds the table its int-coded copy builds."""
    from esp_morpheus.sdk.sidewalk import CODE_FIELD, KeyTable
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    config = SidewalkDeviceSim.default_config()
    params = [p for owner in config['devices'] + config['services'] for p in owner['params']]
    assert [param['id'] for param in params if CODE_FIELD not in param] == ['Latitude', 'Longitude', 'Altitude']
    assert all(isinstance(param[CODE_FIELD], str) for param in params if CODE_FIELD in param)
    int_coded = json.loads(json.dumps(config))
    for owner in int_coded['devices'] + int_coded['services']:
        for p in owner['params']:
            if CODE_FIELD in p:
                p[CODE_FIELD] = int(p[CODE_FIELD])
    assert KeyTable(config).by_id == KeyTable(int_coded).by_id == {2: ('Light', 'Power', 'bool'),
                                                                   3: ('Light', 'Brightness', 'int'),
                                                                   5: ('Location', 'Consent', 'bool')}


def test_key_table_refuses_an_id_shared_by_a_device_and_a_service():
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(sidewalk.DuplicateId, match='Light.Power and System.Reboot'):
        sidewalk.KeyTable(_cfg(('Light', [('Power', '', 'bool', 1)]), services=[('System', [('Reboot', '', 'bool', 1)])]))


def test_key_table_folds_only_ascii_case_in_a_data_type():
    from esp_morpheus.sdk import sidewalk

    table = sidewalk.KeyTable(_cfg(('Light', [('Power', '', 'BOOL', 1), ('Brightness', '', 'Int', 2),
                                              ('Hue', '', 'Float', 3), ('Mode', '', 'STRING', 4, ['a']),
                                              ('Schedules', '', 'Array', 5)])))
    assert table.lookup('Light', 'Power')[1] == 'bool'
    assert table.lookup('Light', 'Brightness')[1] == 'int'
    assert table.lookup('Light', 'Hue')[1] == 'float'
    assert table.lookup('Light', 'Mode')[1] == 'enum'
    assert table.lookup('Light', 'Schedules') is None
    with pytest.raises(sidewalk.UnsupportedType):
        sidewalk.KeyTable(_cfg(('Light', [('X', '', '\u0130NT', 4)])))


def test_key_table_keeps_apart_names_that_join_to_the_same_string():
    from esp_morpheus.sdk.sidewalk import KeyTable

    table = KeyTable(_cfg(('A.B', [('C', '', 'bool', 1)]), ('A', [('B.C', '', 'int', 2)])))
    assert table.lookup('A.B', 'C') == (1, 'bool')
    assert table.lookup('A', 'B.C') == (2, 'int')


@pytest.mark.parametrize('params, encoded', [
    ({'Switch 1': {'Power': True}}, 'a1 01f5'),
    ({'Light': {'Brightness': 60}}, 'a1 06183c'),
    ({'Light': {'Brightness': 80, 'Hue': 210, 'Saturation': 90}}, 'a3 061850 0718d2 08185a'),
    ({'Thermostat': {'Setpoint': 22.5, 'Mode': 'heat'}}, 'a2 0af94da0 0c01'),
    pytest.param(FULL_NODE, FULL_NODE_CBOR, id='full-node'),
])
def test_codec_matches_the_firmware_vectors(params, encoded):
    """The firmware codec doc's examples. A single frame is a bare map: no header byte, so it starts with the map head.
    The codec does not size frames, so the 33-byte full node encodes; the to-node function refuses it."""
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    assert encode_frame(KeyTable(REFERENCE), params) == bytes.fromhex(encoded)


@pytest.mark.parametrize('value, encoded', [
    (0, '00'), (23, '17'), (24, '1818'), (256, '190100'), (65536, '1a00010000'), (-1, '20'), (-25, '3818'),
    (-300, '39012b'), (2**31 - 1, '1a7fffffff'), (-2**31, '3a7fffffff'), (60.0, '183c'),
    (60, '183c'), (80, '1850'), (210, '18d2'),
])
def test_encode_frame_writes_integers_in_shortest_form(value, encoded):
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    assert encode_frame(KeyTable(REFERENCE), {'Light': {'Brightness': value}})[2:] == bytes.fromhex(encoded)


def test_booleans_fit_one_long_range_message():
    """With no header byte, six booleans with two-byte ids (24 and up) fill the 19 bytes exactly."""
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    table = KeyTable(_cfg(('Switch', [(p, '', 'bool', 24 + i) for i, p in enumerate('ABCDEF')])))
    assert len(encode_frame(table, {'Switch': {p: True for p in 'ABCDE'}})) <= 19
    assert len(encode_frame(table, {'Switch': {p: True for p in 'ABCDEF'}})) == 19


@pytest.mark.parametrize('value, encoded', [
    (22.5, '4da0'), (26.0, '4e80'), (26, '4e80'), (60, '5380'), (-22.5, 'cda0'), (0, '0000'), (0.0, '0000'),
    (-0.0, '8000'), (0.1, '2e66'), (21.7, '4d6d'), (1 + 2**-11 + 2**-30, '3c01'), (65504, '7bff'),
    (-65504, 'fbff'), (2**-24, '0001'), (1e-10, '0000'), (-1e-10, '8000'),
    # Ties go to the even neighbour.
    (1 + 2**-11, '3c00'), (1 + 3 * 2**-11, '3c02'), (-(1 + 2**-11), 'bc00'), (2047.5, '6800'), (2049, '6800'),
    (2051, '6802'), (65488, '7bfe'), (2**-25, '0000'), (3 * 2**-25, '0002'), (2**-14 - 2**-25, '0400'),
])
def test_encode_frame_writes_a_float_as_half_precision(value, encoded):
    """22.5 and 26.0 are the firmware team's vectors; the rest were checked against exact rationals."""
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    frame = encode_frame(KeyTable(REFERENCE), {'Thermostat': {'Setpoint': value}})
    assert frame == bytes.fromhex('a10af9' + encoded)


@pytest.mark.parametrize('value, error', [
    (65505, 'ValueOutOfRange'), (-65505, 'ValueOutOfRange'), (65504.5, 'ValueOutOfRange'),
    (float('nan'), 'ValueOutOfRange'), (float('inf'), 'ValueOutOfRange'), (float('-inf'), 'ValueOutOfRange'),
    pytest.param(10**400, 'ValueOutOfRange', id='int-past-double'),
    (True, 'TypeMismatch'), ('22.5', 'TypeMismatch'), (None, 'TypeMismatch'),
])
def test_encode_frame_refuses_a_float_half_precision_cannot_carry(value, error):
    """Past 65504 is refused, not rounded down to it or sent as infinity."""
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(getattr(sidewalk, error)):
        sidewalk.encode_frame(sidewalk.KeyTable(REFERENCE), {'Thermostat': {'Setpoint': value}})


@pytest.mark.parametrize('params, error', [
    ({'Brightness': 1.5}, 'ValueOutOfRange'),
    ({'Brightness': 2**31}, 'ValueOutOfRange'),
    ({'Brightness': -2**31 - 1}, 'ValueOutOfRange'),
    ({'Brightness': float('nan')}, 'ValueOutOfRange'),
    ({'Power': 1}, 'TypeMismatch'),
    ({'Brightness': True}, 'TypeMismatch'),
    ({'Brightness': '60'}, 'TypeMismatch'),
    ({'Missing': True}, 'UnsupportedType'),
])
def test_encode_frame_refuses_a_value_the_codec_cannot_carry(params, error):
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(getattr(sidewalk, error)):
        sidewalk.encode_frame(sidewalk.KeyTable(REFERENCE), {'Light': params})


@pytest.mark.parametrize('value, encoded', [('s0', '00'), ('s23', '17'), ('s24', '1818'), ('s29', '181d')])
def test_enum_travels_as_its_index_in_shortest_form(value, encoded):
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    table = KeyTable(_cfg(('Fan', [('Mode', '', 'string', 1, [f's{i}' for i in range(30)])])))
    assert encode_frame(table, {'Fan': {'Mode': value}}) == bytes.fromhex('a101' + encoded)


def test_enum_listed_twice_travels_as_its_first_index():
    from esp_morpheus.sdk.sidewalk import KeyTable, encode_frame

    table = KeyTable(_cfg(('Fan', [('Mode', '', 'string', 1, ['low', 'high', 'low'])])))
    assert encode_frame(table, {'Fan': {'Mode': 'low'}}) == bytes.fromhex('a10100')


@pytest.mark.parametrize('value, error', [
    ('Heat', 'ValueOutOfRange'), ('fan', 'ValueOutOfRange'), ('', 'ValueOutOfRange'),
    (1, 'TypeMismatch'), (True, 'TypeMismatch'), (None, 'TypeMismatch'), (['heat'], 'TypeMismatch'),
])
def test_encode_frame_refuses_an_enum_value_outside_valid_strs(value, error):
    """Matched exactly, case included; anything but a string is the wrong type, its index included."""
    from esp_morpheus.sdk import sidewalk

    with pytest.raises(getattr(sidewalk, error)):
        sidewalk.encode_frame(sidewalk.KeyTable(REFERENCE), {'Thermostat': {'Mode': value}})


class FakeIotData:
    def __init__(self):
        self.published = []

    def publish(self, **kwargs):
        self.published.append(kwargs)


def _radio():
    """A SidewalkRadio past __init__, so it needs no AWS."""
    from esp_morpheus.sdk.sidewalk import SidewalkRadio

    radio = SidewalkRadio.__new__(SidewalkRadio)
    radio.topic, radio.data, radio._seq = 'rmng/sidewalk/example-region/from_node', FakeIotData(), 0
    radio._location_topic = 'rmng/sidewalk/example-region/location'
    return radio


def test_from_node_event_is_what_the_from_node_handler_parses():
    import base64
    import datetime

    radio = _radio()
    sent_at = datetime.datetime(2026, 1, 2, 3, 4, 5, 6000, tzinfo=datetime.UTC)
    event = radio.publish_from_node('00000000-0000-0000-0000-000000000000', bytes.fromhex('a101f5'), sent_at)

    published = radio.data.published[0]
    assert published['topic'] == 'rmng/sidewalk/example-region/from_node' and published['qos'] == 1
    assert json.loads(published['payload']) == event
    assert event == {
        'PayloadData': base64.b64encode(b'a101f5').decode(),
        'WirelessDeviceId': '00000000-0000-0000-0000-000000000000',
        'WirelessMetadata': {'Sidewalk': {'Seq': 1, 'MessageType': 'CUSTOM_COMMAND_ID_NOTIFY',
                                          'Timestamp': '2026-01-02T03:04:05.006000Z', 'Rssi': -60,
                                          'LinkType': 'LoRa'}},
    }
    assert radio.publish_from_node('x', b'\xa0')['WirelessMetadata']['Sidewalk']['Seq'] == 2


def test_location_event_is_what_the_location_handler_parses_on_its_own_topic():
    import datetime

    radio = _radio()
    resolved_at = datetime.datetime(2026, 1, 2, 3, 4, 5, 6000, tzinfo=datetime.UTC)
    event = radio.publish_location('00000000-0000-0000-0000-000000000000', 11.5, 22.75, resolved_at=resolved_at)

    assert radio.data.published[0]['topic'] == 'rmng/sidewalk/example-region/location'
    assert json.loads(radio.data.published[0]['payload']) == event
    assert event == {
        'coordinates': [22.75, 11.5],
        'WirelessDeviceId': '00000000-0000-0000-0000-000000000000',
        'type': 'Point',
        'properties': {'measurementType': 'Wi-Fi', 'horizontalAccuracy': 16, 'timestamp': '2026-01-02T03:04:05.006000Z'},
        'WirelessMetaData': {'Sidewalk': {'linkType': 'LoRa', 'seq': 1}},
    }
    with_altitude = radio.publish_location('x', 11.5, 22.75, 560.25)
    assert with_altitude['coordinates'] == [22.75, 11.5, 560.25]
    assert with_altitude['properties']['verticalAccuracy'] == 17.2


class FakeWireless:
    class exceptions:
        class ResourceNotFoundException(Exception):
            pass

    def __init__(self, missing=()):
        self.missing, self.deleted = set(missing), []

    def delete_wireless_device(self, Id):
        if Id in self.missing:
            raise self.exceptions.ResourceNotFoundException(Id)
        self.deleted.append(Id)


def test_radio_deletes_a_device_and_tolerates_one_already_gone():
    radio = _radio()
    radio.wireless = FakeWireless(missing={'gone'})
    radio.delete_device('00000000-0000-0000-0000-000000000000')
    radio.delete_device('gone')
    assert radio.wireless.deleted == ['00000000-0000-0000-0000-000000000000']


def test_radio_refuses_to_start_without_its_outputs():
    from esp_morpheus.sdk.sidewalk import SidewalkRadio

    with pytest.raises(RuntimeError, match='SidewalkRadioRegion'):
        SidewalkRadio.from_outputs({'rmng-base': {'StackRegion': 'example-region'}})


def test_radio_reads_only_this_homes_wireless_stack(monkeypatch):
    from esp_morpheus.sdk import sidewalk

    seen = []
    monkeypatch.setattr(sidewalk.SidewalkRadio, '__init__',
                        lambda self, region, name, location: seen.append((region, name, location)))
    radio = {'SidewalkRadioRegion': 'us-east-1'}
    sidewalk.SidewalkRadio.from_outputs({
        'rmng-base': {'StackRegion': 'home-b'},
        'rmng-sidewalk-wireless-home-a': {'regions': {'us-east-1': {
            **radio, 'SidewalkDestinationName': 'dest-a', 'SidewalkLocationDestinationName': 'loc-a'}}},
        'rmng-sidewalk-wireless-home-b': {'regions': {'us-east-1': {
            **radio, 'SidewalkDestinationName': 'dest-b', 'SidewalkLocationDestinationName': 'loc-b'}}},
    })
    assert seen == [('us-east-1', 'dest-b', 'loc-b')]


@pytest.mark.parametrize('mac, normalized', [
    ('aa:bb:cc:dd:ee:ff', 'AABBCCDDEEFF'), ('AA-BB-CC-DD-EE-FF-00-11', 'AABBCCDDEEFF0011'),
    ('aabb.ccdd.eeff', 'AABBCCDDEEFF'),
])
def test_normalize_mac(mac, normalized):
    from esp_morpheus.sims.sidewalk_device import normalize_mac

    assert normalize_mac(mac) == normalized


@pytest.mark.parametrize('mac', ['ZZ:BB:CC:DD:EE:FF', 'AABBCCDDEE', ''])
def test_normalize_mac_refuses_a_non_mac(mac):
    from esp_morpheus.sims.sidewalk_device import normalize_mac

    with pytest.raises(ValueError):
        normalize_mac(mac)


@pytest.mark.parametrize('name', ['../escape', '.hidden', 'a/b', ''])
def test_sidewalk_sim_name_cannot_leave_the_cache(name):
    from esp_morpheus.sims.sidewalk_device import state_dir_for

    with pytest.raises(ValueError):
        state_dir_for(name)


@pytest.fixture
def sidewalk_device(tmp_path):
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    return SidewalkDeviceSim.create(tmp_path / 'dev', SidewalkDeviceSim.default_config(), 'aa:bb:cc:dd:ee:01',
                                    radio=_radio())


def test_sidewalk_sim_writes_credentials_owner_only(sidewalk_device, p256):
    import stat

    sidewalk_device.write_credentials(_mfg_store(p256))
    assert stat.S_IMODE(sidewalk_device.state_dir.stat().st_mode) == 0o700
    assert stat.S_IMODE((sidewalk_device.state_dir / 'mfg.bin').stat().st_mode) == 0o600
    assert not list(sidewalk_device.state_dir.glob('*.tmp'))


def test_sidewalk_sim_takes_credentials_before_the_node_id(sidewalk_device, p256):
    with pytest.raises(RuntimeError, match='credentials before the node id'):
        sidewalk_device.write_node_id('00000000-0000-4000-8000-000000000000')
    assert sidewalk_device.node_thing_name is None
    assert sidewalk_device.sign_challenge('c' * 64) is None

    sidewalk_device.write_credentials(_mfg_store(p256))
    sidewalk_device.write_node_id('00000000-0000-4000-8000-000000000000')
    assert sidewalk_device.node_thing_name == '00000000-0000-4000-8000-000000000000'


def test_sidewalk_sim_refuses_unusable_credentials_and_keeps_its_own(sidewalk_device, p256):
    from cryptography.hazmat.primitives.asymmetric import ec
    from esp_morpheus.sdk.sidewalk import MfgError

    sidewalk_device.write_credentials(_mfg_store(p256))
    sidewalk_device.write_node_id('00000000-0000-4000-8000-000000000000')
    other = ec.generate_private_key(ec.SECP256R1())
    scalar = p256.private_numbers().private_value.to_bytes(32, 'big')
    with pytest.raises(MfgError):
        sidewalk_device.write_credentials(_mfg_store(p256, records=[(9, scalar), (10, _p256_xy(other))]))
    assert (sidewalk_device.state_dir / 'mfg.bin').read_bytes() == _mfg_store(p256)
    assert sidewalk_device.node_thing_name == '00000000-0000-4000-8000-000000000000'


def test_sidewalk_sim_new_credentials_clear_the_old_identity(sidewalk_device, p256):
    from cryptography.hazmat.primitives.asymmetric import ec

    sidewalk_device.write_credentials(_mfg_store(p256))
    sidewalk_device.write_node_id('00000000-0000-4000-8000-000000000000')
    sidewalk_device.write_certificate(_cert_pem(p256), _cert_pem(ec.generate_private_key(ec.SECP256R1()), 'CA'))
    sidewalk_device.write_credentials(_mfg_store(ec.generate_private_key(ec.SECP256R1())))
    assert sidewalk_device.node_thing_name is None
    assert sidewalk_device.certificate is None and sidewalk_device.ca_certificate is None


def test_sidewalk_sim_stores_the_certificate_for_its_key(sidewalk_device, p256):
    from cryptography.hazmat.primitives.asymmetric import ec

    cert, ca = _cert_pem(p256), _cert_pem(ec.generate_private_key(ec.SECP256R1()), 'CA')
    with pytest.raises(RuntimeError, match='credentials before the certificate'):
        sidewalk_device.write_certificate(cert, ca)

    sidewalk_device.write_credentials(_mfg_store(p256))
    sidewalk_device.write_certificate(cert, ca)
    assert sidewalk_device.certificate == cert
    assert sidewalk_device.ca_certificate == ca
    assert sidewalk_device.status()['has_certificate'] is True


def test_sidewalk_sim_refuses_a_certificate_for_another_key(sidewalk_device, p256):
    from cryptography.hazmat.primitives.asymmetric import ec

    other = ec.generate_private_key(ec.SECP256R1())
    sidewalk_device.write_credentials(_mfg_store(p256))
    with pytest.raises(ValueError, match="not for this device's key"):
        sidewalk_device.write_certificate(_cert_pem(other), _cert_pem(other, 'CA'))
    assert sidewalk_device.certificate is None
    assert sidewalk_device.status()['has_certificate'] is False


def test_sidewalk_sim_signs_with_the_store_key_across_processes(sidewalk_device, p256):
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.asymmetric import ec
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    sidewalk_device.write_credentials(_mfg_store(p256))
    reopened = SidewalkDeviceSim(sidewalk_device.state_dir)
    signature = reopened.sign_challenge('c' * 64)
    p256.public_key().verify(bytes.fromhex(signature), b'c' * 64, ec.ECDSA(hashes.SHA256()))


def test_sidewalk_sim_status_never_carries_the_store(sidewalk_device, p256):
    sidewalk_device.write_credentials(_mfg_store(p256))
    status = json.dumps(sidewalk_device.status())
    scalar = p256.private_numbers().private_value.to_bytes(32, 'big')
    assert scalar.hex() not in status.lower() and 'mfg' not in status
    assert json.loads(status)['params'] == {'Light.Power': '0x02 bool', 'Light.Brightness': '0x03 int',
                                            'Location.Consent': '0x05 bool'}
    assert 'mfg' not in repr(sidewalk_device)


def test_sidewalk_sim_refuses_to_overwrite_a_device(sidewalk_device):
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    with pytest.raises(FileExistsError):
        SidewalkDeviceSim.create(sidewalk_device.state_dir, {})


def test_sidewalk_sim_sends_an_encoded_frame(sidewalk_device, p256):
    import base64

    sidewalk_device.write_credentials(_mfg_store(p256))
    state = json.loads((sidewalk_device.state_dir / 'device.json').read_text())
    state['wireless_device_id'] = '00000000-0000-0000-0000-000000000000'
    (sidewalk_device.state_dir / 'device.json').write_text(json.dumps(state))

    event = sidewalk_device.send({'Light': {'Power': False, 'Brightness': 60}})
    assert event['WirelessDeviceId'] == '00000000-0000-0000-0000-000000000000'
    # The default config codes every param in order: Name 1, Power 2, Brightness 3; each a one-byte key.
    assert base64.b64decode(event['PayloadData']) == b'a202f403183c'
    with pytest.raises(ValueError):
        sidewalk_device.send({'Light': {'Name': 'Porch'}})


class FakeSidewalkUser:
    """The User calls provision_sidewalk makes, in the order a phone app makes them."""

    def __init__(self, mfg, certificate='', ca_certificate='', assoc_error=None, config_status=200, assoc_results=None):
        self.mfg, self.config_status, self.calls = mfg, config_status, []
        # Association answers these in order, the last one for good.
        self.assoc_results = list(assoc_results) if assoc_results is not None else [assoc_error]
        self.certificate, self.ca_certificate = certificate, ca_certificate

    def sidewalk_claim(self, mac):
        self.calls.append(('claim', mac))
        return {'node_id': '00000000-0000-4000-8000-000000000000', 'mfg_binary': self.mfg, 'certificate': self.certificate,
                'ca_certificate': self.ca_certificate}

    def do_user_node_assoc(self, device, group_id):
        self.calls.append(('assoc', device.node_thing_name, bool(device.sign_challenge('c' * 64))))
        return self.assoc_results.pop(0) if len(self.assoc_results) > 1 else self.assoc_results[0]

    def put_node_config(self, group_id, node_id, config):
        self.calls.append(('config', node_id, config['info']['name']))
        return type('Resp', (), {'status_code': self.config_status, 'text': 'body'})()


def _fake_user(p256, **kwargs):
    from cryptography.hazmat.primitives.asymmetric import ec

    return FakeSidewalkUser(_mfg_store(p256), _cert_pem(p256), _cert_pem(ec.generate_private_key(ec.SECP256R1()), 'CA'),
                            **kwargs)


def test_provision_sidewalk_runs_the_app_flow_in_order(sidewalk_device, p256):
    from esp_morpheus.sdk.sidewalk import provision_sidewalk

    user = _fake_user(p256)
    record = provision_sidewalk(user, 'group-1', sidewalk_device, timezone='Asia/Kolkata')
    assert user.calls == [('claim', 'AABBCCDDEE01'), ('assoc', '00000000-0000-4000-8000-000000000000', True),
                          ('config', '00000000-0000-4000-8000-000000000000', 'sidewalk-sim')]
    assert sidewalk_device.read_params()['Time'] == {'TZ': 'Asia/Kolkata'}
    assert record['node_id'] == '00000000-0000-4000-8000-000000000000' and record['group_id'] == 'group-1'
    assert record['assoc_attempts'] == 1
    assert 'mfg_binary' not in record
    # Written over the Bluetooth path before association; the device still signs with its Sidewalk key.
    assert sidewalk_device.certificate == user.certificate == record['certificate']
    assert sidewalk_device.ca_certificate == user.ca_certificate


@pytest.mark.parametrize('user_kwargs, reason', [
    ({'assoc_error': 'ERROR_INITIATE_FAILED_403'}, 'association failed'),
    ({'config_status': 403}, 'config upload failed'),
    ({'config_status': 400}, 'config upload failed'),
])
def test_provision_sidewalk_names_the_failing_step(sidewalk_device, p256, user_kwargs, reason):
    from esp_morpheus.sdk.sidewalk import provision_sidewalk

    with pytest.raises(RuntimeError, match=reason):
        provision_sidewalk(_fake_user(p256, **user_kwargs), 'group-1', sidewalk_device)


@pytest.fixture
def no_assoc_wait(monkeypatch):
    from esp_morpheus.sdk import sidewalk

    monkeypatch.setattr(sidewalk, 'ASSOC_RETRY_INTERVAL', 0)
    return sidewalk


def test_provision_sidewalk_retries_association_until_the_certificate_is_listed(sidewalk_device, p256, no_assoc_wait):
    user = _fake_user(p256, assoc_results=['ERROR_VERIFY_FAILED_401', 'ERROR_VERIFY_FAILED_401', None])
    record = no_assoc_wait.provision_sidewalk(user, 'group-1', sidewalk_device)
    assert [c[0] for c in user.calls] == ['claim', 'assoc', 'assoc', 'assoc', 'config']
    assert record['node_id'] == '00000000-0000-4000-8000-000000000000'
    assert record['assoc_attempts'] == 3


def test_provision_sidewalk_gives_up_association_after_its_attempts(sidewalk_device, p256, no_assoc_wait):
    user = _fake_user(p256, assoc_error='ERROR_VERIFY_FAILED_401')
    with pytest.raises(RuntimeError, match='association failed: ERROR_VERIFY_FAILED_401'):
        no_assoc_wait.provision_sidewalk(user, 'group-1', sidewalk_device)
    assert [c[0] for c in user.calls] == ['claim'] + ['assoc'] * no_assoc_wait.ASSOC_ATTEMPTS


@pytest.mark.parametrize('failure', ['ERROR_INITIATE_FAILED_403', 'ERROR_VERIFY_FAILED_400', 'ERROR_NO_THING_NAME'])
def test_provision_sidewalk_retries_no_other_association_failure(sidewalk_device, p256, no_assoc_wait, failure):
    user = _fake_user(p256, assoc_results=[failure, None])
    with pytest.raises(RuntimeError, match=failure):
        no_assoc_wait.provision_sidewalk(user, 'group-1', sidewalk_device)
    assert [c[0] for c in user.calls] == ['claim', 'assoc']


def test_provision_sidewalk_skips_the_timezone_for_a_config_with_no_timezone_param(tmp_path, p256):
    """As the app does: a device whose config has no esp.param.tz is set up without one, not left half set up."""
    from esp_morpheus.sdk.sidewalk import provision_sidewalk
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    config = SidewalkDeviceSim.default_config()
    del config['services']
    device = SidewalkDeviceSim.create(tmp_path / 'dev', config, 'aa:bb:cc:dd:ee:03', radio=_radio())
    user = _fake_user(p256)
    provision_sidewalk(user, 'group-1', device, timezone='Asia/Kolkata')
    assert [c[0] for c in user.calls] == ['claim', 'assoc', 'config']
    assert device.read_params() == {'Light': {'Name': 'Light', 'Power': False, 'Brightness': 0}}


class _RecordingUser:
    """A User that records each MQTT publish and answers it."""

    def __init__(self):
        self.published = []

    def mqtt_publish_to_topic(self, thing_name, topic_name, data, transport=None):
        self.published.append((thing_name, topic_name, data, transport))
        return True


_NODE_ID = '00000000-0000-4000-8000-000000000000'


def test_write_timezone_publishes_nothing_for_a_config_with_no_timezone_param():
    from esp_morpheus.sdk.util import write_timezone

    user = _RecordingUser()
    assert write_timezone(user, _NODE_ID, 'params-group-1', _cfg(('Light', [('Power', 'esp.param.power', 'bool', 1)])),
                          'Asia/Kolkata') is False
    assert user.published == []


@pytest.mark.parametrize('transport', [None, 'sidewalk'])
def test_write_timezone_publishes_to_the_params_topic_of_any_service_holding_the_timezone_param(transport):
    from esp_morpheus.sdk.util import write_timezone

    user = _RecordingUser()
    config = _cfg(('Light', [('Power', 'esp.param.power', 'bool', 1)]), services=[('Clock', [('TZ', 'esp.param.tz', 'string')])])
    assert write_timezone(user, _NODE_ID, 'params-group-1', config, 'Asia/Kolkata', transport=transport) is True
    assert user.published == [(_NODE_ID, 'params-group-1/params', {'Clock': {'TZ': 'Asia/Kolkata'}}, transport)]


@pytest.fixture
def sidewalk_timezone_write(app_sim, monkeypatch):
    """Runs the app sim's timezone write with the given publish results; returns the calls it made on the user."""
    def run(*publish_results):
        results = iter(publish_results)
        calls = []

        def publish(thing_name, topic_name, data, transport=None):
            calls.append(('publish', thing_name, topic_name, data, transport))
            return next(results)

        monkeypatch.setenv('TZ', 'Asia/Kolkata')
        monkeypatch.setattr(app_sim.user, 'mqtt_publish_to_topic', publish)
        monkeypatch.setattr(app_sim.user, 'mqtt_disconnect_and_wait', lambda: calls.append(('disconnect',)))
        monkeypatch.setattr(app_sim.user, 'mqtt_connect', lambda: calls.append(('connect',)) or True)
        app_sim._write_sidewalk_cloud_timezone({
            'node_id': _NODE_ID, 'group_id': 'group-1', 'config': _cfg(services=[('Time', [('TZ', 'esp.param.tz', 'string')])])})
        return calls

    return run


_TIMEZONE_PUBLISH = ('publish', _NODE_ID, 'params-group-1/params', {'Time': {'TZ': 'Asia/Kolkata'}}, 'sidewalk')


def test_sidewalk_prov_reconnects_and_writes_the_timezone_on_the_second_try(app_sim, sidewalk_timezone_write, capsys):
    assert sidewalk_timezone_write(False, True) == [_TIMEZONE_PUBLISH, ('disconnect',), ('connect',), _TIMEZONE_PUBLISH]
    printed = capsys.readouterr().out
    assert f'Wrote timezone Asia/Kolkata to node {_NODE_ID}.' in printed
    assert 'Warning' not in printed
    assert app_sim.shadow_ops_count == 1


def test_sidewalk_prov_warns_when_the_timezone_write_fails_twice(app_sim, sidewalk_timezone_write, capsys):
    assert sidewalk_timezone_write(False, False) == [_TIMEZONE_PUBLISH, ('disconnect',), ('connect',), _TIMEZONE_PUBLISH]
    printed = capsys.readouterr().out
    assert f'Warning: could not write timezone Asia/Kolkata to node {_NODE_ID}' in printed
    assert 'Wrote timezone' not in printed
    assert app_sim.shadow_ops_count == 0


def test_sidewalk_sim_initial_params_take_bounds_and_skip_strings():
    from esp_morpheus.sims.sidewalk_device import initial_params

    config = {'devices': [{'id': 'Fan', 'params': [
        {'id': 'Name', 'type': 'esp.param.name', 'data_type': 'string'},
        {'id': 'Speed', 'data_type': 'int', 'bounds': {'min': 1, 'max': 5}},
        {'id': 'Setpoint', 'data_type': 'FLOAT'},
        {'id': 'Mode', 'data_type': 'string'},
    ]}], 'services': [{'id': 'Empty', 'params': [{'id': 'Note', 'data_type': 'string'}]}]}
    assert initial_params(config) == {'Fan': {'Name': 'Fan', 'Speed': 1, 'Setpoint': 0.0}}


def test_sidewalk_sim_refuses_a_timezone_its_config_has_no_param_for(tmp_path):
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    config = SidewalkDeviceSim.default_config()
    del config['services']
    device = SidewalkDeviceSim.create(tmp_path / 'dev', config, 'aa:bb:cc:dd:ee:02')
    with pytest.raises(ValueError, match='no timezone'):
        device.write_timezone('Asia/Kolkata')
    assert 'Time' not in device.read_params()


def test_sidewalk_sim_holds_what_it_sends(sidewalk_device, p256):
    sidewalk_device.write_credentials(_mfg_store(p256))
    state = json.loads((sidewalk_device.state_dir / 'device.json').read_text())
    state['wireless_device_id'] = '00000000-0000-0000-0000-000000000000'
    (sidewalk_device.state_dir / 'device.json').write_text(json.dumps(state))
    sidewalk_device._radio = _radio()

    sidewalk_device.send({'Light': {'Brightness': 60}})
    assert sidewalk_device.read_params()['Light'] == {'Name': 'Light', 'Power': False, 'Brightness': 60}


def test_sidewalk_sim_sends_its_location_only_with_consent(sidewalk_device, p256):
    sidewalk_device.write_credentials(_mfg_store(p256))
    state = json.loads((sidewalk_device.state_dir / 'device.json').read_text())
    state['wireless_device_id'] = '00000000-0000-0000-0000-000000000000'
    (sidewalk_device.state_dir / 'device.json').write_text(json.dumps(state))
    sidewalk_device._radio = _radio()

    assert sidewalk_device.send_location(11.5, 22.75)['WirelessDeviceId'] == '00000000-0000-0000-0000-000000000000'
    sidewalk_device.send({'Location': {'Consent': False}})
    with pytest.raises(ValueError, match='consent is withheld'):
        sidewalk_device.send_location(11.5, 22.75)
    assert len(sidewalk_device._radio.data.published) == 2


def test_sidewalk_sim_refuses_a_location_its_config_has_no_service_for(tmp_path):
    from esp_morpheus.sims.sidewalk_device import SidewalkDeviceSim

    config = SidewalkDeviceSim.default_config()
    del config['services']
    device = SidewalkDeviceSim.create(tmp_path / 'dev', config, 'aa:bb:cc:dd:ee:02')
    with pytest.raises(ValueError, match='no location service'):
        device.send_location(11.5, 22.75)


def test_provision_sidewalk_writes_nothing_from_a_bad_store(sidewalk_device, p256):
    from esp_morpheus.sdk.sidewalk import MfgError, provision_sidewalk

    user = FakeSidewalkUser(_mfg_store(p256, version=7), _cert_pem(p256), _cert_pem(p256, 'CA'))
    with pytest.raises(MfgError):
        provision_sidewalk(user, 'group-1', sidewalk_device)
    assert sidewalk_device.node_thing_name is None and sidewalk_device.certificate is None
    assert [c[0] for c in user.calls] == ['claim']


def test_provision_sidewalk_stops_on_a_certificate_for_another_key(sidewalk_device, p256):
    from cryptography.hazmat.primitives.asymmetric import ec
    from esp_morpheus.sdk.sidewalk import provision_sidewalk

    other = ec.generate_private_key(ec.SECP256R1())
    user = FakeSidewalkUser(_mfg_store(p256), _cert_pem(other), _cert_pem(other, 'CA'))
    with pytest.raises(ValueError):
        provision_sidewalk(user, 'group-1', sidewalk_device)
    assert [c[0] for c in user.calls] == ['claim']


@pytest.mark.parametrize('status', [400, 403, 501, 503])
def test_sidewalk_claim_raises_on_anything_but_200(status):
    from esp_morpheus.sdk.user import User

    user = User.__new__(User)
    user.sidewalk_claim_request = lambda mac: type('Resp', (), {'status_code': status, 'text': 'no'})()
    with pytest.raises(RuntimeError, match=f'\\({status}\\)'):
        user.sidewalk_claim('AABBCCDDEE01')


_CONFIG_PATH = '/v1/groups/group-1/nodes/node-1/config'


def test_put_node_config_sends_the_config():
    config = {'devices': [], 'info': {'name': 'x'}}
    calls = []
    _api_user({('PUT', _CONFIG_PATH): 'resp'}, calls).put_node_config('group-1', 'node-1', config)
    assert json.loads(calls[0][2]) == config


def test_sidewalk_claim_decodes_the_store(p256):
    import base64

    from esp_morpheus.sdk.user import User

    body = {'node_id': '00000000-0000-4000-8000-000000000000', 'mfg_binary_b64': base64.b64encode(_mfg_store(p256)).decode(),
            'certificate': _cert_pem(p256), 'ca_certificate': _cert_pem(p256, 'CA')}
    user = User.__new__(User)
    user.sidewalk_claim_request = lambda mac: type('Resp', (), {'status_code': 200, 'json': lambda self: body})()
    claim = user.sidewalk_claim('AABBCCDDEE01')
    assert claim['mfg_binary'] == _mfg_store(p256)
    assert {k: v for k, v in claim.items() if k != 'mfg_binary'} == {
        'node_id': '00000000-0000-4000-8000-000000000000', 'certificate': body['certificate'],
        'ca_certificate': body['ca_certificate']}


def test_sidewalk_sim_init_creates_an_unprovisioned_device(run, tmp_path, monkeypatch):
    monkeypatch.setenv('MORPHEUS_CACHE_DIR', str(tmp_path))
    monkeypatch.setattr('esp_morpheus.paths._repo_root', None)
    result = run('admin', 'sidewalk-sim', 'light1', '--init', '--mac', '02:00:00:00:00:01')
    assert result.exit_code == 0, result.output
    state = json.loads((tmp_path / 'sim' / 'sidewalk' / 'light1' / 'device.json').read_text())
    assert state['mac_addr'] == '020000000001'
    assert state['config']['devices'][0]['id'] == 'Light'
    assert run('admin', 'sidewalk-sim', 'light1', '--init').exit_code == output.EXIT_FAILURE


# --- preconditions ----------------------------------------------------------

def _unready_node(**ready):
    """A Device with every precondition unmet, past __init__ so it needs no MQTT stack."""
    from esp_morpheus.sdk.device import Device

    node = Device.__new__(Device)
    node.mqtt_connection = node.shadow_client = node.group_id = None
    node.node_key = node.node_cert = node.node_thing_name = None
    node.not_ready = None
    for name, value in ready.items():
        setattr(node, name, value)
    return node


def _device_ctx(node):
    ctx = click.Context(device, obj=Session())
    ctx.obj.select_device('node_light')
    ctx.obj._device = node
    return ctx


# Every guarded method that reports a refusal through its return value, with that value.
@pytest.mark.parametrize('method, blocked, args', [
    ('sign_challenge', None, ('challenge',)),
    ('sign_matter_attestation', None, (b'nocsr', b'challenge')),
    ('update_named_shadow', False, ('local', {})),
    ('update_shadow', False, ('{}',)),
    ('destroy_test_node', False, ()),
    ('register_test_node', False, ()),
    ('publish_to_cloud', False, ({},)),
    ('send_direct_notification', False, ({},)),
    ('get_group_info', None, ()),
    ('get_schedule_version', None, ()),
    ('get_schedule_details', None, ()),
    ('publish_timeseries_data', False, ('k', 'int', 1)),
    ('publish_timeseries_batch', False, ([{'k': 'a'}],)),
    ('set_node_config', False, ({},)),
    ('subscribe', False, ()),
    ('unsubscribe', False, ('topic',)),
    ('get_trigger_version', None, ()),
    ('get_trigger_details', None, ()),
])
def test_a_blocked_call_returns_what_it_always_returned(method, blocked, args):
    """The guard reports the condition without changing any caller's contract."""
    node = _unready_node()
    assert getattr(node, method)(*args) is blocked
    assert node.not_ready is not None


@pytest.mark.parametrize('subgroups, suffix', [(None, 'g1'), ([], 'g1'), (['s1'], 'g1-s1'), (['s1', 's2'], 'g1-s1-s2')])
def test_a_node_topic_joins_subgroups_with_a_dash(subgroups, suffix):
    """The backend splits the group part of the notify topic on "-", as the firmware writes it."""
    node = _unready_node(mqtt_connection=object(), group_id='g1', subgroup_ids=subgroups, node_thing_name='n1')
    topics = []
    node._publish_to_topic = lambda topic, payload, kind: topics.append(topic) or True

    node.send_direct_notification({}, basic_ingest=False)
    node.publish_timeseries_data('k', 'int', 1, basic_ingest=False)
    node.publish_timeseries_batch([{'k': 'a'}], basic_ingest=False)

    assert topics == [f'rainmaker/nodes/n1/notify/{suffix}', f'rainmaker/nodes/n1/ts/{suffix}',
                      f'rainmaker/nodes/n1/ts/{suffix}/batch']


def test_a_refusal_is_never_silent_by_default():
    """A method that states no return value raises, so a caller cannot miss the refusal."""
    from esp_morpheus.sdk.errors import NotReadyError, requires

    class Probe:
        node_thing_name = None
        not_ready = None
        not_ready_subject = 'node'
        not_ready_log = staticmethod(print)

        @requires('node_id')
        def act(self):
            return 'ran'

    probe = Probe()
    with pytest.raises(NotReadyError) as raised:
        probe.act()
    assert raised.value.need == 'node_id'
    assert str(raised.value) == 'the node has no thing name'
    assert probe.not_ready.need == 'node_id'


def test_the_guard_does_not_touch_an_exception_from_the_method():
    """The guard checks preconditions and then stands aside."""
    from esp_morpheus.sdk.errors import requires

    class Probe:
        mqtt_connection = None
        not_ready = None
        not_ready_subject = 'probe'
        not_ready_log = staticmethod(print)

        @requires('mqtt', blocked=False)
        def boom(self):
            raise RuntimeError('from the body')

    probe = Probe()
    assert probe.boom() is False

    probe.mqtt_connection = object()
    with pytest.raises(RuntimeError, match='from the body'):
        probe.boom()
    assert probe.not_ready is None


def test_the_first_unmet_precondition_is_the_one_reported():
    """A node with neither connection nor group info needs connecting before grouping."""
    node = _unready_node()
    node.send_direct_notification({})
    assert node.not_ready.need == 'mqtt'

    node.mqtt_connection = object()
    node.send_direct_notification({})
    assert node.not_ready.need == 'group_info'


def test_a_call_that_runs_clears_an_earlier_reason():
    node = _unready_node()
    assert node.get_group_info() is None
    node.mqtt_connection = object()
    node.subscribe(topic='rainmaker/nodes/node_light/from_cloud')
    assert node.not_ready is None


def test_the_shadow_branch_reports_the_shadow_it_needs():
    """`subscribe --shadow` needs more than the connection the decorator can check."""
    node = _unready_node(mqtt_connection=object(), node_thing_name='node_light')
    assert node.subscribe(shadow_name='local') is False
    assert node.not_ready.need == 'shadow'


def test_a_command_names_the_precondition_and_the_remedy(capsys):
    node = _unready_node(mqtt_connection=object(), node_thing_name='node_light')
    ctx = _device_ctx(node)
    shell.dispatch(device, ctx, ['direct-notify', '{"push":true}'])
    message = capsys.readouterr().out
    assert 'the node has no group info' in message
    assert 'run `group-info` first' in message


def test_a_refused_call_is_not_read_as_an_answer(capsys):
    """`group-info` may not conclude the node has no group when it never got to ask."""
    node = _unready_node()
    shell.dispatch(device, _device_ctx(node), ['group-info'])
    message = capsys.readouterr().out
    assert 'Failed to fetch the group info' in message
    assert 'run `connect` first' in message
    assert 'not associated with any group' not in message


def test_a_failure_of_its_own_is_not_blamed_on_a_precondition(capsys):
    """A reason recorded by an earlier command may not leak into the next one's message."""
    node = _unready_node(mqtt_connection=object(), node_thing_name='node_light')
    ctx = _device_ctx(node)
    shell.dispatch(device, ctx, ['direct-notify', '{"push":true}'])
    capsys.readouterr()

    shell.dispatch(device, ctx, ['publish', 'local', 'not-json'])
    message = capsys.readouterr().out
    assert 'Invalid JSON' in message
    assert 'group info' not in message


def test_a_raised_precondition_reaches_the_shell_with_its_remedy(capsys):
    """A command that refuses by raising names the condition and the remedy, like one that
    refuses by returning."""
    from esp_morpheus.sdk.errors import requires

    @click.command('probe')
    @pass_device
    def probe(node):
        requires('node_id')(lambda self: None)(node)

    group = click.Group('device', commands={'probe': probe})
    node = _unready_node(group_id=None)
    ctx = _device_ctx(node)
    shell.dispatch(group, ctx, ['probe'])
    message = capsys.readouterr().out
    assert 'the node has no thing name' in message
    assert 'NotReadyError' not in message


def test_connect_prints_what_the_cloud_sends_back(capsys):
    """A reply on from_cloud is a result, so `connect` registers a printer for it."""
    import json as _json
    from queue import Queue

    node = _unready_node(mqtt_connection=object(), node_thing_name='node_light')
    node.from_cloud_queue = Queue()
    node.callbacks = {'from_cloud': None, 'params': None, 'shadow': None}
    node.connect = lambda: True

    ctx = _device_ctx(node)
    shell.dispatch(device, ctx, ['connect'])
    assert node.callbacks['from_cloud'] is output.inbound
    capsys.readouterr()

    node.on_message_received('rainmaker/nodes/node_light/from_cloud',
                             _json.dumps({'getGroupInfo': {'pgrp': 'grp-1'}}).encode())
    shown = capsys.readouterr().out
    assert 'rainmaker/nodes/node_light/from_cloud' in shown
    assert 'grp-1' in shown


def _unready_user(**ready):
    """A User with every precondition unmet, past __init__ so it needs no MQTT stack."""
    from esp_morpheus.sdk.user import User

    account = User.__new__(User)
    account.username = 'someone@example.com'
    account.token = 'a-token'
    account.mqtt_connection = account.shadow_client = None
    account.not_ready = None
    for name, value in ready.items():
        setattr(account, name, value)
    return account


def _user_ctx(account):
    ctx = click.Context(user, obj=Session())
    ctx.obj.select_user(account.username)
    ctx.obj._user = account
    return ctx


# Every guarded User method, all of which report a refusal through their return value.
@pytest.mark.parametrize('method, args', [
    ('mqtt_publish_to_topic', ('node_light', 'params-g1/params', {})),
    ('mqtt_publish_to_group_control', ('grp-1', {})),
    ('read_shadow', ('node_light', 'local')),
])
def test_a_blocked_user_call_returns_what_it_always_returned(method, args):
    """The guard reports the condition without changing any caller's contract."""
    account = _unready_user()
    assert getattr(account, method)(*args) is False
    assert account.not_ready.need == 'mqtt'


class _RecordingConnection:
    def __init__(self):
        self.topics = []

    def publish(self, topic, payload, qos):
        self.topics.append(topic)

        class Done:
            def result(self):
                return None
        return Done(), None


@pytest.mark.parametrize('transport, topic', [
    (None, 'rainmaker/nodes/node_light/user/params-g1/params'),
    ('mqtt', 'rainmaker/nodes/node_light/user/params-g1/params'),
    ('bridge', 'rainmaker/nodes/node_light/user/params-g1/params'),
    ('matter_bridge', 'rainmaker/nodes/node_light/user/params-g1/params'),
    ('sidewalk', 'rainmaker_sidewalk/nodes/node_light/user/params-g1/params'),
])
def test_a_to_node_message_goes_to_the_topic_its_transport_names(transport, topic):
    connection = _RecordingConnection()
    account = _unready_user(mqtt_connection=connection)
    assert account.mqtt_publish_to_topic('node_light', 'params-g1/params', {}, transport=transport)
    assert connection.topics == [topic]


class _PublishingUser:
    def __init__(self):
        self.published = []

    def mqtt_publish_to_topic(self, thing_name, topic_name, data, transport=None):
        self.published.append((thing_name, topic_name, transport))
        return True


def _app_with_group(group):
    from esp_morpheus.sims.app import AppSim

    app = AppSim.__new__(AppSim)
    app.user = _PublishingUser()
    app.selected_group = group
    app.shadow_ops_count = app.mqtt_msg_count = app.http_api_count = 0
    app._print_stats = lambda: None
    return app


@pytest.mark.parametrize('node_details, transport', [
    ({'n1': {'cloud_transport': 'sidewalk'}}, 'sidewalk'),
    ({'n1': {'cloud_transport': 'mqtt'}}, 'mqtt'),
    ({}, None),
])
def test_app_sim_update_publishes_where_get_groups_says(node_details, transport):
    """The app picks the topic from the node's transport in GET /v1/groups, as the phone app does."""
    app = _app_with_group({'group_id': 'g1', 'node_ids': ['n1'], 'node_details': node_details})
    app.handle_device_command('update', ['n1', '{"Light": {"Power": true}}'])
    assert app.user.published == [('n1', 'params-g1/params', transport)]


def test_a_precondition_names_the_subject_it_is_about():
    """One token, two subjects: the node and the app each hold an MQTT connection of their own."""
    account = _unready_user()
    account.read_shadow('node_light', 'local')
    assert str(account.not_ready) == 'the user has no MQTT connection'

    node = _unready_node()
    node.publish_to_cloud({})
    assert str(node.not_ready) == 'the node has no MQTT connection'


def test_a_user_command_names_the_precondition_and_the_remedy(capsys):
    account = _unready_user()
    shell.dispatch(user, _user_ctx(account),
                   ['publish', 'node_light', 'params-g1/params', '{"Power":true}'])
    message = capsys.readouterr().out
    assert 'the user has no MQTT connection' in message
    assert 'run `connect` first' in message


def test_a_user_failure_of_its_own_is_not_blamed_on_a_precondition(capsys):
    """A reason recorded by an earlier command may not leak into the next one's message."""
    account = _unready_user()
    ctx = _user_ctx(account)
    shell.dispatch(user, ctx, ['read-shadow', 'node_light', 'local'])
    capsys.readouterr()

    account.mqtt_connection = object()
    shell.dispatch(user, ctx, ['publish', 'node_light', 'params-g1/params', 'not-json'])
    message = capsys.readouterr().out
    assert 'Invalid JSON' in message
    assert 'MQTT connection' not in message


def test_a_shadow_arrival_does_not_wait_for_v(capsys):
    """What the cloud told the app happened, so it shows; what the app is doing does not."""
    from esp_morpheus.sdk import user as sdk

    output.configure(verbose=0)
    sdk.user_log("Publishing to topic 'rainmaker/nodes/node_light/user/params-g1/params'")
    assert capsys.readouterr().out == ''

    sdk.user_event('[local][v4][reported] updated to {"Power": true}')
    # Printed literally: rich would read `[reported]` as a style and fail on it.
    assert '[local][v4][reported]' in capsys.readouterr().out


def test_a_protocol_event_does_not_wait_for_v(capsys):
    """What the cloud told the node happened, so it shows; what the node is doing does not."""
    from esp_morpheus.sdk import device as sdk

    sdk.device_event('[local][v4][reported] update accepted {"Power": true}')
    assert 'update accepted' in capsys.readouterr().out

    sdk.device_log('Subscribing to topic: rainmaker/nodes/node_light/from_cloud')
    assert capsys.readouterr().out == ''


def test_a_message_prints_where_it_arrived(capsys):
    """Inline and in order: a message is not held until the command that it landed during ends."""
    output.inbound('rainmaker/nodes/node_light/params-g1/params', {'Power': True})
    output.ok('the command finished')
    shown = capsys.readouterr().out
    assert shown.index('Power') < shown.index('the command finished')


def test_a_record_is_never_cut_open_by_a_message():
    """The two orders interleave; they must not split. A message delivered from another thread
    part-way through a record has to wait for the record, and no longer."""
    import threading

    from rich.console import Console

    arrived = []

    class InterruptingFile:
        """A terminal that lets a subscription deliver in the middle of a record."""

        def __init__(self):
            self.lines = []
            self.intruder = None

        def write(self, text):
            self.lines.append(text)
            if self.intruder is None:
                self.intruder = threading.Thread(target=output.inbound, args=(
                    'rainmaker/nodes/node_light/params-g1/params', {'Power': True}))
                self.intruder.start()
                arrived.append(True)

        def flush(self):
            pass

        def isatty(self):
            return False

    terminal = InterruptingFile()
    output._state.out = output._state.msg = Console(file=terminal, soft_wrap=True, width=100)
    output.emit_kv('Group info', {'group_id': 'gzncge', 'subgroup_ids': ['a', 'b']})
    terminal.intruder.join(timeout=5)
    assert arrived, 'the subscription never got a chance to interrupt'

    text = ''.join(terminal.lines)
    record_ends = text.index('gzncge') + len('gzncge')
    assert text.index('Power') > record_ends, 'the message landed inside the record'


def test_a_nested_block_is_allowed():
    """A helper that takes the lock may be called from a caller that already holds it."""
    with output.block():
        with output.block():
            output.ok('nested')


def test_an_idle_message_prints_in_one_write():
    """The prompt is redrawn after every write, so a split block would have one drawn through
    the middle of it."""
    class CountingFile:
        def __init__(self):
            self.writes = []

        def write(self, text):
            self.writes.append(text)

        def flush(self):
            pass

        def isatty(self):
            return False

    from rich.console import Console

    counted = CountingFile()
    output._state.msg = Console(file=counted, soft_wrap=True)
    output.inbound('rainmaker/nodes/node_light/from_cloud', {'getGroupInfo': {'pgrp': 'g1'}})
    body = ''.join(counted.writes)
    assert len([w for w in counted.writes if w.strip()]) == 1
    assert 'rainmaker/nodes/node_light/from_cloud' in body
    assert 'getGroupInfo' in body


def test_an_inbound_message_is_not_a_payload(capsys):
    """Under --json a subscription delivers whenever it likes, so it must stay off stdout."""
    output.configure(json_mode=True)
    output.inbound('rainmaker/nodes/node_light/from_cloud', {'getGroupInfo': {'pgrp': 'grp-1'}})
    output.emit_json({'group_id': 'grp-1'})
    captured = capsys.readouterr()
    assert 'getGroupInfo' in captured.err
    assert 'getGroupInfo' not in captured.out


def test_the_device_trace_is_quiet_until_v(capsys):
    from esp_morpheus.sdk import device as sdk

    output.configure(verbose=0)
    sdk.device_log('Subscribing to topic: rainmaker/nodes/node_light/from_cloud')
    assert capsys.readouterr().out == ''

    output.configure(verbose=1)
    sdk.device_log('[local][v3][reported] updated to {"x": 1}')
    # Printed literally: rich would read `[reported]` as a style and fail on it.
    assert '[local][v3][reported]' in capsys.readouterr().out


# --- the shell --------------------------------------------------------------

def _shell_ctx(group=user):
    ctx = click.Context(group, obj=Session())
    ctx.obj.select_user('someone')
    return ctx


def test_split_line_keeps_a_bare_json_payload():
    """Typing a payload without quotes is how the shell has always taken one."""
    assert shell.split_line('direct-notify {"push":true}') == ['direct-notify', '{"push":true}']
    assert shell.split_line('set-params {"Light": {"Power": true}}') == [
        'set-params', '{"Light": {"Power": true}}']
    assert shell.split_line('send [1, 2]') == ['send', '[1, 2]']


def test_split_line_still_splits_like_a_shell():
    assert shell.split_line("notify '{\"push\":true}'") == ['notify', '{"push":true}']
    assert shell.split_line('group create "my group"') == ['group', 'create', 'my group']
    assert shell.split_line('set-params --file "a {b}.json"') == [
        'set-params', '--file', 'a {b}.json']
    assert shell.split_line('   ') == []


def test_completion_tree_follows_the_command_tree():
    with _shell_ctx() as ctx:
        tree = shell._completion_tree(user, ctx)
    assert 'group' in tree and 'create' in tree['group']
    assert 'subgroup' in tree['group'] and 'add-node' in tree['group']['subgroup']
    # The shell's own words belong only at the top level.
    assert {'help', 'q', 'quit'} <= set(tree)
    assert 'help' not in tree['group']


def test_completion_tree_has_no_admin_under_a_user():
    with _shell_ctx() as ctx:
        assert 'admin' not in shell._completion_tree(user, ctx)


def test_admin_completion_tree():
    ctx = click.Context(admin, obj=Session())
    with ctx:
        tree = shell._completion_tree(admin, ctx)
    assert {'test-data', 'bot-user', 'platforms', 'clients', 'providers', 'ses', 'sns',
            'guide'} <= set(tree)
    assert 'setup' in tree['test-data']


def test_device_completion_tree():
    ctx = click.Context(device, obj=Session())
    with ctx:
        tree = shell._completion_tree(device, ctx)
    assert {'connect', 'subscribe', 'to-cloud', 'group-info', 'set-node-config'} <= set(tree)


def test_dispatch_contains_a_usage_error():
    """A bad command must return, not exit — otherwise one typo ends the session."""
    with _shell_ctx() as ctx:
        shell.dispatch(user, ctx, ['group', 'create'])       # missing NAME
        shell.dispatch(user, ctx, ['not-a-command'])
        shell.dispatch(user, ctx, ['group', 'not-a-thing'])


def test_dispatch_contains_a_raised_exception(monkeypatch):
    @click.command('boom')
    def boom():
        raise RuntimeError('the deployment fell over')

    with _shell_ctx() as ctx:
        user.add_command(boom)
        try:
            shell.dispatch(user, ctx, ['boom'])
        finally:
            user.commands.pop('boom')


def test_dispatch_contains_a_command_failure():
    @click.command('nope')
    def nope():
        output.fail('could not do the thing')

    with _shell_ctx() as ctx:
        user.add_command(nope)
        try:
            shell.dispatch(user, ctx, ['nope'])
        finally:
            user.commands.pop('nope')


def test_help_for_a_nested_command_does_not_raise(capsys):
    with _shell_ctx() as ctx:
        shell._print_help(user, ctx, [])
        shell._print_help(user, ctx, ['group'])
        shell._print_help(user, ctx, ['group', 'subgroup', 'add-node'])
        shell._print_help(user, ctx, ['not-a-command'])


# --- the formatter ----------------------------------------------------------

class FakeResponse:
    def __init__(self, status_code, payload=None, text=None, reason='OK'):
        self.status_code = status_code
        self.reason = reason
        self._payload = payload
        self.text = text if text is not None else (json.dumps(payload) if payload else '')

    def json(self):
        if self._payload is None:
            raise ValueError('no json')
        return self._payload


def test_emit_response_returns_the_body_on_success():
    assert output.emit_response(FakeResponse(200, {'nodes': []})) == {'nodes': []}


def test_emit_response_fails_on_4xx():
    with pytest.raises(output.CommandError) as caught:
        output.emit_response(FakeResponse(400, {'description': 'bad group id'}))
    assert caught.value.exit_code == output.EXIT_FAILURE
    assert 'bad group id' in str(caught.value)


def test_emit_response_reports_401_as_an_auth_failure():
    """A script retries credentials on 3 and gives up on 1, so the codes must differ."""
    with pytest.raises(output.AuthError) as caught:
        output.emit_response(FakeResponse(403, {'description': 'forbidden'}))
    assert caught.value.exit_code == output.EXIT_AUTH


def test_emit_response_accepts_an_empty_204():
    assert output.emit_response(FakeResponse(204, text=''), 'deleted') is None


def test_emit_response_handles_a_non_json_body():
    with pytest.raises(output.CommandError):
        output.emit_response(FakeResponse(502, text='<html>gateway</html>'))


def test_json_mode_puts_only_the_payload_on_stdout(capsys):
    output.configure(json_mode=True)
    output.ok('this is progress, not payload')
    output.emit_json({'nodes': ['a']})
    captured = capsys.readouterr()
    assert json.loads(captured.out) == {'nodes': ['a']}
    assert 'progress' in captured.err


def test_json_mode_keeps_an_sdk_print_off_stdout(capsys):
    """The SDK prints progress and protocol errors on stdout itself, which would corrupt the
    payload a script pipes into jq."""
    output.configure(json_mode=True)
    print('[CORS ERROR] preflight failed')
    output.emit_json({'nodes': []})
    captured = capsys.readouterr()
    assert json.loads(captured.out) == {'nodes': []}
    assert 'CORS ERROR' in captured.err


def test_configure_restores_stdout(capsys):
    output.configure(json_mode=True)
    output.configure(json_mode=False)
    print('back on stdout')
    assert 'back on stdout' in capsys.readouterr().out


def test_the_request_trace_is_off_by_default():
    """The trace prints bearer tokens and STS session credentials verbatim, so it is opt-in."""
    from esp_morpheus.sdk import user as user_sdk

    output.configure()
    assert user_sdk.request_logging is False
    output.configure(verbose=1)
    assert user_sdk.request_logging is True
    output.configure()


class _TraceSession:
    def __init__(self, payload):
        self.payload = payload

    def request(self, **kwargs):
        resp = FakeResponse(200, self.payload)
        resp.headers = {'Content-Type': 'application/json'}
        return resp


def _traced_user(payload):
    from esp_morpheus.sdk.user import User

    user = User.__new__(User)
    user.api_gateway_url = 'https://api.example.com'
    user.region = 'us-east-1'
    user.credentials = {'AccessKeyId': 'AKIDEXAMPLE', 'SecretKey': 'not-a-secret', 'SessionToken': 'not-a-token'}
    # Static credentials in place of a boto3 session, which a unit test must not build.
    creds = Credentials('AKIDEXAMPLE', 'not-a-secret', 'not-a-token')
    user._boto3_session = SimpleNamespace(get_credentials=lambda: creds)
    user._boto3_session_creds = user.credentials
    user._session = _TraceSession(payload)
    return user


def test_the_request_trace_redacts_key_material(capsys, monkeypatch):
    from esp_morpheus.sdk import user as user_sdk

    monkeypatch.setattr(user_sdk, 'request_logging', True)
    body = {'node_id': '00000000-0000-4000-8000-000000000000', 'mfg_binary_b64': 'MFGSECRET', 'nested': [{'private_key': 'PKSECRET'}]}
    _traced_user(body).sidewalk_claim_request('AABBCCDDEE01', skip_cors_check=True)
    user_sdk.trace_response(FakeResponse(200, body))
    user_sdk.trace_request('PUT', 'https://api.example.com/x', json.dumps({'matter_private_key': 'PKSECRET'}))
    printed = capsys.readouterr().out
    assert 'MFGSECRET' not in printed and 'PKSECRET' not in printed
    assert '00000000-0000-4000-8000-000000000000' in printed and '<redacted' in printed


def test_the_request_trace_keeps_tokens_and_non_json_bodies():
    from esp_morpheus.sdk.user import redact_body

    assert json.loads(redact_body(json.dumps({'accesstoken': 'tok'}))) == {'accesstoken': 'tok'}
    assert redact_body('<html>gateway</html>') == '<html>gateway</html>'
    assert redact_body(None) is None


PEM = ('-----BEGIN CERTIFICATE-----\n'
       'MIIB4jCCAYigAwIBAgIJANIUpyPq89ZYMAoGCCqGSM49BAMCMEQxIDAeBgorBgEE\n'
       '-----END CERTIFICATE-----')


def test_a_multiline_value_is_copyable(capsys):
    """A PEM has to paste into a file or openssl unchanged, so no line may carry an indent."""
    output.emit_kv(None, {'short': 'x', 'Root CA': PEM})
    printed = capsys.readouterr().out
    assert '  Root CA:' in printed
    assert PEM in printed
    for line in PEM.splitlines():
        assert f'\n{line}\n' in printed, f'{line!r} is indented'


def test_a_list_value_is_one_item_per_line_in_the_value_column(capsys):
    """A list of ids is a field, not a block: it stays in the value column, unlike a PEM."""
    output.emit_kv(None, {'group_id': 'azkjt2', 'nodes': ['node_multi', 'node_switch']})
    lines = capsys.readouterr().out.splitlines()
    column = lines[0].index('azkjt2')
    assert lines[1].index('node_multi') == column
    assert lines[2].index('node_switch') == column
    assert lines[2].strip() == 'node_switch'      # no repeated key


def test_a_list_value_stays_an_array_in_the_payload(capsys):
    output.configure(raw=True)
    output.emit_kv(None, {'nodes': ['node_multi', 'node_switch']})
    assert json.loads(capsys.readouterr().out)['nodes'] == ['node_multi', 'node_switch']


def test_single_line_values_stay_in_the_key_column(capsys):
    output.emit_kv(None, {'group_id': 'azkjt2', 'Fabric ID': '617A6B6A74320000'}, min_width=14)
    first, second = capsys.readouterr().out.splitlines()[:2]
    assert first.index('azkjt2') == second.index('617A6B6A74320000')


GROUP_WITH_SUBGROUPS = {
    'group_id': 'azkjt2', 'group_name': 'My Home', 'access_type': 'primary',
    'node_ids': ['node_multi'],
    'subgroups': [{'subgroup_id': 'sg7f2a', 'subgroup_name': 'Kitchen', 'node_ids': ['node_multi']},
                  {'subgroup_id': 'sg91bc', 'subgroup_name': 'Hallway', 'node_ids': []}],
}


def test_group_blocks_share_one_key_column(capsys):
    """A plain group and a Matter one sit in the same listing, so their values must line up."""
    from esp_morpheus.cli.groups import emit_group

    emit_group(GROUP_WITH_SUBGROUPS)
    emit_group({'group_id': 'zfqm28'})
    lines = capsys.readouterr().out.splitlines()
    assert lines[0].index('azkjt2') == lines[-1].index('zfqm28')


def test_a_group_listing_shows_its_subgroup_ids(capsys):
    """Every other subgroup command takes a subgroup_id, so the listing has to yield one."""
    from esp_morpheus.cli.groups import emit_group

    emit_group(GROUP_WITH_SUBGROUPS)
    lines = capsys.readouterr().out.splitlines()
    printed = '\n'.join(lines)
    assert 'sg7f2a' in printed and 'Kitchen' in printed
    assert 'sg91bc' in printed and 'Hallway' in printed
    # One subgroup per line, aligned with the values above it.
    kitchen = next(line for line in lines if 'Kitchen' in line)
    hallway = next(line for line in lines if 'Hallway' in line)
    assert kitchen.index('Kitchen') == hallway.index('Hallway')
    assert hallway.strip().startswith('Hallway')


def test_a_group_listing_names_the_group(capsys):
    from esp_morpheus.cli.groups import emit_group

    emit_group(GROUP_WITH_SUBGROUPS)
    assert 'My Home' in capsys.readouterr().out



def test_the_matter_marker_stays_out_of_the_payload(capsys):
    """`--raw` has to report a group_id something else can use, not one with a label glued on."""
    from esp_morpheus.cli.groups import emit_group

    output.configure(raw=True)
    emit_group({'group_id': 'azkjt2', 'matter': {'fabric_id': '617A6B6A74320000'}})
    payload = json.loads(capsys.readouterr().out)
    assert payload['group_id'] == 'azkjt2'
    assert payload['matter'] == {'fabric_id': '617A6B6A74320000'}


def test_raw_prints_the_payload_as_json(capsys):
    output.configure(raw=True)
    output.emit_kv('Ignored title', {'group_id': 'ge5aq6'})
    assert json.loads(capsys.readouterr().out) == {'group_id': 'ge5aq6'}


def test_a_piped_payload_carries_no_colour(capsys, monkeypatch):
    """FORCE_COLOR asks rich to colour a pipe, which writes escape codes into JSON something is
    about to parse."""
    monkeypatch.setenv('FORCE_COLOR', '3')
    output.configure(raw=True)
    output.emit_kv(None, {'group_id': 'ge5aq6'})
    assert json.loads(capsys.readouterr().out) == {'group_id': 'ge5aq6'}


def test_raw_keeps_messages_on_stdout(capsys):
    """--raw changes the layout only. --json is the one that reserves stdout."""
    output.configure(raw=True)
    output.ok('progress')
    captured = capsys.readouterr()
    assert 'progress' in captured.out and captured.err == ''


def test_json_implies_raw():
    output.configure(json_mode=True)
    assert output.structured() and output.json_mode()
    output.configure(raw=True)
    assert output.structured() and not output.json_mode()
    output.configure()
    assert not output.structured()


def test_parse_json_arg_rejects_bad_json():
    with pytest.raises(output.CommandError):
        output.parse_json_arg('{not json')


def test_parse_json_arg_reads_a_file(tmp_path):
    path = tmp_path / 'payload.json'
    path.write_text('{"a": 1}')
    assert output.parse_json_arg('', str(path)) == {'a': 1}


def test_read_json_file_reports_a_missing_file():
    with pytest.raises(output.CommandError):
        output.read_json_file('/nonexistent/payload.json')


# --- node service credentials and the KVS viewer --------------------------------

class _Response:
    def __init__(self, status_code, body):
        self.status_code, self._body, self.text = status_code, body, json.dumps(body)

    def json(self):
        return self._body


GROUPS = {'groups': [
    {'group_id': 'office', 'node_ids': ['n-office'], 'subgroups': []},
    {'group_id': 'home', 'node_ids': ['n-home'],
     'subgroups': [{'subgroup_id': 'sub1', 'node_ids': ['n-sub'], 'subgroups': []}]},
]}


def _api_user(responses, calls):
    from esp_morpheus.sdk.user import User

    user = User.__new__(User)
    user.region = 'us-east-1'

    def make_api_request(method, path, data=None, **kwargs):
        calls.append((method, path, data))
        return responses[(method, path)]
    user.make_api_request = make_api_request
    return user


def test_a_node_in_a_subgroup_resolves_to_its_group():
    """The per-node assumed-roles route takes the group id; a subgroup id gets 403."""
    user = _api_user({('GET', '/v1/groups'): _Response(200, GROUPS)}, [])
    assert user.node_group('n-sub') == 'home'
    assert user.node_group('n-office') == 'office'
    assert user.node_group('n-elsewhere') is None


def test_node_service_credentials_post_the_services_to_the_group_route():
    calls = []
    creds = {'access_key': 'a', 'secret_key': 's', 'session_token': 't', 'expiration': 1}
    user = _api_user({('GET', '/v1/groups'): _Response(200, GROUPS),
                      ('POST', '/v1/groups/home/nodes/n-sub/assumed-roles'): _Response(200, creds)}, calls)

    assert user.get_node_service_credentials('n-sub', ['kvs']) == creds
    assert calls[-1] == ('POST', '/v1/groups/home/nodes/n-sub/assumed-roles', json.dumps({'services': ['kvs']}))


def test_a_given_group_skips_the_group_lookup():
    calls = []
    creds = {'access_key': 'a', 'secret_key': 's', 'session_token': 't'}
    user = _api_user({('POST', '/v1/groups/home/nodes/n-home/assumed-roles'): _Response(200, creds)}, calls)

    user.get_node_service_credentials('n-home', ['s3'], group_id='home')
    assert [c[1] for c in calls] == ['/v1/groups/home/nodes/n-home/assumed-roles']


class _StreamUser:
    region = 'us-east-1'
    username = 'someone'

    def __init__(self):
        self.requests = []

    def node_group(self, node_id):
        return 'g-1'

    def get_node_service_credentials(self, node_id, services, group_id=None):
        self.requests.append((node_id, services, group_id))
        return {'access_key': 'a', 'secret_key': 's', 'session_token': 't', 'expiration': 7}


@pytest.fixture
def stream_user(outputs_file, monkeypatch, tmp_path):
    user = _StreamUser()
    monkeypatch.setattr('esp_morpheus.sdk.kvs_cache._path', lambda: tmp_path / 'kvs_cache.json')
    monkeypatch.setenv('MORPHEUS_OUTPUTS', outputs_file)
    monkeypatch.setattr(Session, 'authenticated_user', lambda self, on_failure='raise': user)
    return user


def test_stream_views_the_nodes_channel_with_its_kvs_credentials(run, stream_user, monkeypatch):
    from esp_morpheus.sdk import kvs_viewer

    started = []

    async def fake_start(credentials, channel, **kwargs):
        started.append((credentials, channel, kwargs))
    monkeypatch.setattr(kvs_viewer, 'start_kvs_streaming', fake_start)

    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--duration', '5', '--stats-only')
    assert result.exit_code == 0, result.output
    assert stream_user.requests == [('n-1', ['kvs'], 'g-1')]
    credentials, channel, kwargs = started[0]
    assert channel == 'rmng-v1-n-1'
    assert (credentials.access_key_id, credentials.region, credentials.expiration) == ('a', 'us-east-1', 7)
    assert kwargs == {'save_path': None, 'duration': 5, 'stats_only': True}


@pytest.fixture
def local_stream(monkeypatch):
    """Local streaming with the cloud PoP lookup, mDNS and the viewer faked; records what each was asked."""
    from esp_morpheus.sdk import kvs_viewer, local_ctrl, local_viewer

    calls = types.SimpleNamespace(info=[], local=[], kvs=[], fail=None)

    def fake_info(user, node_id, group_id):
        calls.info.append((node_id, group_id))
        return local_ctrl.LocalControlInfo(pop='p0p', username='wifiprov', sec_type=2)

    async def fake_local(host, port, **kwargs):
        calls.local.append((host, port, kwargs))
        if calls.fail:
            raise local_ctrl.LocalControlError(calls.fail)

    async def fake_kvs(credentials, channel, **kwargs):
        calls.kvs.append(channel)

    monkeypatch.setattr(local_ctrl, 'fetch_local_control_info', fake_info)
    monkeypatch.setattr(local_ctrl, 'mdns_lookup', lambda node_id: ('10.0.0.9', 62080))
    monkeypatch.setattr(local_viewer, 'start_local_streaming', fake_local)
    monkeypatch.setattr(kvs_viewer, 'start_kvs_streaming', fake_kvs)
    return calls


def test_local_stream_uses_the_reported_pop_and_the_mdns_endpoint(run, stream_user, local_stream):
    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--local', '--stats-only')
    assert result.exit_code == 0, result.output
    assert local_stream.info == [('n-1', None)]
    assert local_stream.local == [('10.0.0.9', 62080, {'pop': 'p0p', 'username': 'wifiprov', 'save_path': None,
                                                       'duration': None, 'stats_only': True})]
    assert local_stream.kvs == [] and stream_user.requests == []
    assert 'p0p' not in result.output


def test_local_stream_with_host_and_pop_reads_nothing_from_the_cloud(run, stream_user, local_stream):
    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--local', '--host', '192.0.2.7', '--pop', 'given')
    assert result.exit_code == 0, result.output
    assert local_stream.info == []
    assert local_stream.local[0][:2] == ('192.0.2.7', 8080)
    assert local_stream.local[0][2]['pop'] == 'given'


def test_a_failed_local_stream_fails_with_local_and_falls_back_with_auto(run, stream_user, local_stream):
    local_stream.fail = 'no answer'
    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--local')
    assert result.exit_code != 0
    assert 'no answer' in result.output and local_stream.kvs == []

    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--auto')
    assert result.exit_code == 0, result.output
    assert local_stream.kvs == ['rmng-v1-n-1']


def test_auto_falls_back_when_the_pop_lookup_breaks(run, stream_user, local_stream, monkeypatch):
    from esp_morpheus.sdk import local_ctrl

    def broken_info(user, node_id, group_id):
        raise RuntimeError('mqtt down')
    monkeypatch.setattr(local_ctrl, 'fetch_local_control_info', broken_info)
    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--auto')
    assert result.exit_code == 0, result.output
    assert 'mqtt down' in result.output and local_stream.kvs == ['rmng-v1-n-1']


def test_local_options_without_local_or_auto_are_refused(run, stream_user, local_stream):
    result = run('user', 'someone', 'node', 'camera-stream', 'n-1', '--host', '192.0.2.7')
    assert result.exit_code != 0
    assert '--local or --auto' in result.output
    assert local_stream.local == [] and local_stream.kvs == []


def test_a_failed_cv2_import_leaves_sys_path_unchanged(tmp_path, monkeypatch):
    """The cv2 loader puts cv2/ on sys.path before its native import, which fails without libGL."""
    from esp_morpheus.sdk import kvs_viewer

    package = tmp_path / 'cv2'
    package.mkdir()
    (package / '__init__.py').write_text(
        'import os, sys\nsys.path.insert(1, os.path.dirname(__file__))\nraise ImportError("libGL.so.1")\n')
    monkeypatch.syspath_prepend(str(tmp_path))
    monkeypatch.delitem(sys.modules, 'cv2', raising=False)
    before = list(sys.path)

    with pytest.raises(ImportError):
        kvs_viewer._import_cv2()
    assert sys.path == before


def test_changelog_has_an_entry_for_the_current_version():
    """A version bump without release notes fails here, not on PyPI."""
    import pathlib

    import esp_morpheus
    changelog = (pathlib.Path(__file__).parent.parent / 'CHANGELOG.md').read_text()
    assert f'## {esp_morpheus.__version__}' in changelog


class StatusResponse:
    ok = True

    def __init__(self, ref_id, status, stage=''):
        self._body = {'config_status': {'ref_id': ref_id, 'status': status, 'stage': stage}}

    def json(self):
        return self._body


def test_setup_wait_skips_a_previous_runs_status(monkeypatch):
    from types import SimpleNamespace

    from esp_morpheus.cli.admin import integrations
    polls = iter([StatusResponse('amzn1.ask.skill.old', 'DONE'),
                  StatusResponse('amzn1.ask.skill.new', 'IN_PROGRESS', 'created'),
                  StatusResponse('amzn1.ask.skill.new', 'DONE')])
    session = SimpleNamespace(user=SimpleNamespace(alexa_get_configuration=lambda: next(polls)))
    monkeypatch.setattr(integrations.time, 'sleep', lambda _: None)

    final = integrations._wait_for_setup(session, 'alexa', 'amzn1.ask.skill.new')

    assert final['ref_id'] == 'amzn1.ask.skill.new'
    assert next(polls, None) is None


class _HttpResponse:
    def __init__(self, status_code, body):
        self.status_code, self._body, self.text = status_code, body, json.dumps(body)
        self.ok, self.reason = 200 <= status_code < 300, ''

    def json(self):
        return self._body


AUTO_CONFIGURATION = '/v1/admin/integrations/alexa/auto-configuration'
ALEXA_CONFIGURATION = '/v1/admin/integrations/alexa/configuration'
LWA_CONNECTION = '/v1/admin/integrations/alexa/lwa-connection'


@pytest.fixture
def setup_auto(run, tmp_path, monkeypatch):
    """Run `setup-auto` against a User whose API calls are scripted: post is the POST reply, polls the GET replies in order, and a PUT connects."""
    from esp_morpheus.cli.admin import integrations
    from esp_morpheus.sdk.user import User

    monkeypatch.setattr(integrations.time, 'sleep', lambda _: None)

    def invoke(config, post, polls=()):
        calls, replies = [], iter(polls)
        user = User.__new__(User)

        def make_api_request(method, path, data=None, **kwargs):
            calls.append((method, path, json.loads(data) if data else None))
            if method == 'PUT':
                return _HttpResponse(200, {'status': 'success', 'description': 'Amazon account connected'})
            return post if method == 'POST' else next(replies)
        user.make_api_request = make_api_request
        monkeypatch.setattr(Session, 'user', property(lambda self: user))

        config_file = tmp_path / 'alexa_skills_config.json'
        config_file.write_text(json.dumps(config))
        result = run('admin', 'admin@example.com', 'integrations', 'alexa', 'setup-auto', '--config', str(config_file))
        return result, calls
    return invoke


LWA_CONFIG = {'lwa_client_id': 'amzn1.application-oa2-client.x', 'lwa_client_secret': 's',
              'lwa_refresh_token': 'Atzr|r', 'skill_name': 'ESP RainMaker'}


def _status(ref_id, status, **extra):
    return _HttpResponse(200, {'config_status': {'ref_id': ref_id, 'status': status, **extra}})


def test_setup_auto_fails_on_a_rejected_post_without_polling(setup_auto):
    result, calls = setup_auto(LWA_CONFIG, _HttpResponse(400, {'status': 'failure', 'description': 'SMAPI rejected the skill'}))
    assert result.exit_code != 0, result.output
    assert 'SMAPI rejected the skill' in result.output
    assert [c[0] for c in calls] == ['PUT', 'POST']


def test_setup_auto_fails_when_the_run_fails(setup_auto):
    post = _HttpResponse(200, {'skill_id': 'amzn1.ask.skill.new', 'status': 'IN_PROGRESS'})
    failed = _status('amzn1.ask.skill.new', 'FAILED', stage='manifest build', error='Endpoint is not invokable')
    result, _ = setup_auto(LWA_CONFIG, post, [failed])
    assert result.exit_code != 0, result.output
    assert 'Endpoint is not invokable' in result.output


def test_setup_auto_sends_the_config_and_finishes_on_done(setup_auto):
    config = {**LWA_CONFIG, 'manufacturer_name': 'Acme'}
    post = _HttpResponse(200, {'skill_id': 'amzn1.ask.skill.live', 'status': 'IN_PROGRESS'})
    polls = [_status('amzn1.ask.skill.live', 'IN_PROGRESS', stage='manifest build'), _status('amzn1.ask.skill.live', 'DONE')]
    result, calls = setup_auto(config, post, polls)

    assert result.exit_code == 0, result.output
    assert 'manifest build' in result.output
    assert calls[:2] == [
        ('PUT', LWA_CONNECTION, {'lwa_client_id': 'amzn1.application-oa2-client.x', 'lwa_client_secret': 's', 'lwa_refresh_token': 'Atzr|r'}),
        ('POST', AUTO_CONFIGURATION, {'skill_name': 'ESP RainMaker', 'manufacturer_name': 'Acme'}),
    ]
    assert all(c[:2] == ('GET', ALEXA_CONFIGURATION) for c in calls[2:])


def test_setup_auto_without_lwa_credentials_uses_the_connected_account(setup_auto):
    post = _HttpResponse(200, {'skill_id': 'amzn1.ask.skill.live', 'status': 'IN_PROGRESS'})
    result, calls = setup_auto({'skill_name': 'ESP RainMaker'}, post, [_status('amzn1.ask.skill.live', 'DONE')])

    assert result.exit_code == 0, result.output
    assert calls[0] == ('POST', AUTO_CONFIGURATION, {'skill_name': 'ESP RainMaker'})


def test_setup_auto_without_a_refresh_token_gets_one_from_consent(setup_auto, monkeypatch):
    from esp_morpheus.cli.admin import integrations

    consents = []
    monkeypatch.setattr(integrations.alexa_smapi, 'get_refresh_token',
                        lambda client_id, secret, port: consents.append((client_id, port)) or 'Atzr|consented')
    config = {k: v for k, v in LWA_CONFIG.items() if k != 'lwa_refresh_token'}
    post = _HttpResponse(200, {'skill_id': 'amzn1.ask.skill.live', 'status': 'IN_PROGRESS'})
    result, calls = setup_auto(config, post, [_status('amzn1.ask.skill.live', 'DONE')])

    assert result.exit_code == 0, result.output
    assert consents == [('amzn1.application-oa2-client.x', 9090)]
    assert calls[0][:2] == ('PUT', LWA_CONNECTION)
    assert calls[0][2]['lwa_refresh_token'] == 'Atzr|consented'


def test_setup_auto_rejects_partial_lwa_credentials_without_calling_the_api(setup_auto):
    result, calls = setup_auto({'skill_name': 'ESP RainMaker', 'lwa_client_id': 'amzn1.application-oa2-client.x'},
                               _HttpResponse(200, {}))

    assert result.exit_code != 0, result.output
    assert 'lwa_client_secret' in result.output
    assert not calls


def test_setup_auto_still_reads_the_old_smapi_keys(setup_auto):
    old = {k.replace('lwa_', 'smapi_'): v for k, v in LWA_CONFIG.items()}
    post = _HttpResponse(200, {'skill_id': 'amzn1.ask.skill.live', 'status': 'IN_PROGRESS'})
    result, calls = setup_auto(old, post, [_status('amzn1.ask.skill.live', 'DONE')])

    assert result.exit_code == 0, result.output
    assert calls[0] == ('PUT', LWA_CONNECTION, {'lwa_client_id': 'amzn1.application-oa2-client.x', 'lwa_client_secret': 's', 'lwa_refresh_token': 'Atzr|r'})


# --- the ESP User API token -------------------------------------------------

class _Narrowed:
    status_code = 200
    text = ''

    def json(self):
        return {'access_token': 'fresh', 'refresh_token': 'rt-2'}


def _user_holding_user_api_token(expires_in):
    """A signed-in User whose narrowed ESP User API token expires expires_in seconds from now, with the refreshes it sends recorded."""
    import time

    import jwt
    from esp_morpheus.sdk.user import User

    user = User('u', 'p', 'us-east-1', 'pool', 'https://neo.example.com', 'https://user.example.com', 'iot.example.com',
                user_api_resource='https://user.example.com')
    user.refresh_token = 'rt-1'
    user.user_api_access_token = jwt.encode({'exp': int(time.time()) + expires_in}, 'k' * 32, algorithm='HS256')
    sent = []

    class Session:
        def post(self, url, json):
            sent.append((url, json))
            return _Narrowed()

    user._session = Session()
    return user, sent


def test_an_expired_user_api_token_is_narrowed_again():
    """A run longer than one access-token lifetime keeps reaching the ESP User API instead of getting 401."""
    user, sent = _user_holding_user_api_token(-1)
    assert user.user_api_token() == 'fresh'
    assert sent == [('https://user.example.com/v1/user/auth/token/refresh', {'refresh_token': 'rt-1', 'resource': 'https://user.example.com'})]
    assert user.refresh_token == 'rt-2'


def test_a_live_user_api_token_is_reused():
    user, sent = _user_holding_user_api_token(600)
    cached = user.user_api_access_token
    assert user.user_api_token() == cached
    assert sent == []


# --- voice-assistant account linking -------------------------------------------

@pytest.mark.parametrize('printer, client_id, secret_param', [
    ('print_alexa_instructions', 'rainmaker-neo-alexa-client', '/rmng/alexa/esp-user-client-secret'),
    ('print_gva_instructions', 'rainmaker-neo-gva-client', '/rmng/gva/esp-user-client-secret'),
    ('print_smartthings_instructions', 'rainmaker-neo-smartthings-client', '/rmng/smartthings/esp-user-client-secret'),
])
def test_each_assistant_guide_names_its_own_client(capsys, printer, client_id, secret_param):
    from esp_morpheus.cli import guide
    settings = types.SimpleNamespace(raw={}, source='rmng-outputs.json', alexa_region_arns={},
                                     default_alexa_arn=None, st_region_arns={}, gva_fulfillment_url=None)
    getattr(guide, printer)(settings)
    printed = capsys.readouterr().out
    assert f'Client Id: {client_id}' in printed or f'Client ID: {client_id}' in printed
    assert secret_param in printed


# --- admin clients ------------------------------------------------------------

class ClientsAdmin:
    """An admin whose /v1/admin/clients calls land in a dict, answered as the API answers them."""

    username = 'boss@example.com'
    token = 'a-token'

    def __init__(self, *rows):
        self.rows = {row['client_id']: dict(row) for row in rows}
        self.sent = []

    def list_oauth_clients(self, get_secret=False):
        self.sent.append(('list', get_secret))
        return FakeResponse(200, {'clients': list(self.rows.values())})

    def create_oauth_client(self, client):
        self.sent.append(('create', client))
        return FakeResponse(201, {'client_id': client['client_id'], 'client_type': client['client_type']})

    def put_oauth_client(self, client_id, body):
        self.sent.append(('put', client_id, body))
        return FakeResponse(200, {'client_id': client_id, **body})

    def delete_oauth_client(self, client_id):
        self.sent.append(('delete', client_id))
        return FakeResponse(200, {'status': 'success'})


SEEDED_CLIENT = {
    'client_id': 'secvuln-web', 'client_name': 'SecVuln', 'client_type': 'public', 'application_type': 'web',
    'token_endpoint_auth_method': 'none', 'response_types': ['code'],
    'redirect_uris': ['http://localhost:5173/callback'], 'grant_types': ['authorization_code'],
    'scopes': ['openid'], 'require_pkce': True, 'first_party': True,
    'logo_uri': 'data:image/png;base64,iVBORw0KGgo=', 'allow_sign_up': False,
    'created_at': 1, 'updated_at': 2,
}


@pytest.fixture
def clients_cli(outputs_file, tmp_path, monkeypatch):
    """`admin clients <args>` signed in as an admin whose API is ClientsAdmin."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    admin_user = ClientsAdmin(SEEDED_CLIENT)
    monkeypatch.setattr(Session, 'authenticated_user', lambda self, on_failure='raise': admin_user)
    runner = CliRunner()

    def invoke(*args):
        return runner.invoke(cli, ['--client-outputs', outputs_file, 'admin', 'boss@example.com',
                                   'clients', *args])

    invoke.admin = admin_user
    return invoke


def test_clients_update_keeps_every_field_it_was_not_given(clients_cli):
    """PUT replaces the whole client, so a field left off the body is wiped: first_party would
    silently vanish on an unrelated edit."""
    result = clients_cli('update', 'secvuln-web', '--redirect-uri', 'https://secvuln.example.com/cb')
    assert result.exit_code == 0, result.output
    _, client_id, body = clients_cli.admin.sent[-1]
    assert client_id == 'secvuln-web'
    assert body == {
        'client_name': 'SecVuln', 'application_type': 'web', 'redirect_uris': ['https://secvuln.example.com/cb'],
        'grant_types': ['authorization_code'], 'scopes': ['openid'], 'require_pkce': True,
        'first_party': True, 'logo_uri': 'data:image/png;base64,iVBORw0KGgo=', 'allow_sign_up': False,
    }


def test_clients_update_never_sends_what_the_api_refuses(clients_cli):
    """client_id and client_type in a PUT body are a 400, and the rest are response-only."""
    clients_cli('update', 'secvuln-web', '--name', 'SecVuln Web')
    body = clients_cli.admin.sent[-1][2]
    for key in ('client_id', 'client_type', 'token_endpoint_auth_method', 'response_types',
                'client_secret', 'created_at', 'updated_at'):
        assert key not in body
    assert body['client_name'] == 'SecVuln Web'


def test_clients_update_can_clear_first_party(clients_cli):
    assert clients_cli('update', 'secvuln-web', '--third-party').exit_code == 0
    assert clients_cli.admin.sent[-1][2]['first_party'] is False


def test_clients_update_clear_empties_the_named_lists_and_keeps_the_rest(clients_cli):
    result = clients_cli('update', 'secvuln-web', '--clear', 'redirect-uri', '--clear', 'post-logout-redirect-uri',
                         '--clear', 'grant', '--clear', 'scope', '--clear', 'resource', '--clear', 'provider')
    assert result.exit_code == 0, result.output
    body = clients_cli.admin.sent[-1][2]
    for field in ('redirect_uris', 'post_logout_redirect_uris', 'grant_types', 'scopes', 'allowed_resources',
                  'allowed_providers'):
        assert body[field] == []
    assert body['client_name'] == 'SecVuln' and body['first_party'] is True and body['require_pkce'] is True


def test_clients_update_clear_default_resource_drops_it_from_the_body(clients_cli):
    clients_cli.admin.rows['secvuln-web'].update(allowed_resources=['https://api.example.com'],
                                                 default_resource='https://api.example.com')
    assert clients_cli('update', 'secvuln-web', '--clear', 'default-resource').exit_code == 0
    body = clients_cli.admin.sent[-1][2]
    assert 'default_resource' not in body and body['allowed_resources'] == ['https://api.example.com']


def test_clients_update_clear_logo_drops_it_from_the_body(clients_cli):
    assert clients_cli('update', 'secvuln-web', '--clear', 'logo').exit_code == 0
    body = clients_cli.admin.sent[-1][2]
    assert 'logo_uri' not in body and body['allow_sign_up'] is False


def test_clients_create_sends_the_application_type_logo_and_sign_up(clients_cli, tmp_path):
    logo = tmp_path / 'logo.png'
    logo.write_bytes(PNG_HEADER + b'rest')
    result = clients_cli('create', 'home', '--type', 'public', '--name', 'Home', '--application-type', 'native',
                         '--logo', str(logo), '--no-sign-up')
    assert result.exit_code == 0, result.output
    body = clients_cli.admin.sent[-1][1]
    assert body['application_type'] == 'native' and body['allow_sign_up'] is False
    assert body['logo_uri'] == f"data:image/png;base64,{base64.b64encode(PNG_HEADER + b'rest').decode()}"


@pytest.mark.parametrize('flags', [
    ('--application-type', 'desktop'),
    ('--logo', '/no/such/logo.png'),
])
def test_clients_update_refuses_a_bad_value_before_any_call(clients_cli, flags):
    assert clients_cli('update', 'secvuln-web', *flags).exit_code == output.EXIT_USAGE
    assert clients_cli.admin.sent == []


def test_clients_update_refuses_an_svg_logo_before_any_call(clients_cli, tmp_path):
    svg = tmp_path / 'logo.svg'
    svg.write_text('<svg/>')
    assert clients_cli('update', 'secvuln-web', '--logo', str(svg)).exit_code == output.EXIT_USAGE
    assert clients_cli.admin.sent == []


def test_clients_update_refuses_to_set_and_clear_one_field_before_any_call(clients_cli):
    result = clients_cli('update', 'secvuln-web', '--scope', 'email', '--clear', 'scope')
    assert result.exit_code == output.EXIT_USAGE
    assert clients_cli.admin.sent == []


def test_clients_update_clear_never_offers_the_name_or_an_unknown_field(clients_cli):
    for field in ('name', 'client-name', 'nothing'):
        assert clients_cli('update', 'secvuln-web', '--clear', field).exit_code == output.EXIT_USAGE
    assert clients_cli.admin.sent == []


def test_clients_update_help_points_at_apply_for_a_whole_client(clients_cli):
    assert 'clients apply' in ' '.join(clients_cli('update', '--help').output.split())


def test_clients_update_of_an_unknown_client_fails_before_writing(clients_cli):
    result = clients_cli('update', 'nobody', '--name', 'x')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'nobody' in result.output
    assert not [call for call in clients_cli.admin.sent if call[0] == 'put']


def test_clients_create_sends_the_flags(clients_cli):
    result = clients_cli('create', 'esp-test-1-web', '--name', 'ESP Test 1', '--type', 'public',
                         '--redirect-uri', 'http://localhost:5183/callback', '--grant',
                         'authorization_code', '--grant', 'refresh_token', '--scope', 'openid',
                         '--scope', 'email', '--first-party')
    assert result.exit_code == 0, result.output
    assert clients_cli.admin.sent[-1] == ('create', {
        'client_id': 'esp-test-1-web', 'client_name': 'ESP Test 1', 'client_type': 'public',
        'redirect_uris': ['http://localhost:5183/callback'],
        'grant_types': ['authorization_code', 'refresh_token'], 'scopes': ['openid', 'email'],
        'first_party': True,
    })


def test_clients_require_pkce_is_set_and_cleared_by_flag(clients_cli):
    assert clients_cli('create', 'svc', '--type', 'confidential', '--name', 'Svc',
                       '--require-pkce').exit_code == 0
    assert clients_cli.admin.sent[-1][1]['require_pkce'] is True
    assert clients_cli('update', 'secvuln-web', '--no-require-pkce').exit_code == 0
    assert clients_cli.admin.sent[-1][2]['require_pkce'] is False


def test_clients_default_resource_is_sent_by_flag_and_by_file(clients_cli, tmp_path):
    assert clients_cli('update', 'secvuln-web', '--default-resource', 'https://api.example.com').exit_code == 0
    assert clients_cli.admin.sent[-1][2]['default_resource'] == 'https://api.example.com'
    entry = {**AGENTS_CLIENT, 'allowed_resources': ['https://api.example.com'], 'default_resource': 'https://api.example.com'}
    assert clients_cli('apply', _client_file(tmp_path, entry)).exit_code == 0
    assert clients_cli.admin.sent[-1] == ('create', entry)


def _client_file(tmp_path, payload):
    path = tmp_path / 'clients.json'
    path.write_text(json.dumps(payload))
    return str(path)


AGENTS_CLIENT = {
    'client_id': 'agents-user', 'client_name': 'ESP Agents', 'client_type': 'public',
    'redirect_uris': ['http://localhost:5175/try/'], 'grant_types': ['authorization_code', 'refresh_token'],
    'scopes': ['openid', 'email'], 'first_party': True,
}


def test_clients_apply_creates_a_new_client_and_replaces_a_registered_one(clients_cli, tmp_path):
    renamed = {'client_id': 'secvuln-web', 'client_type': 'public', 'client_name': 'SecVuln Web',
               'redirect_uris': ['https://secvuln.example.com/cb'], 'scopes': ['openid']}
    result = clients_cli('apply', _client_file(tmp_path, {'clients': [AGENTS_CLIENT, renamed]}))
    assert result.exit_code == 0, result.output
    writes = [call for call in clients_cli.admin.sent if call[0] != 'list']
    assert writes == [
        ('create', AGENTS_CLIENT),
        ('put', 'secvuln-web', {'client_name': 'SecVuln Web',
                                'redirect_uris': ['https://secvuln.example.com/cb'], 'scopes': ['openid']}),
    ]


def test_clients_apply_registers_the_shipped_example_as_written(clients_cli):
    """The example file is what an operator copies, so it must apply exactly, with nothing the API refuses."""
    import esp_morpheus
    example = Path(esp_morpheus.__file__).parent / 'data' / 'examples' / 'oauth_clients.example.json'
    result = clients_cli('apply', str(example))
    assert result.exit_code == 0, result.output
    writes = [call for call in clients_cli.admin.sent if call[0] != 'list']
    assert writes == [('create', client) for client in json.loads(example.read_text())['clients']]


def test_clients_apply_takes_a_single_client(clients_cli, tmp_path):
    assert clients_cli('apply', _client_file(tmp_path, AGENTS_CLIENT)).exit_code == 0
    assert clients_cli.admin.sent[-1] == ('create', AGENTS_CLIENT)


@pytest.mark.parametrize('entry, named', [
    ({**AGENTS_CLIENT, 'logo': 'agents.png'}, 'logo'),
    ({k: v for k, v in AGENTS_CLIENT.items() if k != 'client_type'}, 'client_type'),
    ({k: v for k, v in AGENTS_CLIENT.items() if k != 'client_id'}, 'client_id'),
    ({**AGENTS_CLIENT, 'client_id': 'secvuln-web', 'client_type': 'confidential'}, 'client_type'),
])
def test_clients_apply_refuses_a_file_it_cannot_apply_whole_before_writing(clients_cli, tmp_path, entry, named):
    """The API drops a field it does not know and cannot change a client's type, so either would be silently lost."""
    result = clients_cli('apply', _client_file(tmp_path, {'clients': [AGENTS_CLIENT, entry]}))
    assert result.exit_code == output.EXIT_FAILURE
    assert named in result.output
    assert not [call for call in clients_cli.admin.sent if call[0] != 'list']


def test_clients_show_names_a_client_that_does_not_exist(clients_cli):
    result = clients_cli('show', 'nobody')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'nobody' in result.output


def test_clients_secrets_are_fetched_only_when_asked(clients_cli):
    assert clients_cli('list').exit_code == 0
    assert clients_cli('show', 'secvuln-web', '--secrets').exit_code == 0
    assert [call for call in clients_cli.admin.sent if call[0] == 'list'] == [
        ('list', False), ('list', True)]


def test_clients_delete(clients_cli):
    assert clients_cli('delete', 'secvuln-web').exit_code == 0
    assert clients_cli.admin.sent[-1] == ('delete', 'secvuln-web')


# --- admin claiming overrides ------------------------------------------------

class QuotaAdmin:
    """An admin whose /v1/admin/claiming/quota-overrides calls are recorded and answered from pages."""

    username = 'boss@example.com'
    token = 'a-token'

    def __init__(self, *pages):
        self.pages = list(pages)
        self.sent = []

    def claim_admin_list_quota_overrides(self, page_size=None, start_key=None):
        self.sent.append(('list', start_key))
        return FakeResponse(200, self.pages.pop(0))

    def claim_admin_create_quota_override(self, max_nodes, user_id=None, user_name=None):
        self.sent.append(('create', max_nodes, user_id, user_name))
        return FakeResponse(201, {'user_id': user_id or 'u-resolved'})


@pytest.fixture
def overrides_cli(outputs_file, tmp_path, monkeypatch):
    """`admin claiming overrides <args>` signed in as an admin whose API is a QuotaAdmin; set `.admin` first."""
    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    monkeypatch.setattr(Session, 'authenticated_user', lambda self, on_failure='raise': invoke.admin)
    runner = CliRunner()

    def invoke(*args):
        return runner.invoke(cli, ['--json', '--client-outputs', outputs_file, 'admin', 'boss@example.com',
                                   'claiming', 'quota-overrides', *args])

    invoke.admin = QuotaAdmin()
    return invoke


def test_overrides_list_follows_next_key_to_the_last_page(overrides_cli):
    overrides_cli.admin = QuotaAdmin(
        {'overrides': [{'user_id': 'u1', 'user_name': 'a@example.com', 'max_nodes': 0, 'updated_at': 1}],
         'next_key': 'k1'},
        {'overrides': [{'user_id': 'u2', 'user_name': '', 'max_nodes': 5, 'updated_at': 2}]})
    result = overrides_cli('list')
    assert result.exit_code == 0, result.output
    assert overrides_cli.admin.sent == [('list', None), ('list', 'k1')]
    assert json.loads(result.output) == [
        {'user_id': 'u1', 'user_name': 'a@example.com', 'max_nodes': 0, 'updated_at': 1},
        {'user_id': 'u2', 'user_name': '-', 'max_nodes': 5, 'updated_at': 2},
    ]


def test_overrides_create_names_the_user_by_sign_in_name(overrides_cli):
    result = overrides_cli('create', '0', '--user-name', 'a@example.com')
    assert result.exit_code == 0, result.output
    assert overrides_cli.admin.sent == [('create', 0, None, 'a@example.com')]


@pytest.mark.parametrize('args', [['3'], ['3', '--user-id', 'u1', '--user-name', 'a@example.com'], ['-1', '--user-id', 'u1']])
def test_overrides_create_needs_one_user_and_a_non_negative_quota(overrides_cli, args):
    result = overrides_cli('create', *args)
    assert result.exit_code == 2, result.output
    assert overrides_cli.admin.sent == []


@pytest.fixture
def recorded_admin(monkeypatch):
    """An SDK User whose make_api_request records (method, path, kwargs) instead of calling the API."""
    from esp_morpheus.sdk.user import User

    admin_user = User('boss@example.com', 'pw', 'us-east-1', 'pool', 'https://api.example.com',
                      'https://user.example.com', 'iot.example.com', is_admin=True)
    admin_user.sent = []
    monkeypatch.setattr(admin_user, 'make_api_request',
                        lambda method, path, **kwargs: admin_user.sent.append((method, path, kwargs)))
    return admin_user


@pytest.mark.parametrize('kwargs, params', [
    ({}, None),
    ({'page_size': 10, 'start_key': 'k1'}, {'page_size': 10, 'start_key': 'k1'}),
])
def test_sdk_list_quota_overrides_sends_only_the_paging_it_was_given(recorded_admin, kwargs, params):
    recorded_admin.claim_admin_list_quota_overrides(**kwargs)
    assert recorded_admin.sent == [('GET', '/v1/admin/claiming/quota-overrides', {'params': params})]


@pytest.mark.parametrize('kwargs, body', [
    ({'user_id': 'u1'}, {'max_nodes': 0, 'user_id': 'u1'}),
    ({'user_name': 'a@example.com'}, {'max_nodes': 0, 'user_name': 'a@example.com'}),
])
def test_sdk_create_quota_override_sends_a_zero_quota_and_only_the_user_field_given(recorded_admin, kwargs, body):
    recorded_admin.claim_admin_create_quota_override(0, **kwargs)
    [(method, path, sent)] = recorded_admin.sent
    assert (method, path, json.loads(sent['data'])) == ('POST', '/v1/admin/claiming/quota-overrides', body)


# --- admin providers ----------------------------------------------------------

def _conditional_failure(operation):
    return ClientError({'Error': {'Code': 'ConditionalCheckFailedException', 'Message': 'no'}},
                       operation)


class ProvidersTable:
    """espuser-identity-providers, holding rows by provider_name and honouring the two conditions
    the commands use."""

    def __init__(self, *rows):
        self.rows = {row['provider_name']: dict(row) for row in rows}
        self.calls = []
        self.reads = []

    def scan(self, **kwargs):
        self.reads.append('scan')
        return {'Items': list(self.rows.values())}

    def get_item(self, Key, ConsistentRead=False):
        self.reads.append(('get_item', ConsistentRead))
        row = self.rows.get(Key['provider_name'])
        return {'Item': dict(row)} if row else {}

    def put_item(self, Item, ConditionExpression):
        self.calls.append(('put', Item, ConditionExpression))
        if Item['provider_name'] in self.rows:
            raise _conditional_failure('PutItem')
        self.rows[Item['provider_name']] = dict(Item)

    def update_item(self, Key, UpdateExpression, ExpressionAttributeNames,
                    ExpressionAttributeValues, ConditionExpression):
        self.calls.append(('update', Key, UpdateExpression, ExpressionAttributeNames,
                           ExpressionAttributeValues, ConditionExpression))
        row = self.rows.get(Key['provider_name'])
        if row is None:
            raise _conditional_failure('UpdateItem')
        for name, value in ExpressionAttributeValues.items():
            row[ExpressionAttributeNames[name.replace(':', '#')]] = value
        for name in UpdateExpression.partition(' REMOVE ')[2].split(', '):
            if name:
                row.pop(ExpressionAttributeNames[name], None)

    def delete_item(self, Key, ConditionExpression):
        self.calls.append(('delete', Key, ConditionExpression))
        if self.rows.pop(Key['provider_name'], None) is None:
            raise _conditional_failure('DeleteItem')


COGNITO_ROW = {'provider_name': 'cognito', 'type': 'oidc', 'enabled': True,
               'client_secret': 'broker-secret'}


@pytest.fixture
def providers_cli(outputs_file, tmp_path, monkeypatch):
    """`admin providers <args>` against a fake registry table, with the account check passed."""
    from esp_morpheus.cli.admin import providers

    monkeypatch.setenv('MORPHEUS_CONFIG_DIR', str(tmp_path))
    monkeypatch.setattr('esp_morpheus.cli.context.verify_aws_identity', lambda settings: None)
    table = ProvidersTable(COGNITO_ROW)
    tables = []

    class Resource:
        def Table(self, name):
            tables.append(name)
            return table

    monkeypatch.setattr(providers.boto3, 'resource', lambda service, **kwargs: Resource())
    runner = CliRunner()

    def invoke(*args):
        return runner.invoke(cli, ['--client-outputs', outputs_file, 'admin', 'providers', *args])

    invoke.table = table
    invoke.tables = tables
    return invoke


def test_providers_add_writes_an_oidc_row_without_replacing_one(providers_cli, tmp_path):
    secret = tmp_path / 'secret'
    secret.write_text('s3cret\n')
    result = providers_cli('add', 'google', '--issuer', 'https://accounts.google.com',
                           '--client-id', 'abc', '--client-secret-file', str(secret),
                           '--display-name', 'Google')
    assert result.exit_code == 0, result.output
    assert providers_cli.tables == ['espuser-identity-providers']
    _, item, condition = providers_cli.table.calls[-1]
    assert condition == 'attribute_not_exists(provider_name)'
    created = item.pop('created_at')
    assert item == {'provider_name': 'google', 'type': 'oidc', 'enabled': True,
                    'issuer': 'https://accounts.google.com', 'client_id': 'abc',
                    'client_secret': 's3cret', 'scopes': 'openid email profile',
                    'display_name': 'Google', 'updated_at': created}


def test_providers_add_writes_an_otp_row_as_the_add_on_seeds_it(providers_cli):
    result = providers_cli('add', 'otp2', '--type', 'otp', '--display-name', 'Email code')
    assert result.exit_code == 0, result.output
    _, item, condition = providers_cli.table.calls[-1]
    assert condition == 'attribute_not_exists(provider_name)'
    created = item.pop('created_at')
    assert item == {'provider_name': 'otp2', 'type': 'otp', 'enabled': True, 'authorize_url': '/oauth2/login',
                    'display_name': 'Email code', 'updated_at': created}


def test_providers_add_writes_a_disabled_otp_row_with_no_label(providers_cli):
    assert providers_cli('add', 'otp2', '--type', 'otp', '--disabled').exit_code == 0
    _, item, _ = providers_cli.table.calls[-1]
    assert item['enabled'] is False and 'display_name' not in item and 'scopes' not in item


@pytest.mark.parametrize('flags', [
    ('--issuer', 'https://idp.example.com'),
    ('--client-id', 'abc'),
    ('--scope', 'openid'),
    ('--authorize-url', 'https://idp.example.com/authorize'),
    ('--token-endpoint-auth', 'client_secret_post'),
    ('--session-max-ttl', '600'),
    ('--cognito-domain', 'https://auth.example.com'),
    ('--password-verifier', 'cognito'),
])
def test_providers_add_otp_refuses_what_an_otp_row_ignores_before_any_call(providers_cli, flags):
    result = providers_cli('add', 'otp2', '--type', 'otp', *flags)
    assert result.exit_code == output.EXIT_USAGE, result.output
    assert flags[0] in result.output
    _assert_untouched(providers_cli)


def test_providers_add_otp_refuses_a_logo_before_any_call(providers_cli, tmp_path):
    logo = tmp_path / 'logo.png'
    logo.write_bytes(PNG_HEADER + b'rest')
    result = providers_cli('add', 'otp2', '--type', 'otp', '--logo', str(logo))
    assert result.exit_code == output.EXIT_USAGE, result.output
    assert '--logo' in result.output
    _assert_untouched(providers_cli)


@pytest.mark.parametrize('flags', [
    ('--client-id', 'abc'),
    ('--issuer', 'https://idp.example.com'),
    (),
])
def test_providers_add_oidc_needs_an_issuer_and_a_client_id_before_any_call(providers_cli, flags):
    result = providers_cli('add', 'pool', *flags)
    assert result.exit_code == output.EXIT_USAGE, result.output
    _assert_untouched(providers_cli)


def test_providers_add_writes_the_password_verifier_on_an_oidc_row(providers_cli):
    assert _added_item(providers_cli, '--password-verifier', 'cognito')['password_verifier'] == 'cognito'


def test_providers_add_refuses_an_unknown_password_verifier_before_any_call(providers_cli):
    result = providers_cli(*ADD_REQUIRED, '--password-verifier', 'ldap')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_writes_the_password_verifier(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'enabled': True, 'client_id': 'abc'}
    result = providers_cli('update', 'pool', '--password-verifier', 'cognito')
    assert result.exit_code == 0, result.output
    assert providers_cli.table.rows['pool']['password_verifier'] == 'cognito'


def test_providers_update_clears_the_password_verifier(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'enabled': True,
                                        'password_verifier': 'cognito'}
    result = providers_cli('update', 'pool', '--clear', 'password-verifier')
    assert result.exit_code == 0, result.output
    assert 'password_verifier' not in providers_cli.table.rows['pool']


def test_providers_update_refuses_a_password_verifier_with_the_otp_type_before_any_call(providers_cli):
    result = providers_cli('update', 'pool', '--type', 'otp', '--password-verifier', 'cognito')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_refuses_a_password_verifier_on_an_otp_row(providers_cli):
    providers_cli.table.rows['otp'] = {'provider_name': 'otp', 'type': 'otp', 'enabled': True,
                                       'authorize_url': '/oauth2/login'}
    result = providers_cli('update', 'otp', '--password-verifier', 'cognito')
    assert result.exit_code == output.EXIT_USAGE, result.output
    assert 'password_verifier' not in providers_cli.table.rows['otp']
    assert not [call for call in providers_cli.table.calls if call[0] == 'update']


def test_providers_update_refuses_the_otp_type_on_a_row_with_a_password_verifier(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'enabled': True,
                                        'password_verifier': 'cognito'}
    result = providers_cli('update', 'pool', '--type', 'otp')
    assert result.exit_code == output.EXIT_USAGE, result.output
    assert providers_cli.table.rows['pool']['type'] == 'oidc'


def test_providers_add_rejects_an_unknown_type(providers_cli):
    result = providers_cli('add', 'pool', '--issuer', 'https://idp.example.com',
                           '--client-id', 'abc', '--type', 'cognito')
    assert result.exit_code == output.EXIT_USAGE
    assert not providers_cli.table.calls


def test_providers_update_sets_the_type(providers_cli):
    providers_cli.table.rows['google'] = {'provider_name': 'google', 'type': 'oidc', 'enabled': True}
    result = providers_cli('update', 'google', '--type', 'otp')
    assert result.exit_code == 0, result.output
    assert providers_cli.table.rows['google']['type'] == 'otp'


def test_providers_update_refuses_the_cognito_type(providers_cli):
    result = providers_cli('update', 'google', '--type', 'cognito')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_of_an_otp_row_changes_its_label_and_switch(providers_cli):
    providers_cli.table.rows['otp'] = {'provider_name': 'otp', 'type': 'otp', 'enabled': True,
                                       'authorize_url': '/oauth2/login'}
    result = providers_cli('update', 'otp', '--display-name', 'Email code', '--disable')
    assert result.exit_code == 0, result.output
    row = providers_cli.table.rows['otp']
    assert row['display_name'] == 'Email code' and row['enabled'] is False
    assert row['authorize_url'] == '/oauth2/login'


def test_providers_list_shows_the_type_and_no_password_grant(providers_cli):
    result = providers_cli('list')
    assert result.exit_code == 0, result.output
    header = result.output.splitlines()[0].split()
    assert header == ['provider_name', 'display_name', 'type', 'password_verifier', 'enabled']


def test_providers_add_of_an_existing_name_fails(providers_cli):
    result = providers_cli('add', 'cognito', '--issuer', 'https://idp.example.com',
                           '--client-id', 'abc')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'update' in result.output


def test_providers_update_writes_only_what_it_was_given(providers_cli):
    """A put would wipe the connection fields of a row it only meant to relabel."""
    providers_cli.table.rows['google'] = {'provider_name': 'google', 'enabled': True}
    result = providers_cli('update', 'google', '--display-name', 'Google', '--disable')
    assert result.exit_code == 0, result.output
    _, key, expression, names, values, condition = providers_cli.table.calls[-1]
    assert key == {'provider_name': 'google'}
    assert condition == 'attribute_exists(provider_name)'
    assert set(names.values()) == {'display_name', 'enabled', 'updated_at'}
    assert expression.startswith('SET ')
    assert values[':display_name'] == 'Google' and values[':enabled'] is False


def test_providers_update_needs_something_to_change(providers_cli):
    assert providers_cli('update', 'cognito').exit_code == output.EXIT_USAGE


def test_providers_update_of_an_unknown_row_fails(providers_cli):
    result = providers_cli('update', 'nobody', '--enable')
    assert result.exit_code == output.EXIT_FAILURE
    assert 'nobody' in result.output


def test_providers_relabelling_cognito_warns_that_the_deploy_reseeds_it(providers_cli):
    """The deploy rewrites the cognito row and keeps only enabled, so the edit will not last."""
    result = providers_cli('update', 'cognito', '--display-name', 'RainMaker')
    assert result.exit_code == 0
    assert 'redeploy' in result.output
    assert 'redeploy' not in providers_cli('update', 'cognito', '--disable').output


def test_providers_disabling_the_last_enabled_one_warns(providers_cli):
    """With nothing enabled, the sign-in page has no way in."""
    assert 'no way to sign in' in providers_cli('update', 'cognito', '--disable').output


def test_providers_delete_refuses_the_seeded_rows(providers_cli):
    for name in ('cognito', 'otp'):
        assert providers_cli('delete', name).exit_code == output.EXIT_FAILURE
    assert not providers_cli.table.calls


def test_providers_show_masks_the_secret_unless_asked(providers_cli):
    assert 'broker-secret' not in providers_cli('show', 'cognito').output
    assert 'broker-secret' in providers_cli('show', 'cognito', '--secrets').output


# Every optional field of a row, as the commands write it.
ENDPOINT_FLAGS = ('--authorize-url', 'https://idp.example.com/authorize', '--token-url', 'https://idp.example.com/token',
                  '--userinfo-url', 'https://idp.example.com/userinfo', '--jwks-url', 'https://idp.example.com/jwks')
ENDPOINT_ROW = {'authorize_url': 'https://idp.example.com/authorize', 'token_url': 'https://idp.example.com/token',
                'userinfo_url': 'https://idp.example.com/userinfo', 'jwks_url': 'https://idp.example.com/jwks'}


def _assert_untouched(providers_cli):
    """The command refused before it opened the registry table: no read, no write."""
    assert not providers_cli.tables and not providers_cli.table.reads and not providers_cli.table.calls


ADD_REQUIRED = ('add', 'pool', '--issuer', 'https://idp.example.com', '--client-id', 'abc')


def _added_item(providers_cli, *extra):
    result = providers_cli(*ADD_REQUIRED, *extra)
    assert result.exit_code == 0, result.output
    return providers_cli.table.calls[-1][1]


def test_providers_add_writes_the_endpoint_urls(providers_cli):
    item = _added_item(providers_cli, *ENDPOINT_FLAGS)
    assert {key: item[key] for key in ENDPOINT_ROW} == ENDPOINT_ROW


def test_providers_add_leaves_unset_optional_fields_off_the_row(providers_cli):
    item = _added_item(providers_cli)
    assert set(item) == {'provider_name', 'type', 'enabled', 'issuer', 'client_id', 'scopes',
                         'created_at', 'updated_at'}


def test_providers_add_writes_the_token_endpoint_auth(providers_cli):
    assert _added_item(providers_cli, '--token-endpoint-auth', 'client_secret_post')['token_endpoint_auth'] == \
        'client_secret_post'


def test_providers_add_writes_the_attribute_map(providers_cli):
    item = _added_item(providers_cli, '--attribute-map', 'sub=custom:user_id', '--attribute-map', 'email=mail')
    assert item['attribute_mapping'] == {'sub': 'custom:user_id', 'email': 'mail'}


def test_providers_add_writes_the_session_cap_as_a_number(providers_cli):
    assert _added_item(providers_cli, '--session-max-ttl', '3600')['session_max_ttl_seconds'] == 3600


def test_providers_add_writes_the_end_session_fields(providers_cli):
    item = _added_item(providers_cli, '--end-session-url', 'https://idp.example.com/logout?x=1',
                       '--end-session-redirect-param', 'logout_uri')
    assert item['end_session_url'] == 'https://idp.example.com/logout?x=1'
    assert item['end_session_redirect_param'] == 'logout_uri'


PNG_HEADER = b'\x89PNG\r\n\x1a\n'


@pytest.mark.parametrize('content, kind', [
    (PNG_HEADER + b'rest', 'png'),
    (b'\xff\xd8\xff\xe0rest', 'jpeg'),
    (b'RIFF\x10\x00\x00\x00WEBPVP8 ', 'webp'),
])
def test_providers_add_stores_a_logo_file_as_the_data_uri_the_page_draws(providers_cli, tmp_path, content, kind):
    logo = tmp_path / 'logo'
    logo.write_bytes(content)
    item = _added_item(providers_cli, '--logo', str(logo))
    assert item['logo'] == f"data:image/{kind};base64,{base64.b64encode(content).decode()}"


@pytest.mark.parametrize('content', [
    b'<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>',
    PNG_HEADER + b'x' * 4096,
])
def test_providers_add_refuses_a_logo_the_page_would_not_draw_before_any_write(providers_cli, tmp_path, content):
    logo = tmp_path / 'logo'
    logo.write_bytes(content)
    result = providers_cli(*ADD_REQUIRED, '--logo', str(logo))
    assert result.exit_code == output.EXIT_USAGE, result.output
    assert '--logo' in result.output
    _assert_untouched(providers_cli)


def test_providers_add_writes_a_replacement_scope_list(providers_cli):
    assert _added_item(providers_cli, '--scope', 'openid', '--scope', 'email')['scopes'] == 'openid email'


@pytest.mark.parametrize('flags', [
    ('--issuer', 'http://idp.example.com'),
    ('--authorize-url', 'http://idp.example.com/authorize'),
    ('--token-url', '/token'),
    ('--userinfo-url', 'idp.example.com/userinfo'),
    ('--jwks-url', 'https://'),
    ('--end-session-url', 'http://localhost/logout'),
    ('--cognito-domain', 'http://auth.example.com'),
    ('--token-endpoint-auth', 'none'),
    ('--attribute-map', 'email'),
    ('--attribute-map', 'email='),
    ('--attribute-map', 'nickname=nick'),
    ('--attribute-map', 'amr=amr'),
    ('--attribute-map', 'email=a', '--attribute-map', 'email=b'),
    ('--session-max-ttl', '0'),
    ('--session-max-ttl', '-5'),
    ('--session-max-ttl', 'soon'),
    ('--end-session-redirect-param', 'a b'),
    ('--end-session-redirect-param', 'a&b=c'),
    ('--logo', '/no/such/logo.png'),
    ('--scope', 'openid email'),
    ('--client-id', ''),
    ('--display-name', ''),
    ('--session-max-ttl', '31536001'),
    ('--authorize-url', 'https://idp.example.com/a b'),
    ('--cognito-domain', 'https://auth.example.com/pool'),
    ('--cognito-domain', 'https://auth.example.com?x=1'),
    ('--cognito-domain', 'https://auth.example.com#top'),
    ('--end-session-redirect-param', 'logout_uri'),
])
def test_providers_add_refuses_a_bad_value_before_any_write(providers_cli, flags):
    result = providers_cli(*ADD_REQUIRED, *flags)
    assert result.exit_code == output.EXIT_USAGE, result.output
    _assert_untouched(providers_cli)


def test_providers_add_refuses_an_empty_secret_file(providers_cli, tmp_path):
    secret = tmp_path / 'secret'
    secret.write_text('\n')
    result = providers_cli(*ADD_REQUIRED, '--client-secret-file', str(secret))
    assert result.exit_code == output.EXIT_FAILURE
    _assert_untouched(providers_cli)


def test_providers_add_cognito_domain_fills_the_logout_fields(providers_cli):
    item = _added_item(providers_cli, '--cognito-domain', 'https://auth.example.com/')
    assert item['end_session_url'] == 'https://auth.example.com/logout?client_id=abc'
    assert item['end_session_redirect_param'] == 'logout_uri'


def test_providers_add_explicit_end_session_fields_beat_the_cognito_domain(providers_cli):
    item = _added_item(providers_cli, '--cognito-domain', 'https://auth.example.com',
                       '--end-session-url', 'https://other.example.com/out')
    assert item['end_session_url'] == 'https://other.example.com/out'
    assert item['end_session_redirect_param'] == 'logout_uri'


def test_providers_update_writes_each_new_option(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'enabled': True}
    result = providers_cli('update', 'pool', *ENDPOINT_FLAGS, '--token-endpoint-auth', 'client_secret_post',
                           '--attribute-map', 'sub=custom:user_id', '--session-max-ttl', '600',
                           '--end-session-url', 'https://idp.example.com/logout',
                           '--end-session-redirect-param', 'logout_uri',
                           '--issuer', 'https://idp2.example.com', '--client-id', 'new-id',
                           '--scope', 'openid', '--scope', 'email')
    assert result.exit_code == 0, result.output
    assert providers_cli.table.rows['pool'] == {
        'provider_name': 'pool', 'type': 'oidc', 'enabled': True, **ENDPOINT_ROW,
        'token_endpoint_auth': 'client_secret_post', 'attribute_mapping': {'sub': 'custom:user_id'},
        'session_max_ttl_seconds': 600, 'end_session_url': 'https://idp.example.com/logout',
        'end_session_redirect_param': 'logout_uri', 'issuer': 'https://idp2.example.com',
        'client_id': 'new-id', 'scopes': 'openid email',
        'updated_at': providers_cli.table.rows['pool']['updated_at']}


def test_providers_update_reads_the_new_secret_from_a_file(providers_cli, tmp_path):
    secret = tmp_path / 'secret'
    secret.write_text('rotated\n')
    assert providers_cli('update', 'cognito', '--client-secret-file', str(secret)).exit_code == 0
    assert providers_cli.table.rows['cognito']['client_secret'] == 'rotated'


def test_providers_update_replaces_the_whole_attribute_map(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'attribute_mapping': {'email': 'mail'}}
    assert providers_cli('update', 'pool', '--attribute-map', 'name=nick').exit_code == 0
    assert providers_cli.table.rows['pool']['attribute_mapping'] == {'name': 'nick'}


@pytest.mark.parametrize('flags', [
    ('--issuer', 'http://idp.example.com'),
    ('--authorize-url', 'ftp://idp.example.com'),
    ('--session-max-ttl', '0'),
    ('--token-endpoint-auth', 'private_key_jwt'),
    ('--attribute-map', 'nickname=nick'),
    ('--logo', '/no/such/logo.png'),
    ('--clear', 'issuer'),
    ('--scope', 'a b'),
    ('--client-id', ''),
    ('--display-name', ''),
    ('--session-max-ttl', '31536001'),
    ('--cognito-domain', 'https://auth.example.com/pool'),
    ('--clear', 'nothing'),
])
def test_providers_update_refuses_a_bad_value_before_any_write(providers_cli, flags):
    result = providers_cli('update', 'cognito', *flags)
    assert result.exit_code == output.EXIT_USAGE, result.output
    _assert_untouched(providers_cli)


def test_providers_update_clear_removes_only_the_named_fields(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'enabled': True, **ENDPOINT_ROW,
                                        'session_max_ttl_seconds': 60, 'attribute_mapping': {'email': 'mail'}}
    result = providers_cli('update', 'pool', '--clear', 'token-url', '--clear', 'session-max-ttl',
                           '--clear', 'attribute-map')
    assert result.exit_code == 0, result.output
    _, _, expression, names, values, condition = providers_cli.table.calls[-1]
    assert expression == 'SET #updated_at = :updated_at REMOVE #attribute_mapping, #session_max_ttl_seconds, #token_url'
    assert set(values) == {':updated_at'} and condition == 'attribute_exists(provider_name)'
    row = providers_cli.table.rows['pool']
    assert 'token_url' not in row and 'session_max_ttl_seconds' not in row and 'attribute_mapping' not in row
    assert row['authorize_url'] == ENDPOINT_ROW['authorize_url'] and row['enabled'] is True


def test_providers_update_clear_alone_is_a_change(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'display_name': 'Pool'}
    assert providers_cli('update', 'pool', '--clear', 'display-name').exit_code == 0
    assert 'display_name' not in providers_cli.table.rows['pool']


def test_providers_update_refuses_to_set_and_clear_one_field(providers_cli):
    result = providers_cli('update', 'cognito', '--display-name', 'Pool', '--clear', 'display-name')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_cognito_domain_uses_the_stored_client_id(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'client_id': 'stored id'}
    result = providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com')
    assert result.exit_code == 0, result.output
    row = providers_cli.table.rows['pool']
    assert row['end_session_url'] == 'https://auth.example.com/logout?client_id=stored%20id'
    assert row['end_session_redirect_param'] == 'logout_uri'


def test_providers_update_cognito_domain_prefers_the_client_id_given_with_it(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'client_id': 'old'}
    providers_cli('update', 'pool', '--client-id', 'new', '--cognito-domain', 'https://auth.example.com')
    assert providers_cli.table.rows['pool']['end_session_url'] == 'https://auth.example.com/logout?client_id=new'


def test_providers_update_explicit_end_session_param_beats_the_cognito_domain(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'client_id': 'abc'}
    providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com',
                  '--end-session-redirect-param', 'back_to')
    assert providers_cli.table.rows['pool']['end_session_redirect_param'] == 'back_to'


def test_providers_update_cognito_domain_refuses_a_row_that_is_not_oidc(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'otp', 'client_id': 'abc'}
    result = providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com')
    assert result.exit_code == output.EXIT_USAGE
    assert not providers_cli.table.calls


def test_providers_update_cognito_domain_needs_a_client_id(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc'}
    result = providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com')
    assert result.exit_code == output.EXIT_FAILURE
    assert not providers_cli.table.calls


def test_providers_update_cognito_domain_of_an_unknown_row_fails(providers_cli):
    result = providers_cli('update', 'nobody', '--cognito-domain', 'https://auth.example.com')
    assert result.exit_code == output.EXIT_FAILURE
    assert not providers_cli.table.calls


def test_providers_update_cognito_domain_refuses_a_clear_of_what_it_fills(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'client_id': 'abc'}
    result = providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com',
                           '--clear', 'end-session-url')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_clearing_a_field_on_the_cognito_row_warns_about_the_reseed(providers_cli):
    assert 'redeploy' in providers_cli('update', 'cognito', '--clear', 'logo').output


def test_providers_show_prints_every_stored_field_with_numbers_as_numbers(providers_cli):
    providers_cli.table.rows['pool'] = {
        'provider_name': 'pool', 'type': 'oidc', 'enabled': True, 'issuer': 'https://idp.example.com',
        'client_id': 'abc', 'client_secret': 's3cret', 'scopes': 'openid', 'logo': 'data:image/png;base64,iVBORw0KGgo=', **ENDPOINT_ROW,
        'token_endpoint_auth': 'client_secret_post', 'attribute_mapping': {'sub': 'custom:user_id'},
        'session_max_ttl_seconds': Decimal(3600), 'end_session_url': 'https://idp.example.com/logout',
        'end_session_redirect_param': 'logout_uri'}
    result = providers_cli('show', 'pool')
    assert result.exit_code == 0, result.output
    for text in ('"logo": "data:image/png;base64,iVBORw0KGgo="', '"attribute_mapping"', '"custom:user_id"', '"session_max_ttl_seconds": 3600',
                 '"end_session_redirect_param": "logout_uri"', '"jwks_url"', '"userinfo_url"',
                 '"token_endpoint_auth": "client_secret_post"', '"client_secret": "********"'):
        assert text in result.output
    assert 's3cret' not in result.output


def test_providers_session_cap_of_a_year_is_accepted(providers_cli):
    assert _added_item(providers_cli, '--session-max-ttl', '31536000')['session_max_ttl_seconds'] == 31536000


def test_providers_add_redirect_param_is_accepted_with_a_cognito_domain(providers_cli):
    item = _added_item(providers_cli, '--cognito-domain', 'https://auth.example.com',
                       '--end-session-redirect-param', 'back_to')
    assert item['end_session_redirect_param'] == 'back_to'


def test_providers_update_refuses_a_cognito_domain_with_a_non_oidc_type_before_any_call(providers_cli):
    result = providers_cli('update', 'cognito', '--type', 'otp', '--cognito-domain', 'https://auth.example.com')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_reads_the_row_consistently_for_a_cognito_domain(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc', 'client_id': 'abc'}
    assert providers_cli('update', 'pool', '--cognito-domain', 'https://auth.example.com').exit_code == 0
    assert providers_cli.table.reads[0] == ('get_item', True)


def test_providers_update_clear_of_a_required_field_never_reaches_the_table(providers_cli):
    for field in ('issuer', 'client-id', 'type', 'scope', 'enabled'):
        assert providers_cli('update', 'cognito', '--clear', field).exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_clear_removes_the_client_secret(providers_cli):
    providers_cli('update', 'cognito', '--clear', 'client-secret')
    assert 'client_secret' not in providers_cli.table.rows['cognito']
    assert providers_cli.table.calls[-1][2].endswith('REMOVE #client_secret')


def test_providers_update_refuses_a_cognito_domain_clear_before_any_call(providers_cli):
    result = providers_cli('update', 'cognito', '--cognito-domain', 'https://auth.example.com',
                           '--clear', 'end-session-redirect-param')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


def test_providers_update_refuses_a_redirect_param_on_a_row_with_no_end_session_url(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'type': 'oidc'}
    result = providers_cli('update', 'pool', '--end-session-redirect-param', 'logout_uri')
    assert result.exit_code == output.EXIT_USAGE
    assert not providers_cli.table.calls


def test_providers_update_takes_a_redirect_param_for_a_row_that_has_an_end_session_url(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'end_session_url': 'https://idp.example.com/out'}
    assert providers_cli('update', 'pool', '--end-session-redirect-param', 'logout_uri').exit_code == 0
    assert providers_cli.table.rows['pool']['end_session_redirect_param'] == 'logout_uri'


def test_providers_update_refuses_to_clear_the_end_session_url_and_keep_its_param(providers_cli):
    providers_cli.table.rows['pool'] = {'provider_name': 'pool', 'end_session_url': 'https://idp.example.com/out',
                                        'end_session_redirect_param': 'logout_uri'}
    result = providers_cli('update', 'pool', '--clear', 'end-session-url')
    assert result.exit_code == output.EXIT_USAGE
    assert not providers_cli.table.calls
    assert providers_cli('update', 'pool', '--clear', 'end-session-url',
                         '--clear', 'end-session-redirect-param').exit_code == 0
    assert 'end_session_url' not in providers_cli.table.rows['pool']


def test_providers_update_refuses_a_redirect_param_with_a_clear_of_the_url_before_any_call(providers_cli):
    result = providers_cli('update', 'pool', '--end-session-redirect-param', 'logout_uri',
                           '--clear', 'end-session-url')
    assert result.exit_code == output.EXIT_USAGE
    _assert_untouched(providers_cli)


@pytest.fixture
def custom_data_user(monkeypatch):
    """A signed-in user whose API calls are recorded as (method, path, body, params) and answered from replies."""
    calls, replies = [], {}

    def make_api_request(method, path, data=None, params=None, **kwargs):
        calls.append((method, path, json.loads(data) if data else None, params))
        return replies[(method, path)]
    user = SdkUser.__new__(SdkUser)
    user.make_api_request = make_api_request
    monkeypatch.setattr(Session, 'authenticated_user', lambda self, on_failure='raise': user)
    return calls, replies


def test_custom_data_update_sends_the_example_file_wrapped_on_the_subgroup_route(run, custom_data_user):
    calls, replies = custom_data_user
    path = '/v1/groups/g1/subgroups/k3x/custom-data'
    replies[('PATCH', path)] = _Response(200, {'theme': {'v': {'mode': 'dark'}}})
    example = Path(__file__).parents[1] / 'src/esp_morpheus/data/examples/custom_data.example.json'

    result = run('user', 'someone', 'group', 'subgroup', 'custom-data', 'update', 'g1', 'k3x', '--file', str(example))

    assert result.exit_code == 0, result.output
    assert calls == [('PATCH', path, {'custom_data': json.loads(example.read_text())}, None)]


def test_custom_data_get_narrows_to_keys_and_a_refusal_names_the_api_message(run, custom_data_user):
    calls, replies = custom_data_user
    replies[('GET', '/v1/groups/g1/custom-data')] = _Response(404, {'message': 'Group not found or not accessible'})

    result = run('user', 'someone', 'group', 'custom-data', 'get', 'g1', '--keys', 'theme,lang')

    assert result.exit_code != 0
    assert 'Group not found or not accessible' in result.output
    assert calls == [('GET', '/v1/groups/g1/custom-data', None, {'keys': 'theme,lang'})]


def test_custom_data_clear_expects_204(run, custom_data_user):
    _, replies = custom_data_user
    replies[('DELETE', '/v1/groups/g1/custom-data')] = _Response(204, {})

    result = run('user', 'someone', 'group', 'custom-data', 'clear', 'g1')

    assert result.exit_code == 0, result.output
    assert 'Cleared custom data of group g1' in result.output


def test_user_custom_data_update_sends_the_example_file_wrapped(run, custom_data_user):
    calls, replies = custom_data_user
    replies[('PATCH', '/v1/user/custom-data')] = _Response(200, {'last_home': {'v': 'group-1'}})
    example = Path(__file__).parents[1] / 'src/esp_morpheus/data/examples/user_custom_data.example.json'

    result = run('user', 'someone', 'custom-data', 'update', '--file', str(example))

    assert result.exit_code == 0, result.output
    assert calls == [('PATCH', '/v1/user/custom-data', {'custom_data': json.loads(example.read_text())}, None)]


def test_user_custom_data_get_narrows_to_keys_and_a_refusal_names_the_api_message(run, custom_data_user):
    calls, replies = custom_data_user
    replies[('GET', '/v1/user/custom-data')] = _Response(403, {'message': 'Only a signed-in user has user custom data'})

    result = run('user', 'someone', 'custom-data', 'get', '--keys', 'units')

    assert result.exit_code != 0
    assert 'Only a signed-in user has user custom data' in result.output
    assert calls == [('GET', '/v1/user/custom-data', None, {'keys': 'units'})]


def test_user_custom_data_clear_expects_204(run, custom_data_user):
    _, replies = custom_data_user
    replies[('DELETE', '/v1/user/custom-data')] = _Response(204, {})

    result = run('user', 'someone', 'custom-data', 'clear')

    assert result.exit_code == 0, result.output
    assert "Cleared the user's custom data" in result.output
