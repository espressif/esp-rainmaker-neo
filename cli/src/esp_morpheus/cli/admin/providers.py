# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""`esp-morpheus admin providers ...` — the identity providers ESP User signs people in with.

There is no admin API for provider rows, so these commands write ESP User's registry table directly
and need only AWS credentials for the deployment's account. The sign-in page re-reads the table on
every request, through an eventually consistent scan, so a change shows within a few seconds.
"""

import time
from decimal import Decimal
from urllib.parse import quote, urlsplit

import boto3
import click
from botocore.exceptions import ClientError
from click.core import ParameterSource

from .. import output
from ..context import pass_session

TABLE = 'espuser-identity-providers'

# Written by the deploy (cognito) and the OTP add-on (otp); deleting either takes away a way in.
SEEDED = ('cognito', 'otp')

# The deploy rewrites this row on a reseed and keeps only its enabled flag.
RESEEDED = 'cognito'


TYPES = ('oidc', 'otp')
TYPE_HELP = ("oidc: A button that sends people to the provider's own sign-in page; needs --issuer and --client-id. "
             "otp: A one-time code on the OTP add-on's sign-in page; takes only --display-name and --disabled.")

# Where an otp row's sign-in begins, as the OTP add-on seeds its own row.
OTP_LOGIN_PAGE = '/oauth2/login'

# What an operator may set on an otp row, the fields the OTP add-on seeds; ESP User reads no oidc field from one.
OTP_FIELDS = ('enabled', 'display_name')

# What checks a password typed on ESP User's own sign-in page for an oidc row; unset, the provider's own page takes it.
PASSWORD_VERIFIERS = ('cognito',)


# The utils.SupportedTokenEndpointAuthMethods ESP User can present our client secret by; unset means the first.
TOKEN_ENDPOINT_AUTH_METHODS = ('client_secret_basic', 'client_secret_post')

# One year; a longer cap is a typo, and the deployment-wide cap would shorten it anyway.
MAX_SESSION_TTL = 31_536_000

# The keys of a row's attribute_mapping: the only claims of ours a mapping may redirect (federation.md, "Attribute mapping").
ATTRIBUTE_KEYS = ('sub', 'external_sub', 'email', 'email_verified', 'phone_number', 'phone_verified', 'name',
                  'given_name', 'family_name', 'locale', 'picture', 'auth_time', 'acr')

# Each optional flag, as click names its parameter, and the row attribute it sets; also what `--clear` may name.
OPTIONAL_FIELDS = {'display_name': 'display_name', 'authorize_url': 'authorize_url', 'token_url': 'token_url',
                   'userinfo_url': 'userinfo_url', 'jwks_url': 'jwks_url',
                   'token_endpoint_auth': 'token_endpoint_auth', 'attribute_map': 'attribute_mapping',
                   'session_max_ttl': 'session_max_ttl_seconds', 'end_session_url': 'end_session_url',
                   'end_session_redirect_param': 'end_session_redirect_param', 'logo': 'logo',
                   'password_verifier': 'password_verifier'}
CLEARABLE = {**{param.replace('_', '-'): field for param, field in OPTIONAL_FIELDS.items()},
             'client-secret': 'client_secret'}


def _https_url(ctx, param, value):
    """An absolute https URL: each of these carries our client secret or a code, so plain http is refused."""
    if value is not None:
        parts = urlsplit(value)
        if parts.scheme != 'https' or not parts.hostname or any(char.isspace() for char in value):
            raise click.BadParameter(f"{value!r} must be an absolute https URL")
    return value


def _cognito_domain(ctx, param, value):
    """A bare https://<domain>: the logout URL is built onto it, so a path, query or fragment would end up in the middle."""
    parts = urlsplit(_https_url(ctx, param, value) or '')
    if parts.path not in ('', '/') or parts.query or parts.fragment or '?' in (value or '') or '#' in (value or ''):
        raise click.BadParameter(f"{value!r} must be just https://<domain>, with no path, query or fragment")
    return value


def _non_empty(ctx, param, value):
    if value == '':
        raise click.BadParameter('may not be empty')
    return value


def _display_name(ctx, param, value):
    if value == '':
        raise click.BadParameter('may not be empty; remove a label with `providers update --clear display-name`')
    return value


def _scope_token(ctx, param, values):
    for value in values:
        if not value or any(char.isspace() for char in value):
            raise click.BadParameter(f"{value!r} must be one scope with no spaces; repeat the flag for several")
    return values


def _redirect_param(ctx, param, value):
    if value is not None and not (value and all(char.isalnum() or char in '_.-' for char in value)):
        raise click.BadParameter(f"{value!r} must be a query parameter name such as logout_uri")
    return value


def _attribute_map(ctx, param, values):
    """The OUR=UPSTREAM pairs as one map: ("email=mail",) -> {"email": "mail"}; none given -> None."""
    mapping = {}
    for value in values:
        ours, _, upstream = value.partition('=')
        if ours not in ATTRIBUTE_KEYS or not upstream:
            raise click.BadParameter(f"{value!r} must be OUR=UPSTREAM with OUR one of {', '.join(ATTRIBUTE_KEYS)}")
        if ours in mapping:
            raise click.BadParameter(f"{ours} is mapped twice")
        mapping[ours] = upstream
    return mapping or None


_FIELD_OPTIONS = [
    click.option('--display-name', callback=_display_name, help='The label on the sign-in page.'),
    click.option('--authorize-url', callback=_https_url,
                 help="An oidc provider's authorize endpoint; unset, it is discovered from the issuer."),
    click.option('--token-url', callback=_https_url,
                 help="An oidc provider's token endpoint; unset, it is discovered from the issuer."),
    click.option('--userinfo-url', callback=_https_url,
                 help="The provider's userinfo endpoint; stored on the row, but ESP User does not call it today."),
    click.option('--jwks-url', callback=_https_url,
                 help="Where to fetch an oidc provider's signing keys; unset, the issuer's discovery names them."),
    click.option('--token-endpoint-auth', type=click.Choice(TOKEN_ENDPOINT_AUTH_METHODS),
                 help="How an oidc provider's token endpoint takes our client secret; unset means client_secret_basic."),
    click.option('--attribute-map', multiple=True, callback=_attribute_map, metavar='OUR=UPSTREAM',
                 help=f"Read our claim from another upstream claim; repeat for several, which replaces the whole map. "
                      f"OUR is one of {', '.join(ATTRIBUTE_KEYS)}. Mapping sub trusts a claim a pool user may be able "
                      f"to write: read src/espuser/docs/specs/federation.md, Attribute mapping, first."),
    click.option('--session-max-ttl', type=click.IntRange(min=1, max=MAX_SESSION_TTL), metavar='SECONDS',
                 help="Cap, in seconds from sign-in, on a session an oidc provider opened; it can only shorten "
                      "the deployment-wide cap."),
    click.option('--end-session-url', callback=_https_url,
                 help="Where sign-out sends the browser so an oidc provider's own session ends too; "
                      'it may already carry query parameters.'),
    click.option('--end-session-redirect-param', callback=_redirect_param,
                 help="The query parameter an oidc provider's end session URL takes our return address in; needs "
                      "an end session URL. Unset means post_logout_redirect_uri, a Cognito hosted UI wants logout_uri."),
    click.option('--logo', type=click.Path(exists=True, dir_okay=False), callback=output.logo_data_uri, metavar='FILE',
                 help="A PNG, JPEG or WebP of at most 4 KiB shown on this provider's button. A provider named google, "
                      "apple or github always gets that brand's own button instead."),
    click.option('--password-verifier', type=click.Choice(PASSWORD_VERIFIERS),
                 help="For an oidc provider: ESP User's own sign-in page takes the password, and this checks it "
                      "(cognito: the pool, with the row's client id and secret). Unset, the provider's own page takes it."),
    click.option('--cognito-domain', callback=_cognito_domain, metavar='URL',
                 help="A Cognito pool's hosted-UI domain, https://<domain>: fills --end-session-url and "
                      '--end-session-redirect-param for an oidc provider, unless they are given.'),
]


def _field_options(f):
    for decorator in reversed(_FIELD_OPTIONS):
        f = decorator(f)
    return f


def _given_fields(flags):
    """The row attributes the optional flags set, by the names the row stores them under."""
    return {field: flags[param] for param, field in OPTIONAL_FIELDS.items() if flags[param] is not None}


def _hosted_ui_logout(domain, client_id):
    """A Cognito hosted UI's logout row fields: ("https://auth.example.com", "abc") -> its /logout?client_id=abc URL and logout_uri."""
    return {'end_session_url': f"{domain.rstrip('/')}/logout?client_id={quote(client_id, safe='')}",
            'end_session_redirect_param': 'logout_uri'}


def _refuse_contradictions(fields, cleared, provider_type, cognito_domain):
    """The refusals that need no stored row, so they come before any AWS call."""
    both = sorted(set(fields) & cleared)
    if both:
        raise click.UsageError(f"{', '.join(both)} is both set and cleared.")
    if cognito_domain:
        if provider_type not in (None, 'oidc'):
            raise click.UsageError('--cognito-domain needs an oidc provider.')
        filled = {'end_session_url', 'end_session_redirect_param'} - set(fields)
        if filled & cleared:
            raise click.UsageError(f"--cognito-domain sets {', '.join(sorted(filled & cleared))}, which --clear also names.")
    if 'end_session_redirect_param' in fields and 'end_session_url' in cleared:
        raise click.UsageError('--end-session-redirect-param needs an end session URL, which --clear removes.')
    if 'password_verifier' in fields and provider_type == 'otp':
        raise click.UsageError('--password-verifier needs an oidc provider.')


def _refuse_a_verifier_on_otp(fields, cleared, current):
    """An otp row has no password, so the row after the update must not pair type otp with a password verifier."""
    verifier = fields.get('password_verifier', None if 'password_verifier' in cleared else current.get('password_verifier'))
    if verifier and fields.get('type', current.get('type')) == 'otp':
        raise click.UsageError('An otp provider takes no password verifier; give --type oidc, or --clear password-verifier.')


def _refuse_orphaned_redirect_param(fields, cleared, current):
    """The row after the update must not hold an end session redirect parameter without an end session URL."""
    def final(field):
        return fields[field] if field in fields else None if field in cleared else current.get(field)

    if final('end_session_redirect_param') and not final('end_session_url'):
        raise click.UsageError('An end session redirect parameter needs an end session URL: '
                               'give --end-session-url or --cognito-domain, or --clear end-session-redirect-param.')


def _client_secret(path):
    secret = output.read_text_file(path, 'client secret').strip()
    if not secret:
        output.fail(f"The client secret file {path} is empty")
    return secret


def _plain(value):
    """A stored row as plain JSON: DynamoDB hands numbers back as Decimal, which would print as strings."""
    if isinstance(value, Decimal):
        return int(value) if value == value.to_integral_value() else float(value)
    if isinstance(value, dict):
        return {key: _plain(item) for key, item in value.items()}
    return value


@click.group('providers')
def providers():
    """Add, change and inspect the identity providers on the sign-in page."""


def _table(session):
    return boto3.resource('dynamodb', region_name=session.require_aws().region).Table(TABLE)


def _rows(table):
    rows, kwargs = [], {}
    while True:
        page = table.scan(**kwargs)
        rows.extend(page.get('Items', []))
        if 'LastEvaluatedKey' not in page:
            return rows
        kwargs['ExclusiveStartKey'] = page['LastEvaluatedKey']


def _write(action, refused):
    """Run one conditional write, failing with `refused` when its condition does not hold."""
    try:
        action()
    except ClientError as e:
        if e.response['Error']['Code'] == 'ConditionalCheckFailedException':
            output.fail(refused)
        output.fail(f"The registry refused the write: {e}")


@providers.command('list')
@pass_session
def list_providers(session):
    """List the registered providers."""
    columns = ['provider_name', 'display_name', 'type', 'password_verifier', 'enabled']
    rows = sorted(_rows(_table(session)), key=lambda r: r['provider_name'])
    output.emit_table(columns, [[row.get(column, '') for column in columns] for row in rows])


@providers.command('show')
@click.argument('name')
@click.option('--secrets', is_flag=True, help="Include the provider's client secret.")
@pass_session
def show_provider(session, name, secrets):
    """Show the registry row for provider NAME."""
    row = _table(session).get_item(Key={'provider_name': name}).get('Item')
    if row is None:
        output.fail(f"No provider {name!r} is registered")
    if 'client_secret' in row and not secrets:
        row['client_secret'] = '********'
    output.emit_json(_plain(row))


def _otp_item(name, disabled, given, flags):
    """An otp row as the OTP add-on seeds one, refusing every option it would ignore: ("otp2", False, [], {}) -> enabled otp2 starting at OTP_LOGIN_PAGE."""
    ignored = given + [f"--{param.replace('_', '-')}" for param, value in flags.items()
                       if value is not None and OPTIONAL_FIELDS[param] not in OTP_FIELDS]
    if ignored:
        raise click.UsageError(f"An otp provider takes only --display-name and --disabled, not {', '.join(ignored)}.")
    now = int(time.time())
    item = {'provider_name': name, 'type': 'otp', 'enabled': not disabled, 'authorize_url': OTP_LOGIN_PAGE,
            'created_at': now, 'updated_at': now}
    item.update(_given_fields(flags))
    return item


@providers.command('add')
@click.argument('name')
@click.option('--issuer', callback=_https_url,
              help="The provider's OIDC issuer; its endpoints come from discovery. Required for oidc.")
@click.option('--client-id', callback=_non_empty, help='Our client id at the provider. Required for oidc.')
@click.option('--client-secret-file', type=click.Path(exists=True, dir_okay=False),
              help='A file holding our client secret at the provider.')
@click.option('--scope', multiple=True, default=('openid', 'email', 'profile'), show_default=True,
              callback=_scope_token, help='A scope to request from the provider; repeat for several.')
@click.option('--type', 'provider_type', type=click.Choice(TYPES), default='oidc', show_default=True,
              help=TYPE_HELP)
@click.option('--disabled', is_flag=True, help='Add it switched off.')
@_field_options
@pass_session
def add_provider(session, name, issuer, client_id, client_secret_file, scope, provider_type, disabled,
                 cognito_domain, **flags):
    """Add provider NAME: an OIDC issuer such as Google or another Cognito pool, or an otp sign-in."""
    if provider_type == 'otp':
        scope_given = click.get_current_context().get_parameter_source('scope') is ParameterSource.COMMANDLINE
        given = [option for option, value in (('--issuer', issuer), ('--client-id', client_id),
                                              ('--client-secret-file', client_secret_file),
                                              ('--scope', scope_given), ('--cognito-domain', cognito_domain)) if value]
        item = _otp_item(name, disabled, given, flags)
    else:
        missing = [option for option, value in (('--issuer', issuer), ('--client-id', client_id)) if value is None]
        if missing:
            raise click.UsageError(f"An oidc provider needs {' and '.join(missing)}.")
        if flags['end_session_redirect_param'] and not (flags['end_session_url'] or cognito_domain):
            raise click.UsageError('--end-session-redirect-param needs --end-session-url or --cognito-domain.')
        now = int(time.time())
        item = {'provider_name': name, 'type': provider_type, 'enabled': not disabled, 'issuer': issuer,
                'client_id': client_id, 'scopes': ' '.join(scope), 'created_at': now, 'updated_at': now}
        if client_secret_file:
            item['client_secret'] = _client_secret(client_secret_file)
        if cognito_domain:
            item.update(_hosted_ui_logout(cognito_domain, client_id))
        item.update(_given_fields(flags))
    table = _table(session)
    _write(lambda: table.put_item(Item=item, ConditionExpression='attribute_not_exists(provider_name)'),
           f"Provider {name!r} already exists; change it with `providers update`")
    output.ok(f"Added provider {name}")


@providers.command('update')
@click.argument('name')
@click.option('--enable/--disable', default=None, help='Offer the provider at sign-in, or stop.')
@click.option('--type', 'provider_type', type=click.Choice(TYPES), help=TYPE_HELP)
@click.option('--issuer', callback=_https_url, help="The provider's OIDC issuer.")
@click.option('--client-id', callback=_non_empty, help='Our client id at the provider.')
@click.option('--client-secret-file', type=click.Path(exists=True, dir_okay=False),
              help='A file holding our client secret at the provider.')
@click.option('--scope', multiple=True, callback=_scope_token,
              help='A scope to request from the provider; repeat for several, which replaces the whole list.')
@_field_options
@click.option('--clear', multiple=True, type=click.Choice(sorted(CLEARABLE)),
              help='Remove an optional field from the row; repeat for several.')
@pass_session
def update_provider(session, name, enable, provider_type, issuer, client_id, client_secret_file, scope,
                    clear, cognito_domain, **flags):
    """Change the fields given for provider NAME and keep every other one as it is."""
    fields = _given_fields(flags)
    given = {'enabled': enable, 'type': provider_type, 'issuer': issuer, 'client_id': client_id,
             'scopes': ' '.join(scope) if scope else None}
    fields.update({key: value for key, value in given.items() if value is not None})
    if client_secret_file:
        fields['client_secret'] = _client_secret(client_secret_file)
    cleared = {CLEARABLE[field] for field in clear}
    if not (fields or cleared or cognito_domain):
        raise click.UsageError('Name at least one field to change.')
    _refuse_contradictions(fields, cleared, provider_type, cognito_domain)
    table = _table(session)
    if cognito_domain or 'end_session_redirect_param' in fields or 'end_session_url' in cleared:
        current = table.get_item(Key={'provider_name': name}, ConsistentRead=True).get('Item')
        if current is None:
            output.fail(f"No provider {name!r} is registered")
        if cognito_domain:
            if fields.get('type', current.get('type')) != 'oidc':
                raise click.UsageError('--cognito-domain needs an oidc provider.')
            pool_client_id = fields.get('client_id', current.get('client_id'))
            if not pool_client_id:
                output.fail(f"Provider {name!r} has no client id to put in the logout URL; give --client-id")
            fields = {**_hosted_ui_logout(cognito_domain, pool_client_id), **fields}
        _refuse_orphaned_redirect_param(fields, cleared, current)
    rows = _rows(table)
    _refuse_a_verifier_on_otp(fields, cleared, next((row for row in rows if row['provider_name'] == name), {}))
    if name == RESEEDED and (set(fields) | cleared) != {'enabled'}:
        output.warn(f"A redeploy rewrites the {name} row and keeps only enabled; "
                    'this edit will not last.')
    others = [row for row in rows if row['provider_name'] != name]
    if enable is False and not any(row.get('enabled') for row in others):
        output.warn('No other provider is enabled, so the sign-in page will offer no way to sign in.')

    fields['updated_at'] = int(time.time())
    expression = 'SET ' + ', '.join(f"#{key} = :{key}" for key in fields)
    if cleared:
        expression += ' REMOVE ' + ', '.join(f"#{key}" for key in sorted(cleared))
    _write(lambda: table.update_item(
        Key={'provider_name': name},
        UpdateExpression=expression,
        ExpressionAttributeNames={f"#{key}": key for key in (*fields, *cleared)},
        ExpressionAttributeValues={f":{key}": value for key, value in fields.items()},
        ConditionExpression='attribute_exists(provider_name)'), f"No provider {name!r} is registered")
    output.ok(f"Updated provider {name}")


@providers.command('delete')
@click.argument('name')
@pass_session
def delete_provider(session, name):
    """Delete provider NAME. The seeded cognito and otp rows are disabled instead, never deleted."""
    if name in SEEDED:
        output.fail(f"{name} is seeded by the deploy; disable it with "
                    f"`providers update {name} --disable`")
    table = _table(session)
    _write(lambda: table.delete_item(Key={'provider_name': name},
                                     ConditionExpression='attribute_exists(provider_name)'),
           f"No provider {name!r} is registered")
    output.ok(f"Deleted provider {name}")
